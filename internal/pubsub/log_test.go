package pubsub

import (
	"bytes"
	"log"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// syncBuffer is a goroutine-safe log sink: the broker logs from its own
// goroutines while the test reads.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLog redirects the standard logger (which the embedded broker writes
// to) into a buffer for the duration of the test.
func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return buf
}

func waitForLog(t *testing.T, buf *syncBuffer, substr string) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		got := buf.String()
		if strings.Contains(got, substr) {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("log never contained %q; got %q", substr, got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A subscriber that fails authentication must leave one trace in the server's
// log — and the line must not contain the token the client tried or the real
// one.
func TestFailedAuthIsLoggedWithoutToken(t *testing.T) {
	buf := captureLog(t)
	const token = "s3cr3t-broker-token"
	const wrong = "wrong-subscriber-token"

	bus, err := NewEmbedded(Config{Host: "127.0.0.1", Port: -1, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()

	if nc, err := nats.Connect(bus.ClientURL(), nats.Token(wrong), nats.Timeout(2*time.Second)); err == nil {
		nc.Close()
		t.Fatal("connected with the wrong token")
	}

	got := waitForLog(t, buf, "authentication error")
	if strings.Contains(got, token) || strings.Contains(got, wrong) {
		t.Fatalf("auth failure log leaked a token: %q", got)
	}
	lines := 0
	for _, l := range strings.Split(strings.TrimSpace(got), "\n") {
		if strings.Contains(l, "authentication error") {
			lines++
		}
	}
	if lines != 1 {
		t.Errorf("got %d authentication-error log lines, want 1: %q", lines, got)
	}
}

// Routine startup, authenticated connect and publish must not add log noise.
func TestNormalOperationLogsNothing(t *testing.T) {
	buf := captureLog(t)

	bus, err := NewEmbedded(Config{Host: "127.0.0.1", Port: -1, Token: "s3cr3t"})
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()

	nc, err := nats.Connect(bus.ClientURL(), nats.Token("s3cr3t"), nats.Timeout(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	if _, err := nc.Subscribe(Subject("priompt://acme/x/y"), func(*nats.Msg) {}); err != nil {
		t.Fatal(err)
	}
	nc.Flush()
	if err := bus.Publish("priompt://acme/x/y", "v1", "c-v1", "new"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)

	if got := strings.TrimSpace(buf.String()); got != "" {
		t.Errorf("normal operation logged %q, want no output", got)
	}
}
