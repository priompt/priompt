package server

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	store "github.com/priompt/db-adapters"
	"github.com/priompt/priompt/internal/auth"
	pb "github.com/priompt/proto/gen/priompt/v1"
	"github.com/priompt/proto/semdiff"
	"github.com/priompt/proto/validate"
)

// Notifier publishes version-change events with the change's semantic diff
// classification. *pubsub.Bus implements it; nil disables notifications.
type Notifier interface {
	Publish(uri, versionHash, commitHash, classification string) error
}

type Server struct {
	pb.UnimplementedPromptServiceServer
	Store    *store.Store
	Cache    Cache            // L2 cache (mem or Redis); nil disables it
	Embedder semdiff.Embedder // configured at startup; used by DiffPrompt
	Notifier Notifier         // Phase 4 pub/sub; nil disables it
}

// NewServer wires a server with an L2 cache (nil to disable), the embedder used
// for semantic diffs, and the pub/sub notifier (nil to disable distribution).
func NewServer(st *store.Store, cache Cache, emb semdiff.Embedder, n Notifier) *Server {
	return &Server{Store: st, Cache: cache, Embedder: emb, Notifier: n}
}

// PublishPrompt validates, stores a new prompt version, invalidates its cache
// entry, and notifies subscribers — the write-through publisher path.
func (s *Server) PublishPrompt(ctx context.Context, req *pb.PublishPromptRequest) (*pb.PublishPromptResponse, error) {
	if err := auth.Authorize(ctx, req.GetUri()); err != nil {
		return nil, err
	}
	if err := auth.RequireWrite(ctx); err != nil {
		return nil, err
	}
	if err := validate.Prompt(req.GetUri(), req.GetTemplate(), req.GetSlots()); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid prompt: %v", err)
	}
	hash := store.Hash(req.GetTemplate(), req.GetSlots())
	branch := branchOr(req.GetBranch())
	onMain := branch == store.DefaultBranch

	// Idempotent on main: republishing the served HEAD's content is a no-op — no
	// write, no notify. Lets `promptctl push` publish every prompt; only changed
	// ones fire. On another branch, republishing its tip's content is likewise a
	// no-op: the commit hash includes the parent, so committing again would add
	// a duplicate commit rather than dedupe.
	// On a real change, classify the edit so the notification carries the verdict.
	class := ""
	if !onMain {
		refs, err := s.Store.Branches(ctx, req.GetUri())
		if err != nil {
			return nil, storeError(ctx, "publish", err)
		}
		tip := ""
		for _, r := range refs {
			if r.Branch == branch {
				tip = r.Commit
				break
			}
		}
		// A branch is created only by the first publish of a brand-new prompt
		// (nothing to share history with). For an existing prompt, a missing
		// branch is almost always a typo; committing would create an orphan
		// branch rooted at a parentless commit, so refuse and point at
		// CreateBranch, which forks from an existing commit.
		if tip == "" && len(refs) > 0 {
			return nil, status.Errorf(codes.NotFound,
				"branch %q does not exist for %s; create it with CreateBranch first", branch, req.GetUri())
		}
		if tip != "" {
			if c, err := s.Store.GetCommit(ctx, tip); err == nil && c.VersionHash == hash {
				return &pb.PublishPromptResponse{VersionHash: hash}, nil
			}
		}
	}
	if onMain {
		prev, err := s.Store.Get(ctx, req.GetUri())
		switch {
		case err == nil && prev.VersionHash == hash:
			// The store already holds this content, but the cache may not: this
			// is exactly the shape of a retry after a publish whose invalidation
			// failed (the write landed, the cache did not clear). Returning
			// early here would make that retry a no-op and strand every node on
			// the old version until the TTL expired — so clear the cache before
			// reporting success, which is what makes the retry self-healing.
			if err := invalidate(s.Cache, req.GetUri()); err != nil {
				return nil, err
			}
			return &pb.PublishPromptResponse{VersionHash: hash}, nil
		case err == nil:
			class = s.classify(ctx, prev.Template, req.GetTemplate())
		case errors.Is(err, store.ErrNotFound):
			class = "new"
		}
	}
	// The verdict is computed before the write. If the caller gave up while it
	// ran, stop here: nothing is stored yet, so failing leaves no half-done
	// publish, and the caller retries.
	if err := ctx.Err(); err != nil {
		return nil, storeError(ctx, "publish", err)
	}

	// Commit on the target branch. On main this also materializes the served HEAD
	// (the prompts table) in the same transaction. Author is the caller's org
	// scope; message is carried from the request.
	commit, err := s.Store.Commit(ctx, req.GetUri(), branch, req.GetTemplate(), req.GetSlots(), auth.ScopeOf(ctx), req.GetMessage())
	if err != nil {
		return nil, storeError(ctx, "publish", err)
	}
	// Cache and subscribers track the served HEAD only — branch work is invisible
	// until merged into main.
	if onMain {
		// A publish that cannot clear the cache has not taken effect for
		// readers, so fail it rather than report a success that agents will not
		// see. The version is already durable; the caller retries.
		invErr := invalidate(s.Cache, req.GetUri())
		if s.Notifier != nil {
			// Notify even when the cache clear failed: the retry takes the
			// identical-content path above, which does not notify, so skipping
			// it here would drop the event for good.
			// Best-effort: the version is durably stored even if the notify fails;
			// subscribers still converge on the next TTL poll.
			_ = s.Notifier.Publish(req.GetUri(), hash, commit, class)
		}
		if invErr != nil {
			return nil, invErr
		}
	}
	return &pb.PublishPromptResponse{VersionHash: hash}, nil
}

func (s *Server) GetPrompt(ctx context.Context, req *pb.GetPromptRequest) (*pb.GetPromptResponse, error) {
	uri := req.GetUri()
	if err := auth.Authorize(ctx, uri); err != nil {
		return nil, err
	}
	// Fetch a pinned version (branch or commit) instead of the served HEAD.
	if req.GetRef() != "" {
		return s.getByRef(ctx, uri, req.GetRef())
	}
	if s.Cache != nil {
		if resp, ok := s.Cache.Get(uri); ok {
			return resp, nil
		}
	}
	p, err := s.Store.Get(ctx, uri)
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "prompt %q not found", uri)
	}
	if err != nil {
		return nil, storeError(ctx, "lookup", err)
	}
	// Serve-time validation: never hand a malformed prompt to a production agent,
	// and never cache one (validation before caching).
	if err := validate.Prompt(p.URI, p.Template, p.Slots); err != nil {
		return nil, status.Errorf(codes.DataLoss, "stored prompt invalid: %v", err)
	}
	resp := &pb.GetPromptResponse{
		Uri:         p.URI,
		Template:    p.Template,
		Slots:       p.Slots,
		VersionHash: p.VersionHash,
	}
	if s.Cache != nil {
		s.Cache.Put(uri, resp)
		// A publish can commit and invalidate between the read above and this
		// Put, which would leave the old version cached for the full TTL (on
		// every node, with Redis) after subscribers were told it changed.
		// Re-read once: if the served version moved, drop what was just cached.
		// Only cache misses pay for this, and the store is shared across nodes.
		if now, err := s.Store.Get(ctx, uri); err != nil || now.VersionHash != p.VersionHash {
			if err := s.Cache.Invalidate(uri); err != nil {
				log.Printf("cache invalidate %s after a racing publish: %v", uri, err)
			}
		}
	}
	return resp, nil
}

// ListPrompts browses a repo (a URI prefix) like a filesystem: it returns the
// served-HEAD prompts whose URI starts with the prefix. Auth scopes by the
// prefix's org, so a scoped token can only list within its own org. An empty
// prefix lists everything the caller can read: all of it for an admin, the
// token's own org for a scoped token.
func (s *Server) ListPrompts(ctx context.Context, req *pb.ListPromptsRequest) (*pb.ListPromptsResponse, error) {
	prefix := req.GetPrefix()
	if scope := auth.Scope(ctx); prefix == "" && scope != "" {
		prefix = validate.Scheme + scope + "/"
	}
	if err := auth.AuthorizePrefix(ctx, prefix); err != nil {
		return nil, err
	}
	prompts, err := s.Store.List(ctx, prefix)
	if err != nil {
		return nil, storeError(ctx, "list", err)
	}
	entries := make([]*pb.PromptEntry, 0, len(prompts))
	for _, p := range prompts {
		// Belt and braces: the store matches the prefix as a string, so filter
		// on the parsed org too. A listing must never cross the org boundary.
		if !auth.InScope(ctx, p.URI) {
			continue
		}
		entries = append(entries, &pb.PromptEntry{Uri: p.URI, VersionHash: p.VersionHash})
	}
	return &pb.ListPromptsResponse{Entries: entries}, nil
}

// DiffPrompt runs the Semantic Propagation Diff between the stored prompt (the
// original) and the supplied edited template, using the server's embedder.
func (s *Server) DiffPrompt(ctx context.Context, req *pb.DiffPromptRequest) (*pb.DiffPromptResponse, error) {
	if err := auth.Authorize(ctx, req.GetUri()); err != nil {
		return nil, err
	}
	p, err := s.Store.Get(ctx, req.GetUri())
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "prompt %q not found", req.GetUri())
	}
	if err != nil {
		return nil, storeError(ctx, "lookup", err)
	}
	return s.diff(ctx, p.Template, req.GetNewTemplate())
}

// branchOr returns b, or DefaultBranch when b is empty.
func branchOr(b string) string {
	if b == "" {
		return store.DefaultBranch
	}
	return b
}

// invalidate clears one URI from the cache, turning a failure into a retryable
// status. A nil cache (caching disabled) is a no-op.
func invalidate(c Cache, uri string) error {
	if c == nil {
		return nil
	}
	if err := c.Invalidate(uri); err != nil {
		log.Printf("cache invalidate %s: %v", uri, err)
		return status.Error(codes.Unavailable,
			"the change is stored but the cache could not be cleared; retry so readers see it")
	}
	return nil
}

func branchErr(err error) error {
	return storeError(context.Background(), "branch", err)
}

func (s *Server) History(ctx context.Context, req *pb.HistoryRequest) (*pb.HistoryResponse, error) {
	if err := auth.Authorize(ctx, req.GetUri()); err != nil {
		return nil, err
	}
	log, err := s.Store.Log(ctx, req.GetUri(), branchOr(req.GetBranch()))
	if err != nil {
		return nil, branchErr(err)
	}
	return &pb.HistoryResponse{Commits: commitsPB(log)}, nil
}

// ListCommits returns every commit of a prompt, newest first, including commits
// no branch reaches any more (left behind by a rollback), so they can be rolled
// forward to.
func (s *Server) ListCommits(ctx context.Context, req *pb.ListCommitsRequest) (*pb.ListCommitsResponse, error) {
	if err := auth.Authorize(ctx, req.GetUri()); err != nil {
		return nil, err
	}
	all, err := s.Store.Commits(ctx, req.GetUri())
	if err != nil {
		return nil, storeError(ctx, "list commits", err)
	}
	return &pb.ListCommitsResponse{Commits: commitsPB(all)}, nil
}

// ListBranches returns a prompt's branches and their tips, sorted by name.
func (s *Server) ListBranches(ctx context.Context, req *pb.ListBranchesRequest) (*pb.ListBranchesResponse, error) {
	if err := auth.Authorize(ctx, req.GetUri()); err != nil {
		return nil, err
	}
	refs, err := s.Store.Branches(ctx, req.GetUri())
	if err != nil {
		return nil, storeError(ctx, "list branches", err)
	}
	out := make([]*pb.Branch, len(refs))
	for i, r := range refs {
		out[i] = &pb.Branch{Name: r.Branch, CommitHash: r.Commit}
	}
	return &pb.ListBranchesResponse{Branches: out}, nil
}

func commitsPB(cs []store.Commit) []*pb.Commit {
	out := make([]*pb.Commit, len(cs))
	for i, c := range cs {
		out[i] = &pb.Commit{
			Hash: c.Hash, VersionHash: c.VersionHash, Parent: c.Parent, Parent2: c.Parent2,
			Author: c.Author, Message: c.Message, CreatedAt: c.CreatedAt.Format(time.RFC3339Nano),
		}
	}
	return out
}

func (s *Server) CreateBranch(ctx context.Context, req *pb.CreateBranchRequest) (*pb.CreateBranchResponse, error) {
	if err := auth.Authorize(ctx, req.GetUri()); err != nil {
		return nil, err
	}
	if err := auth.RequireWrite(ctx); err != nil {
		return nil, err
	}
	if req.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "branch name required")
	}
	hash, err := s.Store.Branch(ctx, req.GetUri(), req.GetName(), branchOr(req.GetFrom()))
	if err != nil {
		return nil, branchErr(err)
	}
	return &pb.CreateBranchResponse{CommitHash: hash}, nil
}

func (s *Server) MergeBranch(ctx context.Context, req *pb.MergeBranchRequest) (*pb.MergeBranchResponse, error) {
	if err := auth.Authorize(ctx, req.GetUri()); err != nil {
		return nil, err
	}
	if err := auth.RequireWrite(ctx); err != nil {
		return nil, err
	}
	onMain := branchOr(req.GetInto()) == store.DefaultBranch
	var prev store.Prompt
	if onMain {
		prev, _ = s.Store.Get(ctx, req.GetUri())
	}
	hash, err := s.Store.Merge(ctx, req.GetUri(), branchOr(req.GetInto()), req.GetFrom(), auth.ScopeOf(ctx), req.GetMessage())
	if err != nil {
		return nil, branchErr(err)
	}
	// Merging into main moves the served HEAD — invalidate its cache and, when
	// the served content changed, notify subscribers as a publish does.
	// Notify even when the cache clear fails: a retried merge brings no new
	// content, so it would not notify, and the event would be lost.
	if onMain {
		invErr := invalidate(s.Cache, req.GetUri())
		if s.Notifier != nil {
			if c, err := s.Store.GetCommit(ctx, hash); err == nil && c.VersionHash != prev.VersionHash {
				_ = s.Notifier.Publish(req.GetUri(), c.VersionHash, c.Hash, s.classify(ctx, prev.Template, c.Template))
			}
		}
		if invErr != nil {
			return nil, invErr
		}
	}
	return &pb.MergeBranchResponse{CommitHash: hash}, nil
}

func (s *Server) DiffCommits(ctx context.Context, req *pb.DiffCommitsRequest) (*pb.DiffPromptResponse, error) {
	if err := auth.Authorize(ctx, req.GetUri()); err != nil {
		return nil, err
	}
	from, err := s.commitOf(ctx, req.GetUri(), req.GetFromHash())
	if err != nil {
		return nil, diffCommitErr(err)
	}
	to, err := s.commitOf(ctx, req.GetUri(), req.GetToHash())
	if err != nil {
		return nil, diffCommitErr(err)
	}
	return s.diff(ctx, from.Template, to.Template)
}

// commitOf loads a commit and requires it to belong to uri. Authorization was
// checked against uri, so a commit of any other prompt is reported as not found,
// exactly like a hash that does not exist.
func (s *Server) commitOf(ctx context.Context, uri, hash string) (store.Commit, error) {
	c, err := s.Store.GetCommit(ctx, hash)
	if err == nil && c.URI != uri {
		return store.Commit{}, store.ErrNotFound
	}
	return c, err
}

func diffCommitErr(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return status.Error(codes.NotFound, "commit not found")
	}
	return storeError(context.Background(), "diff commits", err)
}

// getByRef serves a specific version (branch tip or commit) rather than the
// served HEAD — the version-pinning path. Not cached: pinned reads are rarer
// than HEAD reads, and the cache is keyed by URI alone.
func (s *Server) getByRef(ctx context.Context, uri, ref string) (*pb.GetPromptResponse, error) {
	c, err := s.Store.Resolve(ctx, uri, ref)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrBranchNotFound) {
		return nil, status.Errorf(codes.NotFound, "ref %q not found for %q", ref, uri)
	}
	if err != nil {
		return nil, storeError(ctx, "resolve", err)
	}
	if err := validate.Prompt(uri, c.Template, c.Slots); err != nil {
		return nil, status.Errorf(codes.DataLoss, "stored prompt invalid: %v", err)
	}
	return &pb.GetPromptResponse{Uri: uri, Template: c.Template, Slots: c.Slots, VersionHash: c.VersionHash, CommitHash: c.Hash}, nil
}

// SetBranch points a branch at an existing commit (rollback / pin). Moving main
// changes the served HEAD, so it invalidates the cache and notifies subscribers
// with the classification of the change away from the old HEAD.
func (s *Server) SetBranch(ctx context.Context, req *pb.SetBranchRequest) (*pb.SetBranchResponse, error) {
	if err := auth.Authorize(ctx, req.GetUri()); err != nil {
		return nil, err
	}
	if err := auth.RequireWrite(ctx); err != nil {
		return nil, err
	}
	if req.GetCommitHash() == "" {
		return nil, status.Error(codes.InvalidArgument, "commit_hash required")
	}
	branch := branchOr(req.GetBranch())
	prevT := ""
	if branch == store.DefaultBranch {
		if prev, err := s.Store.Get(ctx, req.GetUri()); err == nil {
			prevT = prev.Template
		}
	}
	c, err := s.Store.SetBranch(ctx, req.GetUri(), branch, req.GetCommitHash())
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "commit %q not found for %q", req.GetCommitHash(), req.GetUri())
	}
	if err != nil {
		return nil, storeError(ctx, "set branch", err)
	}
	if branch == store.DefaultBranch {
		// Rollback is the emergency lever — it is pulled because a bad prompt is
		// live. Silently leaving readers on the cached bad version is the worst
		// possible outcome, so a failed invalidation fails the rollback.
		if err := invalidate(s.Cache, req.GetUri()); err != nil {
			return nil, err
		}
		if s.Notifier != nil {
			_ = s.Notifier.Publish(req.GetUri(), c.VersionHash, c.Hash, s.classify(ctx, prevT, c.Template))
		}
	}
	return &pb.SetBranchResponse{VersionHash: c.VersionHash}, nil
}

// classify returns the semantic diff verdict for an edit from oldT to newT, ""
// when there is no embedder, no prior version, or the diff errors. The embedder
// runs under ctx, so a cancelled RPC stops its embedding calls.
func (s *Server) classify(ctx context.Context, oldT, newT string) string {
	if s.Embedder == nil || oldT == "" {
		return ""
	}
	res, err := semdiff.AnalyzeContext(ctx, s.Embedder, splitLines(oldT), splitLines(newT))
	if err != nil && ctx.Err() != nil {
		// The RPC was cancelled or timed out mid-verdict. PublishPrompt fails
		// before writing; merge and rollback have already written, so their
		// notification goes out held as structural rather than empty, which
		// agents could misread as safe. Checked on ctx, not err, so the
		// embedder's own per-call timeout still takes the logged path below.
		return "structural"
	}
	if errors.Is(err, semdiff.ErrTooLarge) {
		// Too large to analyze is not "no change": hold it like a structural
		// change rather than let agents auto-reload something nobody measured.
		return "structural"
	}
	if err != nil {
		// A publish is not failed over this — the version is durable and correct,
		// and the verdict is advisory. But it must not vanish silently: the
		// documented agent pattern is "auto-reload unless the verdict is
		// structural", so an empty verdict reads as safe. An operator whose
		// embedding endpoint is misconfigured would otherwise see every change
		// auto-reload with no signal and nothing in the log to explain it.
		log.Printf("classify: semantic verdict unavailable, notifying without one: %v", err)
		return ""
	}
	return semdiff.Worst(res)
}

// diff runs the semantic propagation diff between two templates and maps it to
// the wire type. Shared by DiffPrompt and DiffCommits.
func (s *Server) diff(ctx context.Context, oldT, newT string) (*pb.DiffPromptResponse, error) {
	results, err := semdiff.AnalyzeContext(ctx, s.Embedder, splitLines(oldT), splitLines(newT))
	if err != nil && ctx.Err() != nil {
		return nil, storeError(ctx, "diff", ctx.Err()) // Canceled / DeadlineExceeded
	}
	if errors.Is(err, semdiff.ErrTooLarge) {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err != nil {
		// The embedding endpoint URL and key can appear in transport errors.
		log.Printf("diff: %v", err)
		return nil, status.Error(codes.Internal, "diff failed")
	}
	resp := &pb.DiffPromptResponse{Changes: make([]*pb.Change, len(results))}
	for i, r := range results {
		resp.Changes[i] = &pb.Change{
			OldStart:       int32(r.Change.OldStart),
			OldEnd:         int32(r.Change.OldEnd),
			NewStart:       int32(r.Change.NewStart),
			NewEnd:         int32(r.Change.NewEnd),
			Kind:           semdiff.Kind(r.Change),
			PointDelta:     r.Signal2,
			Up:             toWindows(r.Up.Curve),
			Down:           toWindows(r.Down.Curve),
			UpBoundary:     r.Up.StoppedAtBoundary,
			DownBoundary:   r.Down.StoppedAtBoundary,
			Classification: r.Class,
		}
	}
	return resp, nil
}

func toWindows(ws []semdiff.Window) []*pb.Window {
	out := make([]*pb.Window, len(ws))
	for i, w := range ws {
		out[i] = &pb.Window{Radius: int32(w.Radius), Delta: w.Delta}
	}
	return out
}

// splitLines splits a template into lines for the semantic diff. Both sides are
// normalised to end in one newline first, so "a" and "a\n" diff the same (files
// and echo add one; API callers may not). Normalising towards the newline, not
// away from it, keeps an edit of the last text line a single "replace": semdiff
// reports an edit of the very last element as delete + insert (priompt/proto#5).
func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return strings.Split(s, "\n")
}
