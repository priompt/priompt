package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/priompt/proto/gen/priompt/v1"
)

// blockingEmbedder stands in for a slow embeddings endpoint: it answers only
// when the caller's context ends, so a call that is not handed the RPC context
// never returns.
type blockingEmbedder struct{}

func (blockingEmbedder) Embed([]string) ([][]float32, error) {
	return nil, errors.New("Embed called without a context")
}

func (blockingEmbedder) EmbedContext(ctx context.Context, _ []string) ([][]float32, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// within fails the test if fn does not return promptly; it returns fn's error.
func within(t *testing.T, fn func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("RPC kept running after its context ended")
		return nil
	}
}

// Cancelling or timing out an RPC stops the embedding calls it started, and the
// RPC reports the context status rather than Internal.
func TestSemanticDiffHonoursRPCContext(t *testing.T) {
	s, n := newTestServer(t)
	bg := context.Background()
	const uri = "priompt://o/r/p"
	v1, err := s.PublishPrompt(bg, &pb.PublishPromptRequest{Uri: uri, Template: "one\ntwo"})
	if err != nil {
		t.Fatal(err)
	}
	s.Embedder = blockingEmbedder{}

	deadline := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(bg, 50*time.Millisecond)
	}
	cancelled, cancel := context.WithCancel(bg)
	cancel()

	t.Run("DiffPrompt deadline", func(t *testing.T) {
		ctx, cancel := deadline()
		defer cancel()
		err := within(t, func() error {
			_, err := s.DiffPrompt(ctx, &pb.DiffPromptRequest{Uri: uri, NewTemplate: "one\nTWO"})
			return err
		})
		if status.Code(err) != codes.DeadlineExceeded {
			t.Fatalf("got %v, want DeadlineExceeded", err)
		}
	})

	t.Run("DiffPrompt cancel", func(t *testing.T) {
		// Store lookups run before the diff, so cancel only once the diff is
		// underway: the embedder is the thing that must stop.
		ctx, cancel := context.WithCancel(bg)
		time.AfterFunc(50*time.Millisecond, cancel)
		err := within(t, func() error {
			_, err := s.DiffPrompt(ctx, &pb.DiffPromptRequest{Uri: uri, NewTemplate: "one\nTWO"})
			return err
		})
		if status.Code(err) != codes.Canceled {
			t.Fatalf("got %v, want Canceled", err)
		}
	})

	t.Run("publish deadline stores nothing", func(t *testing.T) {
		before := len(n.events)
		ctx, cancel := deadline()
		defer cancel()
		err := within(t, func() error {
			_, err := s.PublishPrompt(ctx, &pb.PublishPromptRequest{Uri: uri, Template: "one\nTWO"})
			return err
		})
		if status.Code(err) != codes.DeadlineExceeded {
			t.Fatalf("got %v, want DeadlineExceeded", err)
		}
		got, err := s.GetPrompt(bg, &pb.GetPromptRequest{Uri: uri})
		if err != nil {
			t.Fatal(err)
		}
		if got.GetVersionHash() != v1.GetVersionHash() {
			t.Fatal("a publish whose verdict was cut short was still stored")
		}
		if len(n.events) != before {
			t.Fatal("a publish whose verdict was cut short still notified")
		}
	})

	// Merge and rollback classify after their write; a cut-short verdict must
	// not read as safe.
	t.Run("cut-short verdict is structural", func(t *testing.T) {
		var got string
		within(t, func() error { got = s.classify(cancelled, "one\ntwo", "one\nTWO"); return nil })
		if got != "structural" {
			t.Fatalf("classify on a cancelled context = %q, want structural", got)
		}
	})
}
