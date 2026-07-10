package manager

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/gitops"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
	"github.com/pliu/codey/internal/store"
)

// --- fakes & helpers -------------------------------------------------------

// fakeProvider implements hosting.Provider backed by a local bare git repo,
// so clone/push in the manager hit a real git remote while the PR surface is
// scripted by the test.
//
// mu guards mutable result slices/counters written from agent goroutines
// (PostComment, CreatePR, …) so concurrent work units and the test goroutine
// do not race under go test -race.
type fakeProvider struct {
	mu sync.Mutex

	bare                  string // clone URL: path of the local bare repo
	state                 string // PRInfo state
	headSHA               string // PRInfo head
	prInfoErr             error  // when set, PRInfo returns this error
	feedback              []session.Feedback
	commits               []session.Commit // CompareCommits result
	posted                []string
	prCount               int
	prBodies              []string // captured PR bodies
	createPRStarted       chan struct{}
	continueCreatePR      chan struct{}
	searchIssues          []session.Issue
	issueState            string // IssueState ("" = open)
	issueComments         []session.Feedback
	removedLabels         []string
	postCommentStarted    chan struct{}
	continuePostComment   chan struct{}
	postCommentFinished   chan struct{} // optional: signaled after each PostComment
	searchPRs             []session.PullRequest
	prComments            []session.Comment
	diffLines             map[string]map[int]bool
	postedReviews         []session.Review
	existingReviewMarkers []string
}

func (f *fakeProvider) Name() string { return "fake" }
func (f *fakeProvider) Match(u string) (string, string, bool) {
	return "owner", "repo", true
}
func (f *fakeProvider) CloneURL(owner, repo string) string { return f.bare }
func (f *fakeProvider) SelfLogin(ctx context.Context) (string, error) {
	return "codey-bot", nil
}
func (f *fakeProvider) EnsureRepo(ctx context.Context, owner, repo string, private bool) error {
	if _, err := os.Stat(f.bare); os.IsNotExist(err) {
		return gitT(nil, "", "init", "--bare", f.bare)
	}
	return nil
}
func (f *fakeProvider) CreatePR(ctx context.Context, owner, repo, title, body, head, base string) (int, string, error) {
	if f.createPRStarted != nil {
		select {
		case f.createPRStarted <- struct{}{}:
		default:
		}
	}
	if f.continueCreatePR != nil {
		<-f.continueCreatePR
	}
	f.mu.Lock()
	f.prCount++
	n := f.prCount
	f.prBodies = append(f.prBodies, body)
	f.mu.Unlock()
	return n, "http://fake/pr/1", nil
}
func (f *fakeProvider) SearchOpenIssuesByLabel(ctx context.Context, label string) ([]session.Issue, error) {
	return f.searchIssues, nil
}
func (f *fakeProvider) IssueState(ctx context.Context, owner, repo string, number int) (string, error) {
	if f.issueState == "" {
		return hosting.IssueOpen, nil
	}
	return f.issueState, nil
}
func (f *fakeProvider) ListIssueCommentsSince(ctx context.Context, owner, repo string, number int, since time.Time) ([]session.Feedback, error) {
	var out []session.Feedback
	for _, c := range f.issueComments {
		if c.CreatedAt.After(since) {
			out = append(out, c)
		}
	}
	return out, nil
}
func (f *fakeProvider) PRInfo(ctx context.Context, owner, repo string, number int) (string, string, error) {
	if f.prInfoErr != nil {
		return "", "", f.prInfoErr
	}
	return f.state, f.headSHA, nil
}
func (f *fakeProvider) SearchOpenPRsByComment(ctx context.Context, trigger, commenter string, updatedSince time.Time) ([]session.PullRequest, error) {
	return f.searchPRs, nil
}
func (f *fakeProvider) ListPRConversationCommentsSince(ctx context.Context, owner, repo string, number int, since time.Time) ([]session.Comment, error) {
	var out []session.Comment
	for _, cm := range f.prComments {
		if cm.CreatedAt.After(since) {
			out = append(out, cm)
		}
	}
	return out, nil
}
func (f *fakeProvider) PRDiffLines(ctx context.Context, owner, repo string, number int) (map[string]map[int]bool, error) {
	return f.diffLines, nil
}
func (f *fakeProvider) PostReview(ctx context.Context, owner, repo string, number int, headSHA string, review session.Review) error {
	f.mu.Lock()
	f.postedReviews = append(f.postedReviews, review)
	f.mu.Unlock()
	return nil
}
func (f *fakeProvider) ReviewWithMarkerExists(ctx context.Context, owner, repo string, number int, marker string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.existingReviewMarkers {
		if m == marker {
			return true, nil
		}
	}
	for _, r := range f.postedReviews {
		if strings.Contains(r.Body, marker) {
			return true, nil
		}
	}
	return false, nil
}
func (f *fakeProvider) ListFeedbackSince(ctx context.Context, owner, repo string, number int, since time.Time) ([]session.Feedback, error) {
	var out []session.Feedback
	for _, fb := range f.feedback {
		if fb.CreatedAt.After(since) {
			out = append(out, fb)
		}
	}
	return out, nil
}
func (f *fakeProvider) CompareCommits(ctx context.Context, owner, repo, base, head string) ([]session.Commit, error) {
	return f.commits, nil
}
func (f *fakeProvider) PostComment(ctx context.Context, owner, repo string, number int, body string) error {
	if f.postCommentStarted != nil {
		select {
		case f.postCommentStarted <- struct{}{}:
		default:
		}
	}
	if f.continuePostComment != nil {
		<-f.continuePostComment
	}
	f.mu.Lock()
	f.posted = append(f.posted, body)
	f.mu.Unlock()
	if f.postCommentFinished != nil {
		select {
		case f.postCommentFinished <- struct{}{}:
		default:
		}
	}
	return nil
}
func (f *fakeProvider) RemoveLabel(ctx context.Context, owner, repo string, number int, label string) error {
	f.mu.Lock()
	f.removedLabels = append(f.removedLabels, label)
	f.mu.Unlock()
	return nil
}

// postedSnapshot returns a copy of posted comments (safe for concurrent use).
func (f *fakeProvider) postedSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.posted...)
}

var _ hosting.Provider = (*fakeProvider)(nil)

// gitT runs a git command; with a nil *testing.T it returns the error instead
// of failing (for use inside fakes).
func gitT(t *testing.T, dir string, args ...string) error {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	if err != nil && t != nil {
		t.Helper()
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return err
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out))
}

// seedOrigin creates a bare repo with one commit on main, authored by Alice.
func seedOrigin(t *testing.T, dir string) string {
	t.Helper()
	bare := filepath.Join(dir, "origin.git")
	gitT(t, "", "init", "--bare", "-b", "main", bare)
	seed := filepath.Join(dir, "seed")
	gitT(t, "", "clone", bare, seed)
	gitT(t, seed, "checkout", "-B", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("# seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, seed, "add", "-A")
	gitT(t, seed, "-c", "user.name=Alice", "-c", "user.email=alice@example.com", "commit", "-m", "seed")
	gitT(t, seed, "push", "-u", "origin", "main")
	return bare
}

func seedPullRef(t *testing.T, bare string, number int) string {
	t.Helper()
	work := filepath.Join(t.TempDir(), "pr")
	gitT(t, "", "clone", bare, work)
	gitT(t, work, "checkout", "-B", "feature")
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("# seed\n\nreview me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, work, "add", "-A")
	gitT(t, work, "-c", "user.name=Alice", "-c", "user.email=alice@example.com", "commit", "-m", "feature")
	sha := gitOut(t, work, "rev-parse", "HEAD")
	gitT(t, work, "push", "origin", fmt.Sprintf("HEAD:refs/pull/%d/head", number))
	return sha
}

func rejectPushesWithMessage(t *testing.T, bare, message string) {
	t.Helper()
	rejectPushesWithMessageForAttempts(t, bare, message, -1)
}

func rejectPushesWithMessageForAttempts(t *testing.T, bare, message string, attempts int) {
	t.Helper()
	hook := filepath.Join(bare, "hooks", "pre-receive")
	script := fmt.Sprintf(`#!/bin/sh
count_file="$(dirname "$0")/pre-receive.count"
count=0
if [ -f "$count_file" ]; then
	count=$(cat "$count_file")
fi
count=$((count + 1))
printf '%%s\n' "$count" > "$count_file"
if [ %d -lt 0 ] || [ "$count" -le %d ]; then
	cat >&2 <<'CODEY_EOF'
%s
CODEY_EOF
	exit 1
fi
exit 0
`, attempts, attempts, message)
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func rejectPushesWithWorkflowScopeError(t *testing.T, bare string) {
	t.Helper()
	rejectPushesWithMessage(t, bare, "refusing to allow a Personal Access Token to create or update workflow `.github/workflows/ci.yml` without `workflow` scope")
}

// recordingNotifier captures emitted events for assertions.
type recordingNotifier struct {
	mu     sync.Mutex
	events []session.Event
}

func (r *recordingNotifier) Notify(_ context.Context, e session.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func (r *recordingNotifier) types() []session.EventType {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]session.EventType, len(r.events))
	for i, e := range r.events {
		out[i] = e.Type
	}
	return out
}

func newTestManager(t *testing.T, fake *fakeProvider) (*Manager, store.Store) {
	m, st, _ := newTestManagerN(t, fake)
	return m, st
}

func newTestManagerN(t *testing.T, fake *fakeProvider) (*Manager, store.Store, *recordingNotifier) {
	t.Helper()
	st, err := store.NewSQLite(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := Config{
		DataDir:              t.TempDir(),
		AgentTimeout:         time.Minute,
		MaxConsecutiveErrors: 3,
	}
	rec := &recordingNotifier{}
	// Register stub agents so CreateSession validation passes; lifecycle tests
	// drive behavior via runAgentOverride, the dispatch test via these fns.
	agents := agent.NewRegistry("claude", &stubAgent{name: "claude"}, &stubAgent{name: "codex"})
	m := New(st, hosting.NewRegistry(fake), agents, rec, cfg)
	// Make random agent selection deterministic: always pick the first available
	// agent (claude, since Names() is sorted), so lifecycle tests that create a
	// session without naming an agent run on claude.
	m.randIntn = func(int) int { return 0 }
	return m, st, rec
}

// agentStub returns a runAgentOverride stub that writes the given files into
// the workspace and reports done with the given result text.
func agentStub(result string, files map[string]string) func(context.Context, string, string, string) (*agent.Result, error) {
	return func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(workdir, name), []byte(content), 0o644); err != nil {
				return nil, err
			}
		}
		return &agent.Result{SessionID: "cs-1", Result: result, CostUSD: 0.01}, nil
	}
}

// stubAgent is a fake agent.Agent for exercising real per-session dispatch
// (when runAgentOverride is not set).
type stubAgent struct {
	name string
	fn   func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error)
}

func (s *stubAgent) Name() string { return s.name }
func (s *stubAgent) Run(ctx context.Context, wd, p, r string) (*agent.Result, error) {
	if s.fn == nil {
		return nil, fmt.Errorf("stubAgent %q has no behavior set", s.name)
	}
	return s.fn(ctx, wd, p, r)
}

func waitStatus(t *testing.T, st store.Store, id string, want session.Status) session.Session {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		s, ok, err := st.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if ok && s.Status == want {
			return s
		}
		if ok && s.Status == session.StatusError {
			t.Fatalf("session entered error state: %s", s.Error)
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for status %q", want)
	return session.Session{}
}

func waitInitialIdle(t *testing.T, m *Manager, id string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		m.initialMu.Lock()
		inflight := m.initialInflight[id]
		m.initialMu.Unlock()
		if !inflight {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for initial task %s to finish", id)
}

// startSession runs the initial implement-and-open-PR flow to completion and
// returns the watching session — shared setup for the work-unit tests.
func startSession(t *testing.T, m *Manager, st store.Store) session.Session {
	t.Helper()
	m.runAgentOverride = agentStub("Implemented the feature.", map[string]string{"feature.txt": "v1\n"})
	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "add a feature"})
	if err != nil {
		t.Fatal(err)
	}
	return waitStatus(t, st, s.ID, session.StatusWatching)
}

// --- tests ------------------------------------------------------------------

func TestInitialTaskOpensPR(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)

	s := startSession(t, m, st)

	if s.PRNumber != 1 || s.PRURL != "http://fake/pr/1" {
		t.Fatalf("PR not recorded: %+v", s)
	}
	if s.AgentSessionID != "cs-1" {
		t.Fatalf("claude session id = %q", s.AgentSessionID)
	}
	if math.Abs(s.TotalCostUSD-0.01) > 0.000001 {
		t.Fatalf("total cost = %.6f, want 0.01", s.TotalCostUSD)
	}
	if len(s.Interactions) != 1 {
		t.Fatalf("interactions = %+v, want one initial run", s.Interactions)
	}
	if s.Interactions[0].Kind != "initial" || math.Abs(s.Interactions[0].CostUSD-0.01) > 0.000001 {
		t.Fatalf("initial interaction = %+v", s.Interactions[0])
	}
	if s.Interactions[0].StartedAt.IsZero() || s.Interactions[0].CompletedAt.IsZero() || s.Interactions[0].CompletedAt.Before(s.Interactions[0].StartedAt) {
		t.Fatalf("initial interaction timestamps = %+v", s.Interactions[0])
	}
	if math.Abs(s.TotalTimeSeconds-s.Interactions[0].DurationSeconds) > 0.000001 {
		t.Fatalf("total time %.6f != interaction duration %.6f", s.TotalTimeSeconds, s.Interactions[0].DurationSeconds)
	}
	if s.BaseBranch != "main" {
		t.Fatalf("base branch = %q", s.BaseBranch)
	}
	// The branch in origin must match the recorded head cursor.
	if got := gitOut(t, fake.bare, "rev-parse", s.Branch); got != s.LastHeadSHA {
		t.Fatalf("origin %s = %s, LastHeadSHA = %s", s.Branch, got, s.LastHeadSHA)
	}
	// Workspace is released between work units.
	if _, err := os.Stat(s.Workspace); !os.IsNotExist(err) {
		t.Fatalf("workspace should be deleted, stat err = %v", err)
	}
}

func TestCloseDuringInitialPRCreationStaysClosed(t *testing.T) {
	fake := &fakeProvider{
		bare:             seedOrigin(t, t.TempDir()),
		createPRStarted:  make(chan struct{}, 1),
		continueCreatePR: make(chan struct{}),
	}
	m, st := newTestManager(t, fake)
	m.runAgentOverride = agentStub("Implemented the feature.", map[string]string{"feature.txt": "v1\n"})

	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "add a feature"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-fake.createPRStarted:
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for initial task to start PR creation")
	}

	if err := m.CloseSession(s.ID); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	waitStatus(t, st, s.ID, session.StatusClosed)

	close(fake.continueCreatePR)
	waitInitialIdle(t, m, s.ID)

	cur, _, err := st.Get(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Status != session.StatusClosed {
		t.Fatalf("status = %q, want closed", cur.Status)
	}
	if cur.PRNumber != 0 {
		t.Fatalf("closed session recorded stale PR number %d", cur.PRNumber)
	}
	if fake.prCount != 1 {
		t.Fatalf("expected the in-flight PR creation to finish once, got %d", fake.prCount)
	}
}

func TestFeedbackAddressedAndPushed(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	commentAt := time.Now().UTC().Add(time.Second)
	fake.feedback = []session.Feedback{
		{Kind: "comment", Author: "alice", Body: "please rename the file", CreatedAt: commentAt},
	}
	var gotPrompt, gotResume string
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		gotPrompt, gotResume = prompt, resume
		if err := os.WriteFile(filepath.Join(workdir, "feature.txt"), []byte("v2\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-1", Result: "Renamed as requested.", CostUSD: 0.02}, nil
	}

	m.PollOnce()
	s2 := waitStatus(t, st, s.ID, session.StatusWatching)

	if gotResume != "cs-1" {
		t.Fatalf("work unit should resume the claude session, got resume=%q", gotResume)
	}
	if !strings.Contains(gotPrompt, "please rename the file") {
		t.Fatalf("prompt missing the comment:\n%s", gotPrompt)
	}
	if len(fake.posted) != 1 || !strings.Contains(fake.posted[0], "Renamed as requested.") {
		t.Fatalf("reply not posted: %v", fake.posted)
	}
	if !strings.Contains(fake.posted[0], commentMarker) {
		t.Fatal("reply should carry the codey marker")
	}
	if !strings.Contains(fake.posted[0], "Reply by `claude`") {
		t.Fatalf("reply should name the agent that made it: %q", fake.posted[0])
	}
	if s2.LastHeadSHA == s.LastHeadSHA {
		t.Fatal("head cursor should advance after pushing changes")
	}
	if got := gitOut(t, fake.bare, "rev-parse", s.Branch); got != s2.LastHeadSHA {
		t.Fatalf("pushed sha mismatch: origin=%s cursor=%s", got, s2.LastHeadSHA)
	}
	if !s2.LastCheckedAt.After(commentAt) {
		t.Fatal("comment cursor should advance past the handled comment")
	}
	if len(s2.Interactions) != 2 {
		t.Fatalf("interactions = %+v, want initial + feedback", s2.Interactions)
	}
	if s2.Interactions[1].Kind != "feedback" || math.Abs(s2.Interactions[1].CostUSD-0.02) > 0.000001 {
		t.Fatalf("feedback interaction = %+v", s2.Interactions[1])
	}
	if math.Abs(s2.TotalCostUSD-0.03) > 0.000001 {
		t.Fatalf("total cost = %.6f, want 0.03", s2.TotalCostUSD)
	}
	if s2.TotalTimeSeconds+0.000001 < s2.Interactions[0].DurationSeconds+s2.Interactions[1].DurationSeconds {
		t.Fatalf("total time %.6f, interactions = %+v", s2.TotalTimeSeconds, s2.Interactions)
	}

	// Same feedback again: now filtered by the cursor, no new work.
	called := false
	m.runAgentOverride = func(context.Context, string, string, string) (*agent.Result, error) {
		called = true
		return nil, nil
	}
	fake.headSHA = s2.LastHeadSHA
	m.PollOnce()
	if called {
		t.Fatal("already-handled feedback must not trigger another work unit")
	}
}

func TestNonRetryablePushErrorCommentsAndAdvancesCursor(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, rec := newTestManagerN(t, fake)
	s := startSession(t, m, st)
	rejectPushesWithWorkflowScopeError(t, fake.bare)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	commentAt := time.Now().UTC().Add(time.Second)
	fake.feedback = []session.Feedback{
		{Kind: session.KindComment, Author: "alice", Body: "please add CI", CreatedAt: commentAt},
	}
	var calls atomic.Int32
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		calls.Add(1)
		path := filepath.Join(workdir, ".github", "workflows")
		if err := os.MkdirAll(path, 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(path, "ci.yml"), []byte("name: CI\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-1", Result: "Added CI."}, nil
	}

	m.PollOnce()
	cur := waitStatus(t, st, s.ID, session.StatusWatching)

	if len(fake.posted) != 1 {
		t.Fatalf("expected one PR comment with the push error, got %d", len(fake.posted))
	}
	if !strings.Contains(fake.posted[0], "non-retryable error") ||
		!strings.Contains(fake.posted[0], "without `workflow` scope") ||
		!strings.Contains(fake.posted[0], commentMarker) {
		t.Fatalf("push error comment missing details or marker:\n%s", fake.posted[0])
	}
	if !cur.LastCheckedAt.After(commentAt) {
		t.Fatal("comment cursor should advance past the handled feedback")
	}
	if cur.LastHeadSHA != s.LastHeadSHA {
		t.Fatalf("head cursor = %s, want original head %s", cur.LastHeadSHA, s.LastHeadSHA)
	}
	if !strings.Contains(cur.Error, "refusing to allow") {
		t.Fatalf("session error should retain the push failure, got %q", cur.Error)
	}
	if !slices.Contains(rec.types(), session.EventError) {
		t.Fatalf("expected an error notification event, got %v", rec.types())
	}

	m.PollOnce()
	if calls.Load() != 1 {
		t.Fatalf("same feedback should not be retried after non-retryable push rejection, agent ran %d times", calls.Load())
	}
}

func TestRetryablePushErrorRetriesWithoutRegenerating(t *testing.T) {
	oldInitial, oldMax := retryablePushInitialBackoff, retryablePushMaxBackoff
	retryablePushInitialBackoff = time.Millisecond
	retryablePushMaxBackoff = time.Millisecond
	t.Cleanup(func() {
		retryablePushInitialBackoff = oldInitial
		retryablePushMaxBackoff = oldMax
	})

	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, rec := newTestManagerN(t, fake)
	s := startSession(t, m, st)
	rejectPushesWithMessageForAttempts(t, fake.bare, "fatal: unable to access 'https://github.com/owner/repo.git/': Could not resolve host: github.com", 1)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	commentAt := time.Now().UTC().Add(time.Second)
	fake.feedback = []session.Feedback{
		{Kind: session.KindComment, Author: "alice", Body: "please add CI", CreatedAt: commentAt},
	}
	var calls atomic.Int32
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		calls.Add(1)
		if err := os.WriteFile(filepath.Join(workdir, "retry.txt"), []byte(fmt.Sprintf("attempt %d\n", calls.Load())), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-1", Result: "Updated."}, nil
	}

	m.PollOnce()
	cur := waitStatus(t, st, s.ID, session.StatusWatching)

	if calls.Load() != 1 {
		t.Fatalf("agent should not rerun for retryable push retry, ran %d times", calls.Load())
	}
	if countRaw, err := os.ReadFile(filepath.Join(fake.bare, "hooks", "pre-receive.count")); err != nil {
		t.Fatal(err)
	} else if strings.TrimSpace(string(countRaw)) != "2" {
		t.Fatalf("expected two push attempts, got %q", strings.TrimSpace(string(countRaw)))
	}
	if len(fake.posted) != 1 || !strings.Contains(fake.posted[0], "Updated.") {
		t.Fatalf("retryable push should eventually post the agent reply, got %v", fake.posted)
	}
	if !cur.LastCheckedAt.After(commentAt) {
		t.Fatal("comment cursor should advance after retryable push eventually succeeds")
	}
	if cur.LastHeadSHA == s.LastHeadSHA {
		t.Fatal("head cursor should advance after retryable push eventually succeeds")
	}
	if cur.Error != "" {
		t.Fatalf("retryable push error should not remain on the session after success, got %q", cur.Error)
	}
	if slices.Contains(rec.types(), session.EventError) {
		t.Fatalf("retryable push error should not emit error event, got %v", rec.types())
	}
}

// TestPollLaunchesWorkUnitsWithoutBlocking proves that discovering work on a
// watched PR only claims+launches the agent in a goroutine: PollOnce returns
// while the agent is still running, so a long turn cannot stall other sessions.
func TestPollLaunchesWorkUnitsWithoutBlocking(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s1 := startSession(t, m, st)
	s2 := startSession(t, m, st)

	fake.state = hosting.PROpen
	fake.headSHA = s1.LastHeadSHA
	fake.feedback = []session.Feedback{
		{Kind: "comment", Author: "alice", Body: "please fix both", CreatedAt: time.Now().UTC().Add(time.Second)},
	}

	started := make(chan string, 2)
	release := make(chan struct{})
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		started <- workdir
		<-release
		return &agent.Result{SessionID: "cs-block", Result: "ok"}, nil
	}

	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		m.PollOnce()
	}()

	select {
	case <-pollDone:
	case <-time.After(10 * time.Second):
		t.Fatal("PollOnce blocked while work units were still running")
	}

	got := map[string]bool{}
	deadline := time.Now().Add(10 * time.Second)
	for len(got) < 2 && time.Now().Before(deadline) {
		select {
		case wd := <-started:
			got[wd] = true
		case <-time.After(time.Second):
		}
	}
	if len(got) != 2 {
		close(release)
		t.Fatalf("expected both sessions' work units to start during one poll, got %d", len(got))
	}
	for _, s := range []session.Session{s1, s2} {
		cur, _, err := st.Get(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		if cur.Status != session.StatusWorking {
			t.Fatalf("session %s status = %q, want working while agent runs", s.ID, cur.Status)
		}
	}

	close(release)
	waitStatus(t, st, s1.ID, session.StatusWatching)
	waitStatus(t, st, s2.ID, session.StatusWatching)
}

// TestPollRecoversStuckWorkingClaim: if a session is left in working after a
// completed unit (final watching flip failed) and is not in-flight, the next
// poll releases it back to watching so it is not stranded forever.
func TestPollRecoversStuckWorkingClaim(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)

	// Simulate a completed work unit that failed its final status flip.
	if err := st.Update(s.ID, func(x *session.Session) {
		x.Status = session.StatusWorking
	}); err != nil {
		t.Fatal(err)
	}
	if m.taskInflight(s.ID) {
		t.Fatal("session should not be marked in-flight")
	}

	m.PollOnce()
	cur := waitStatus(t, st, s.ID, session.StatusWatching)
	if cur.PRNumber == 0 {
		t.Fatal("recovery must not clear the PR")
	}
}

func TestCloseDuringWorkUnitReplyStaysClosed(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	fake.feedback = []session.Feedback{
		{Kind: session.KindComment, Author: "alice", Body: "please update this", CreatedAt: time.Now().UTC().Add(time.Second)},
	}
	fake.postCommentStarted = make(chan struct{}, 1)
	fake.continuePostComment = make(chan struct{})
	fake.postCommentFinished = make(chan struct{}, 1)
	m.runAgentOverride = agentStub("Updated.", map[string]string{"feature.txt": "v2\n"})

	// PollOnce only discovers and launches the work unit; the agent runs in a
	// goroutine so closing mid-reply does not require waiting for the poll tick.
	m.PollOnce()
	select {
	case <-fake.postCommentStarted:
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for work unit to start posting its reply")
	}

	if err := m.CloseSession(s.ID); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	waitStatus(t, st, s.ID, session.StatusClosed)

	close(fake.continuePostComment)
	select {
	case <-fake.postCommentFinished:
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for in-flight work unit to finish PostComment")
	}

	cur, _, err := st.Get(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Status != session.StatusClosed {
		t.Fatalf("status = %q, want closed", cur.Status)
	}
}

// rewindCursor moves a session's comment cursor into the past so tests can
// place feedback at arbitrary ages relative to now (the cursor is otherwise
// pinned to creation time, which would filter out backdated comments).
func rewindCursor(t *testing.T, st store.Store, id string, d time.Duration) session.Session {
	t.Helper()
	if err := st.Update(id, func(x *session.Session) {
		x.LastCheckedAt = time.Now().UTC().Add(-d)
	}); err != nil {
		t.Fatal(err)
	}
	s, _, err := st.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestReviewCommentsBatchedUntilQuiet(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)
	s = rewindCursor(t, st, s.ID, time.Hour)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	var called atomic.Bool
	m.runAgentOverride = func(ctx context.Context, wd, p, r string) (*agent.Result, error) {
		called.Store(true)
		return &agent.Result{SessionID: "cs-1", Result: "Addressed review."}, nil
	}

	// A recent inline comment is held, not run immediately.
	fake.feedback = []session.Feedback{
		{Kind: "review_comment", Author: "alice", Body: "nit: rename", CreatedAt: time.Now().UTC().Add(-2 * time.Minute)},
	}
	m.PollOnce()
	if called.Load() {
		t.Fatal("a recent inline comment should be batched, not run immediately")
	}
	if len(fake.postedSnapshot()) != 0 {
		t.Fatalf("no reply expected while batching, got %v", fake.postedSnapshot())
	}
	if s2, _, _ := st.Get(s.ID); !s2.LastCheckedAt.Equal(s.LastCheckedAt) {
		t.Fatal("comment cursor must not advance while batching")
	}

	// Once the window has elapsed since the newest inline comment, it runs.
	fake.feedback = []session.Feedback{
		{Kind: "review_comment", Author: "alice", Body: "nit: rename", CreatedAt: time.Now().UTC().Add(-(reviewCommentBatchWindow + time.Minute))},
	}
	m.PollOnce()
	waitStatus(t, st, s.ID, session.StatusWatching)
	if !called.Load() {
		t.Fatal("an inline comment older than the batch window should run")
	}
	posted := fake.postedSnapshot()
	if len(posted) != 1 || !strings.Contains(posted[0], "Addressed review.") {
		t.Fatalf("expected one reply after the window elapsed, got %v", posted)
	}
}

// TestReviewBatchWait covers the batch-window decision matrix directly;
// TestReviewCommentsBatchedUntilQuiet proves checkSession actually wires it in.
func TestReviewBatchWait(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	at := func(min int) time.Time { return now.Add(time.Duration(min) * time.Minute) }
	fb := func(kind string, min int) session.Feedback {
		return session.Feedback{Kind: kind, CreatedAt: at(min)}
	}
	tests := []struct {
		name     string
		feedback []session.Feedback
		wantHold bool
	}{
		{"empty", nil, false},
		{"regular comment only", []session.Feedback{fb(session.KindComment, -1)}, false},
		{"review summary only", []session.Feedback{fb(session.KindReview, -1)}, false},
		{"recent inline held", []session.Feedback{fb(session.KindReviewComment, -5)}, true},
		{"aged inline runs", []session.Feedback{fb(session.KindReviewComment, -20)}, false},
		{"regular does not bypass recent inline", []session.Feedback{fb(session.KindComment, -1), fb(session.KindReviewComment, -2)}, true},
		{"keys off newest inline", []session.Feedback{fb(session.KindReviewComment, -20), fb(session.KindReviewComment, -3)}, true},
		{"all inline aged runs", []session.Feedback{fb(session.KindReviewComment, -20), fb(session.KindReviewComment, -16)}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if hold := reviewBatchWait(tt.feedback, now) > 0; hold != tt.wantHold {
				t.Fatalf("hold = %v, want %v", hold, tt.wantHold)
			}
		})
	}
}

func TestCommentsFilteredByMarkerNotAuthor(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	at := time.Now().UTC().Add(time.Second)
	// One comment from the SAME account codey's token uses (fakeProvider's
	// SelfLogin is "codey-bot") — this must still be processed. One that
	// carries codey's marker — this must be ignored.
	fake.feedback = []session.Feedback{
		{Kind: "comment", Author: "codey-bot", Body: "please add a test", CreatedAt: at},
		{Kind: "comment", Author: "alice", Body: "earlier codey reply " + commentMarker, CreatedAt: at.Add(time.Millisecond)},
	}
	var gotPrompt string
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		gotPrompt = prompt
		return &agent.Result{SessionID: "cs-1", Result: "Added a test."}, nil
	}

	m.PollOnce()
	waitStatus(t, st, s.ID, session.StatusWatching)

	if !strings.Contains(gotPrompt, "please add a test") {
		t.Fatalf("same-account comment should be processed:\n%s", gotPrompt)
	}
	if strings.Contains(gotPrompt, commentMarker) {
		t.Fatal("marker-stamped comment should be filtered out")
	}
}

func TestReviewTriggerOnlyCommentDoesNotStartImplementWork(t *testing.T) {
	dir := t.TempDir()
	bare := seedOrigin(t, dir)
	fake := &fakeProvider{bare: bare}
	m, st := newTestManager(t, fake)
	m.cfg.PRReviewTrigger = "/codey review"
	s := startSession(t, m, st)
	// Review sessions clone pull/N/head; point it at the implement branch tip.
	_ = seedPullRef(t, bare, s.PRNumber)
	before := s.LastCheckedAt

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	at := time.Now().UTC().Add(time.Second)
	// Implement feedback path sees only the review trigger.
	fake.feedback = []session.Feedback{
		{Kind: session.KindComment, Author: "alice", Body: "/codey review", CreatedAt: at},
	}
	// Review-trigger discovery (separate from implement feedback).
	fake.searchPRs = []session.PullRequest{
		{Owner: "owner", Repo: "repo", Number: s.PRNumber, HTMLURL: s.PRURL},
	}
	fake.prComments = []session.Comment{
		{ID: 501, Author: "codey-bot", Body: "/codey review", CreatedAt: at},
	}
	fake.diffLines = map[string]map[int]bool{"feature.txt": {1: true}}

	// Review agent returns structured JSON; implement agent must not run.
	implementRan := false
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		if strings.Contains(prompt, "Produce only valid JSON") {
			return &agent.Result{SessionID: "rev-1", Result: `{"event":"COMMENT","summary":"LGTM","comments":[]}`}, nil
		}
		implementRan = true
		return &agent.Result{SessionID: "cs-1", Result: "should not run"}, nil
	}

	// One poll should: claim review session + skip implement work unit +
	// advance implement cursor past the trigger-only comments.
	m.PollOnce()
	cur := waitStatus(t, st, s.ID, session.StatusWatching)
	if implementRan {
		t.Fatal("review-trigger-only comments must not start implement work")
	}
	if !cur.LastCheckedAt.After(before) {
		t.Fatalf("implement cursor should advance past trigger-only comments: before=%v after=%v", before, cur.LastCheckedAt)
	}
	if !cur.LastCheckedAt.After(at) {
		t.Fatalf("implement cursor should pass the trigger timestamp %v, got %v", at, cur.LastCheckedAt)
	}

	// Drive the review task to completion (async via startReview).
	deadline := time.Now().Add(15 * time.Second)
	var review session.Session
	for time.Now().Before(deadline) {
		list, _ := st.List()
		for _, x := range list {
			if x.Mode == session.ModeReview && x.ReviewTriggerCommentID == 501 {
				review = x
				if x.Status == session.StatusReviewed {
					goto done
				}
			}
		}
		m.PollOnce()
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("expected a completed review session for the trigger comment, last=%+v", review)
done:
	if len(fake.postedReviews) != 1 {
		t.Fatalf("expected one posted review, got %d", len(fake.postedReviews))
	}
	// Implement session still watching; it never ran a work unit.
	cur, _, _ = st.Get(s.ID)
	if cur.Status != session.StatusWatching {
		t.Fatalf("implement session status = %s", cur.Status)
	}
	if implementRan {
		t.Fatal("implement work unit ran while completing the review session")
	}
}

func TestReviewTriggerInMiddleDoesNotDropEarlierComments(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	m.cfg.PRReviewTrigger = "/codey review"
	s := startSession(t, m, st)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	at := time.Now().UTC().Add(time.Second)
	// Real comment, then trigger, then another real comment — all in one poll.
	fake.feedback = []session.Feedback{
		{Kind: session.KindComment, Author: "alice", Body: "please fix the typo in foo", CreatedAt: at},
		{Kind: session.KindComment, Author: "bob", Body: "/codey review", CreatedAt: at.Add(time.Second)},
		{Kind: session.KindComment, Author: "carol", Body: "and add a unit test", CreatedAt: at.Add(2 * time.Second)},
	}
	var gotPrompt string
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		gotPrompt = prompt
		return &agent.Result{SessionID: "cs-1", Result: "Fixed and tested."}, nil
	}

	m.PollOnce()
	cur := waitStatus(t, st, s.ID, session.StatusWatching)

	if !strings.Contains(gotPrompt, "please fix the typo in foo") {
		t.Fatalf("earlier real comment lost from prompt:\n%s", gotPrompt)
	}
	if !strings.Contains(gotPrompt, "and add a unit test") {
		t.Fatalf("later real comment lost from prompt:\n%s", gotPrompt)
	}
	if strings.Contains(gotPrompt, "/codey review") {
		t.Fatalf("review trigger must be stripped from prompt:\n%s", gotPrompt)
	}
	// After a successful work unit, cursor may pass the whole batch (including the middle trigger).
	if !cur.LastCheckedAt.After(at.Add(2 * time.Second)) {
		t.Fatalf("cursor should pass latest real comment, got %v", cur.LastCheckedAt)
	}
}

func TestReviewTriggerStrippedFromMixedFeedbackPrompt(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	m.cfg.PRReviewTrigger = "/codey review"
	s := startSession(t, m, st)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	at := time.Now().UTC().Add(time.Second)
	fake.feedback = []session.Feedback{
		{Kind: session.KindComment, Author: "alice", Body: "please rename the helper", CreatedAt: at},
		{Kind: session.KindComment, Author: "bob", Body: "/codey review", CreatedAt: at.Add(time.Second)},
		{Kind: session.KindComment, Author: "carol", Body: "/codey review codex", CreatedAt: at.Add(2 * time.Second)},
	}
	var gotPrompt string
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		gotPrompt = prompt
		return &agent.Result{SessionID: "cs-1", Result: "Renamed."}, nil
	}

	m.PollOnce()
	cur := waitStatus(t, st, s.ID, session.StatusWatching)

	if !strings.Contains(gotPrompt, "please rename the helper") {
		t.Fatalf("real feedback missing from prompt:\n%s", gotPrompt)
	}
	if strings.Contains(gotPrompt, "/codey review") {
		t.Fatalf("review trigger comments must be stripped from prompt:\n%s", gotPrompt)
	}
	// Cursor must advance past the trailing trigger comments too (same successful batch).
	if !cur.LastCheckedAt.After(at.Add(2 * time.Second)) {
		t.Fatalf("cursor should pass latest trigger comment, got %v", cur.LastCheckedAt)
	}
}

func TestSplitReviewTriggerFeedback(t *testing.T) {
	in := []session.Feedback{
		{Kind: session.KindComment, Body: "fix the bug"},
		{Kind: session.KindComment, Body: "/codey review"},
		{Kind: session.KindComment, Body: "/codey review grok"},
		{Kind: session.KindReviewComment, Body: "/codey review", Path: "a.go", Line: 1},
		{Kind: session.KindComment, Body: "/codey reviewer"}, // not a match (no space after trigger)
	}
	actionable, triggers := splitReviewTriggerFeedback(in, "/codey review")
	if len(triggers) != 2 {
		t.Fatalf("triggers = %d, want 2: %+v", len(triggers), triggers)
	}
	if len(actionable) != 3 {
		t.Fatalf("actionable = %d, want 3: %+v", len(actionable), actionable)
	}
	// Default trigger when config is empty.
	_, triggers = splitReviewTriggerFeedback(
		[]session.Feedback{{Kind: session.KindComment, Body: "/codey review"}},
		"",
	)
	if len(triggers) != 1 {
		t.Fatalf("empty config should still strip /codey review, got %d", len(triggers))
	}
}

func TestPRReviewTriggerFullBackfillOnEmptyCursor(t *testing.T) {
	// A trigger comment older than the former now-10m default window must still
	// be claimed on the first poll when no meta cursor exists.
	dir := t.TempDir()
	bare := seedOrigin(t, dir)
	head := seedPullRef(t, bare, 1)
	old := time.Now().UTC().Add(-24 * time.Hour)
	fake := &fakeProvider{
		bare:    bare,
		state:   hosting.PROpen,
		headSHA: head,
		searchPRs: []session.PullRequest{{
			Owner: "owner", Repo: "repo", Number: 1, HTMLURL: "http://fake/pr/1",
		}},
		prComments: []session.Comment{{
			ID: 777, Author: "codey-bot", Body: "/codey review", CreatedAt: old,
		}},
		diffLines: map[string]map[int]bool{"README.md": {1: true}},
	}
	m, st := newTestManager(t, fake)
	m.cfg.PRReviewTrigger = "/codey review"
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		return &agent.Result{SessionID: "rev-old", Result: `{"event":"COMMENT","summary":"ok","comments":[]}`}, nil
	}

	m.PollOnce()
	deadline := time.Now().Add(15 * time.Second)
	var review session.Session
	for time.Now().Before(deadline) {
		list, _ := st.List()
		for _, s := range list {
			if s.Mode == session.ModeReview && s.ReviewTriggerCommentID == 777 {
				review = s
				if s.Status == session.StatusReviewed {
					goto done
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("expected backfill to claim old trigger comment 777, last=%+v", review)
done:
	raw, ok, err := st.GetMeta(prReviewCursorKey)
	if err != nil || !ok {
		t.Fatalf("cursor should lock after successful backfill: ok=%v err=%v", ok, err)
	}
	if _, err := time.Parse(time.RFC3339Nano, raw); err != nil {
		t.Fatalf("cursor value %q: %v", raw, err)
	}

	// Incremental poll must not create another session for the same comment.
	m.PollOnce()
	n := 0
	list, _ := st.List()
	for _, s := range list {
		if s.ReviewTriggerCommentID == 777 {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("expected one session for comment 777, got %d", n)
	}
}

func TestPRReviewTriggerUsesNamedAgentAndPostsStructuredReviewOnce(t *testing.T) {
	dir := t.TempDir()
	bare := seedOrigin(t, dir)
	head := seedPullRef(t, bare, 1)
	now := time.Now().UTC()
	fake := &fakeProvider{
		bare:    bare,
		state:   hosting.PROpen,
		headSHA: head,
		searchPRs: []session.PullRequest{{
			Owner: "owner", Repo: "repo", Number: 1, HTMLURL: "http://fake/pr/1",
		}},
		prComments: []session.Comment{{
			ID: 101, Author: "codey-bot", Body: "/codey review codex", CreatedAt: now,
		}},
		diffLines: map[string]map[int]bool{"README.md": {1: true}},
	}
	m, st := newTestManager(t, fake)
	m.cfg.PRReviewTrigger = "/codey review"
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		if !strings.Contains(prompt, "Produce only valid JSON") {
			t.Fatalf("review prompt should require JSON:\n%s", prompt)
		}
		return &agent.Result{SessionID: "review-1", Result: `{
			"event": "COMMENT",
			"summary": "Looks mostly good.",
			"comments": [
				{"path":"README.md","line":1,"body":"Consider a clearer heading."},
				{"path":"README.md","line":999,"body":"This cannot be placed."}
			]
		}`}, nil
	}

	m.PollOnce()
	var reviewSession session.Session
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		list, err := st.List()
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range list {
			if s.Mode == session.ModeReview {
				reviewSession = s
				break
			}
		}
		if reviewSession.ID != "" && reviewSession.Status == session.StatusReviewed {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if reviewSession.Status != session.StatusReviewed {
		t.Fatalf("review session not completed: %+v", reviewSession)
	}
	if reviewSession.ReviewTriggerCommentID != 101 {
		t.Fatalf("trigger comment id not stored: %+v", reviewSession)
	}
	if reviewSession.Agent != "codex" || reviewSession.AgentAutoSelected {
		t.Fatalf("named review agent was not pinned: %+v", reviewSession)
	}
	if len(fake.postedReviews) != 1 {
		t.Fatalf("expected one posted review, got %d", len(fake.postedReviews))
	}
	got := fake.postedReviews[0]
	if got.Event != "COMMENT" || !strings.Contains(got.Body, reviewMarker(reviewSession)) {
		t.Fatalf("review missing event/marker: %+v", got)
	}
	if !strings.Contains(got.Body, "Review by `codex`") {
		t.Fatalf("review body should name the selected agent: %q", got.Body)
	}
	if len(got.Comments) != 1 || got.Comments[0].Path != "README.md" || got.Comments[0].Line != 1 {
		t.Fatalf("valid inline comment not preserved: %+v", got.Comments)
	}
	if !strings.Contains(got.Body, "Unplaced inline comments") || !strings.Contains(got.Body, "This cannot be placed") {
		t.Fatalf("invalid inline comment not folded into body:\n%s", got.Body)
	}

	m.PollOnce()
	if len(fake.postedReviews) != 1 {
		t.Fatalf("same trigger comment should not post another review, got %d", len(fake.postedReviews))
	}
}

func TestParseReviewTrigger(t *testing.T) {
	const trigger = "/codey review"
	tests := []struct {
		name      string
		body      string
		wantAgent string
		wantMatch bool
	}{
		{name: "bare trigger", body: "/codey review", wantMatch: true},
		{name: "named agent", body: "/codey review codex", wantAgent: "codex", wantMatch: true},
		{name: "surrounding whitespace", body: "  /codey review\tclaude  ", wantAgent: "claude", wantMatch: true},
		{name: "trigger prefix only", body: "/codey reviewer", wantMatch: false},
		{name: "unrelated comment", body: "please /codey review", wantMatch: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotAgent, gotMatch := parseReviewTrigger(tt.body, trigger)
			if gotAgent != tt.wantAgent || gotMatch != tt.wantMatch {
				t.Fatalf("parseReviewTrigger(%q, %q) = (%q, %v), want (%q, %v)",
					tt.body, trigger, gotAgent, gotMatch, tt.wantAgent, tt.wantMatch)
			}
		})
	}
}

func TestParseReviewResultAlwaysComment(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{name: "no event field", raw: `{"summary":"Looks fine.","comments":[]}`},
		{name: "explicit comment", raw: `{"event":"COMMENT","summary":"Looks fine.","comments":[]}`},
		{name: "request changes ignored", raw: `{"event":"REQUEST_CHANGES","summary":"Please fix.","comments":[]}`},
		{name: "approve ignored", raw: `{"event":"APPROVE","summary":"LGTM","comments":[]}`},
		{name: "lowercase approve ignored", raw: `{"event":"approve","summary":"LGTM","comments":[]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseReviewResult(tt.raw)
			if err != nil {
				t.Fatalf("parseReviewResult: %v", err)
			}
			if got.Event != "COMMENT" {
				t.Fatalf("Event = %q, want COMMENT", got.Event)
			}
		})
	}
}

func TestValidateReviewAlwaysComment(t *testing.T) {
	diffLines := map[string]map[int]bool{
		"a.go": {10: true},
	}
	for _, event := range []string{"", "COMMENT", "REQUEST_CHANGES", "APPROVE", "approve", "bogus"} {
		t.Run(event, func(t *testing.T) {
			got := validateReview(session.Review{
				Event: event,
				Body:  "summary",
				Comments: []session.ReviewComment{
					{Path: "a.go", Line: 10, Body: "nits"},
				},
			}, diffLines)
			if got.Event != "COMMENT" {
				t.Fatalf("Event = %q, want COMMENT", got.Event)
			}
			if len(got.Comments) != 1 {
				t.Fatalf("valid comment dropped: %+v", got.Comments)
			}
		})
	}
}

func TestCreateReviewSessionAgentSelection(t *testing.T) {
	tests := []struct {
		name          string
		requested     string
		paused        string
		wantAgent     string
		wantAutomatic bool
	}{
		{
			name:          "bare trigger selects a non-throttled agent",
			paused:        "claude",
			wantAgent:     "codex",
			wantAutomatic: true,
		},
		{
			name:          "configured agent is pinned even when throttled",
			requested:     "codex",
			paused:        "codex",
			wantAgent:     "codex",
			wantAutomatic: false,
		},
		{
			name:          "unknown agent falls back to a non-throttled agent",
			requested:     "missing",
			paused:        "claude",
			wantAgent:     "codex",
			wantAutomatic: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeProvider{state: hosting.PROpen, headSHA: "head"}
			m, _ := newTestManager(t, fake)
			m.gateFor(tt.paused).pause(time.Now().Add(time.Minute))

			s, claimed, err := m.createReviewSession(context.Background(), fake, session.PullRequest{
				Owner: "owner", Repo: "repo", Number: 1, HTMLURL: "http://fake/pr/1",
			}, session.Comment{ID: 101, Author: "codey-bot"}, tt.requested)
			if err != nil {
				t.Fatal(err)
			}
			if !claimed {
				t.Fatal("review trigger was not claimed")
			}
			if s.Agent != tt.wantAgent || s.AgentAutoSelected != tt.wantAutomatic {
				t.Fatalf("agent selection = (%q, automatic=%v), want (%q, automatic=%v)",
					s.Agent, s.AgentAutoSelected, tt.wantAgent, tt.wantAutomatic)
			}
		})
	}
}

func TestPRReviewRecoveryUsesExistingMarker(t *testing.T) {
	dir := t.TempDir()
	bare := seedOrigin(t, dir)
	head := seedPullRef(t, bare, 1)
	fake := &fakeProvider{bare: bare, state: hosting.PROpen, headSHA: head}
	m, st := newTestManager(t, fake)
	now := time.Now().UTC()
	s := session.Session{
		ID:                     "review-recover",
		Mode:                   session.ModeReview,
		RepoURL:                "owner/repo",
		Provider:               fake.Name(),
		Agent:                  "claude",
		Owner:                  "owner",
		Repo:                   "repo",
		Workspace:              filepath.Join(m.cfg.DataDir, "workspaces", "review-recover"),
		PRNumber:               1,
		PRURL:                  "http://fake/pr/1",
		ReviewTriggerCommentID: 202,
		Status:                 session.StatusWorking,
		LastHeadSHA:            head,
		CreatedAt:              now,
		UpdatedAt:              now,
	}
	fake.existingReviewMarkers = []string{reviewMarker(s)}
	if err := st.Put(s); err != nil {
		t.Fatal(err)
	}

	if err := m.RecoverOnStartup(); err != nil {
		t.Fatal(err)
	}
	cur := waitStatus(t, st, s.ID, session.StatusReviewed)
	if cur.Status != session.StatusReviewed {
		t.Fatalf("not recovered: %+v", cur)
	}
	if len(fake.postedReviews) != 0 {
		t.Fatalf("existing marker should avoid duplicate post, got %d reviews", len(fake.postedReviews))
	}
}

func TestExternalCommitsReviewedNotModified(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)

	// Alice pushes a commit to the PR branch.
	other := filepath.Join(t.TempDir(), "alice")
	gitT(t, "", "clone", "--branch", s.Branch, fake.bare, other)
	if err := os.WriteFile(filepath.Join(other, "extra.txt"), []byte("alice was here\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, other, "add", "-A")
	gitT(t, other, "-c", "user.name=Alice", "-c", "user.email=alice@example.com", "commit", "-m", "Add extra file")
	gitT(t, other, "push", "origin", s.Branch)
	aliceSHA := gitOut(t, other, "rev-parse", "HEAD")

	fake.state = hosting.PROpen
	fake.headSHA = aliceSHA
	fake.commits = []session.Commit{
		{SHA: aliceSHA, Author: "Alice", Committer: "Alice", Subject: "Add extra file"},
	}
	var gotPrompt string
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		gotPrompt = prompt
		// Review only: no file modifications.
		return &agent.Result{SessionID: "cs-1", Result: "Looks fine; one suggestion about naming."}, nil
	}

	m.PollOnce()
	s2 := waitStatus(t, st, s.ID, session.StatusWatching)

	if !strings.Contains(gotPrompt, "Add extra file") || !strings.Contains(gotPrompt, "Review") {
		t.Fatalf("prompt should ask for a review of the new commits:\n%s", gotPrompt)
	}
	if len(fake.posted) != 1 || !strings.Contains(fake.posted[0], "one suggestion") {
		t.Fatalf("review not posted: %v", fake.posted)
	}
	if s2.LastHeadSHA != aliceSHA {
		t.Fatalf("head cursor should advance to the reviewed sha, got %s", s2.LastHeadSHA)
	}
	// Review must not push anything: origin head is still Alice's commit.
	if got := gitOut(t, fake.bare, "rev-parse", s.Branch); got != aliceSHA {
		t.Fatalf("review must not modify the branch: origin=%s", got)
	}
}

func TestOwnCommitsNotReviewed(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)

	// Simulate a crash that lost the cursor update after our own push: the
	// head moved, but every new commit is codey's.
	fake.state = hosting.PROpen
	fake.headSHA = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	fake.commits = []session.Commit{
		{SHA: fake.headSHA, Author: gitops.CommitterName, Committer: gitops.CommitterName, Subject: "Address PR feedback"},
	}
	called := false
	m.runAgentOverride = func(context.Context, string, string, string) (*agent.Result, error) {
		called = true
		return nil, nil
	}

	m.PollOnce()
	s2 := waitStatus(t, st, s.ID, session.StatusWatching)

	if called {
		t.Fatal("own commits must not trigger a review (self-trigger guard)")
	}
	if len(fake.posted) != 0 {
		t.Fatalf("nothing should be posted, got %v", fake.posted)
	}
	if s2.LastHeadSHA != fake.headSHA {
		t.Fatal("head cursor should silently advance past own commits")
	}
}

func TestMergeClosesSession(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)

	fake.state = hosting.PRMerged
	m.PollOnce()
	waitStatus(t, st, s.ID, session.StatusMerged)
}

// TestPollIgnoresTransientNetworkError verifies that connectivity failures
// while polling a watched PR (e.g. the machine is offline, or GitHub returns a
// transient 5xx) never flip the session into error: it stays watching, no
// matter how many times the poll fails, and recovers once the host is reachable.
func TestPollRetriesTransientError(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)

	// Mimic the "no such host" DNS failure from the issue, wrapped like PRInfo
	// wraps it. Poll repeatedly; the session must never error.
	fake.prInfoErr = fmt.Errorf("get PR #%d: %w", s.PRNumber,
		&net.DNSError{Err: "no such host", Name: "api.github.com", IsNotFound: true})
	for range 5 {
		m.PollOnce()
	}

	cur, _, _ := st.Get(s.ID)
	if cur.Status != session.StatusWatching {
		t.Fatalf("status = %q, want watching (transient poll error must not error the session)", cur.Status)
	}

	// Connectivity restored: the next poll proceeds normally.
	fake.prInfoErr = nil
	fake.state = hosting.PRMerged
	m.PollOnce()
	waitStatus(t, st, s.ID, session.StatusMerged)
}

// TestPollFailsWhenResourceGone verifies the one exception: when the PR (or
// issue/repo) no longer exists, watching it can never succeed, so the session
// is failed and an error event is emitted.
func TestPollFailsWhenResourceGone(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, rec := newTestManagerN(t, fake)
	m.runAgentOverride = agentStub("Implemented the feature.", map[string]string{"feature.txt": "v1\n"})
	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "add a feature"})
	if err != nil {
		t.Fatal(err)
	}
	s = waitStatus(t, st, s.ID, session.StatusWatching)

	// The PR was deleted: PRInfo wraps hosting.ErrNotFound.
	fake.prInfoErr = fmt.Errorf("get PR #%d: %w: 404 Not Found", s.PRNumber, hosting.ErrNotFound)
	m.PollOnce()

	cur := waitStatus(t, st, s.ID, session.StatusError)
	if cur.Error == "" {
		t.Fatal("expected an error message recorded on the session")
	}
	if !slices.Contains(rec.types(), session.EventError) {
		t.Fatalf("expected an error event, got %v", rec.types())
	}
}

func TestRerunRevivesErroredSession(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)

	now := time.Now().UTC()
	// A session that opened a PR then gave up: rerun should re-watch it (the
	// poller re-discovers the activity) and clear the error state.
	if err := st.Put(session.Session{
		ID: "err1", Owner: "owner", Repo: "repo", Provider: "github", Agent: "claude",
		PRNumber: 7, Status: session.StatusError, ConsecutiveErrors: 3,
		Error: "claude failed: exit status 1", CreatedAt: now, LastCheckedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	if err := m.Rerun("err1"); err != nil {
		t.Fatalf("Rerun: %v", err)
	}
	got, _, _ := st.Get("err1")
	if got.Status != session.StatusWatching {
		t.Fatalf("status = %q, want watching", got.Status)
	}
	if got.ConsecutiveErrors != 0 || got.Error != "" {
		t.Fatalf("error state not cleared: errors=%d err=%q", got.ConsecutiveErrors, got.Error)
	}

	// Only error sessions can be rerun; a watching/missing one is rejected.
	if err := m.Rerun("err1"); err == nil {
		t.Fatal("expected error rerunning a non-error session")
	}
	if err := m.Rerun("missing"); err == nil {
		t.Fatal("expected error rerunning a missing session")
	}
}

func TestEmitsLifecycleEvents(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, rec := newTestManagerN(t, fake)

	// Open PR.
	m.runAgentOverride = agentStub("Implemented.", map[string]string{"f.txt": "v1\n"})
	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "feature"})
	if err != nil {
		t.Fatal(err)
	}
	s = waitStatus(t, st, s.ID, session.StatusWatching)

	// A comment triggers a reply.
	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	fake.feedback = []session.Feedback{{Kind: "comment", Author: "alice", Body: "tweak", CreatedAt: time.Now().UTC().Add(time.Second)}}
	m.runAgentOverride = agentStub("Tweaked.", map[string]string{"f.txt": "v2\n"})
	m.PollOnce()
	s = waitStatus(t, st, s.ID, session.StatusWatching)

	// Merge.
	fake.feedback = nil
	fake.headSHA = s.LastHeadSHA
	fake.state = hosting.PRMerged
	m.PollOnce()
	waitStatus(t, st, s.ID, session.StatusMerged)

	got := rec.types()
	want := []session.EventType{session.EventPROpened, session.EventReplied, session.EventMerged}
	if len(got) != len(want) {
		t.Fatalf("emitted events = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event %d = %q, want %q (all: %v)", i, got[i], want[i], got)
		}
	}

	// Events were also persisted (the StoreNotifier path is exercised in main;
	// here we assert the events carry the PR URL for the UI to link).
	if rec.events[0].PRURL == "" {
		t.Fatal("pr_opened event should carry the PR URL")
	}
}

func TestPerSessionWebhookReceivesEvents(t *testing.T) {
	var mu sync.Mutex
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		mu.Lock()
		got = append(got, m)
		mu.Unlock()
		w.WriteHeader(200)
	}))
	defer srv.Close()

	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	m.runAgentOverride = agentStub("Implemented.", map[string]string{"f.txt": "v1\n"})

	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "feature", WebhookURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, st, s.ID, session.StatusWatching)

	// The webhook POST happens synchronously in emit, but after the status is
	// set to watching — poll for the delivery.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("per-session webhook received %d events, want 1", len(got))
	}
	if got[0]["type"] != "pr_opened" || got[0]["session_id"] != s.ID {
		t.Fatalf("webhook payload = %v", got[0])
	}
}

func TestRejectsInvalidWebhookURL(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, _ := newTestManager(t, fake)
	if _, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "x", WebhookURL: "not-a-url"}); err == nil {
		t.Fatal("expected an error for an invalid webhook_url")
	}
}

// TestPickAgent covers session agent selection: an explicit choice is honored,
// an unspecified one is chosen at random from the available (non-paused) agents,
// and when every agent is paused it falls back to the default.
func TestPickAgent(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, _ := newTestManager(t, fake) // agents: claude, codex (sorted); default claude

	// An explicit request is returned verbatim, no randomness consulted.
	m.randIntn = func(int) int { t.Fatal("randIntn must not be called for an explicit agent"); return 0 }
	if got := m.pickAgent("codex"); got != "codex" {
		t.Fatalf("explicit agent: got %q, want codex", got)
	}

	// No request, both available: pick by random index over the two agents.
	m.randIntn = func(n int) int {
		if n != 2 {
			t.Fatalf("expected 2 available agents, got %d", n)
		}
		return 1 // codex
	}
	if got := m.pickAgent(""); got != "codex" {
		t.Fatalf("random pick: got %q, want codex", got)
	}

	// One agent paused on a usage limit: only the other is available.
	m.gateFor("codex").pause(time.Now().Add(time.Minute))
	m.randIntn = func(n int) int {
		if n != 1 {
			t.Fatalf("expected 1 available agent, got %d", n)
		}
		return 0
	}
	if got := m.pickAgent(""); got != "claude" {
		t.Fatalf("with codex paused: got %q, want claude", got)
	}

	// All agents paused: fall back to the default without consulting randomness.
	m.gateFor("claude").pause(time.Now().Add(time.Minute))
	m.randIntn = func(int) int { t.Fatal("randIntn must not be called when no agent is available"); return 0 }
	if got := m.pickAgent(""); got != "claude" {
		t.Fatalf("all paused fallback: got %q, want claude (default)", got)
	}
}

func TestAgentReplyBodyNamesResolvedAgent(t *testing.T) {
	m, _ := newTestManager(t, &fakeProvider{})

	for _, tt := range []struct {
		name string
		s    session.Session
		want string
	}{
		{name: "selected agent", s: session.Session{Agent: "codex"}, want: "Reply by `codex`"},
		{name: "legacy session uses default", s: session.Session{}, want: "Reply by `claude`"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := m.agentReplyBody(tt.s, "Done.")
			if !strings.Contains(got, tt.want) {
				t.Fatalf("agent reply = %q, want it to contain %q", got, tt.want)
			}
			if !strings.Contains(got, commentMarker) {
				t.Fatalf("agent reply missing marker: %q", got)
			}
		})
	}
}

func TestAgentPRBodyNamesResolvedAgent(t *testing.T) {
	m, _ := newTestManager(t, &fakeProvider{})
	got := m.agentPRBody(session.Session{Agent: "codex", ID: "abc"}, "Implemented the feature.", "Opened by codey session `abc`")
	if !strings.Contains(got, "Implemented the feature.") {
		t.Fatalf("missing description: %q", got)
	}
	if !strings.Contains(got, commentMarker) {
		t.Fatalf("missing marker: %q", got)
	}
	if !strings.Contains(got, "Opened by codey session `abc` via `codex`") {
		t.Fatalf("PR body should name the agent: %q", got)
	}
}

func TestAgentReviewBodyNamesResolvedAgent(t *testing.T) {
	m, _ := newTestManager(t, &fakeProvider{})

	for _, tt := range []struct {
		name string
		s    session.Session
		want string
	}{
		{name: "selected agent", s: session.Session{ID: "review-1", Agent: "grok", ReviewTriggerCommentID: 123}, want: "Review by `grok`"},
		{name: "legacy session uses default", s: session.Session{ID: "review-2", ReviewTriggerCommentID: 456}, want: "Review by `claude`"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := m.agentReviewBody(tt.s, "Looks good. ")
			if !strings.Contains(got, "Looks good.") {
				t.Fatalf("missing review summary: %q", got)
			}
			if !strings.Contains(got, reviewMarker(tt.s)) {
				t.Fatalf("review missing marker: %q", got)
			}
			if !strings.Contains(got, tt.want) {
				t.Fatalf("review body = %q, want it to contain %q", got, tt.want)
			}
		})
	}
}

func TestInitialPRBodyNamesAgent(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)
	if len(fake.prBodies) != 1 {
		t.Fatalf("expected one PR body, got %d", len(fake.prBodies))
	}
	body := fake.prBodies[0]
	if !strings.Contains(body, "via `"+s.Agent+"`") {
		t.Fatalf("PR body should name agent %q: %q", s.Agent, body)
	}
	if !strings.Contains(body, "Opened by codey session `"+s.ID+"`") {
		t.Fatalf("PR body should name session: %q", body)
	}
}

func TestRejectsUnknownAgent(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, _ := newTestManager(t, fake)
	if _, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "x", Agent: "nope"}); err == nil {
		t.Fatal("expected an error for an unknown agent")
	}
}

// TestDispatchesToSelectedAgent exercises real per-session agent dispatch (no
// runAgentOverride): the session's chosen agent is the one that runs.
func TestDispatchesToSelectedAgent(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, _ := newTestManagerN(t, fake)

	var ran string
	impl := func(name string) func(context.Context, string, string, string) (*agent.Result, error) {
		return func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
			ran = name
			if err := os.WriteFile(filepath.Join(workdir, "f.txt"), []byte("x\n"), 0o644); err != nil {
				return nil, err
			}
			return &agent.Result{SessionID: name + "-1", Result: "done by " + name}, nil
		}
	}
	// Point the registered stubs at instrumented implementations.
	cl, _ := m.agents.Get("claude")
	cx, _ := m.agents.Get("codex")
	cl.(*stubAgent).fn = impl("claude")
	cx.(*stubAgent).fn = impl("codex")

	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "feature", Agent: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	s = waitStatus(t, st, s.ID, session.StatusWatching)

	if s.Agent != "codex" {
		t.Fatalf("session agent = %q, want codex", s.Agent)
	}
	if ran != "codex" {
		t.Fatalf("ran agent = %q, want codex", ran)
	}
	if s.AgentSessionID != "codex-1" {
		t.Fatalf("agent session id = %q, want codex-1", s.AgentSessionID)
	}
}

func TestEmitsErrorEvent(t *testing.T) {
	// No bare repo and EnsureRepo not applicable: clone of a nonexistent path
	// fails, driving the session into error.
	fake := &fakeProvider{bare: filepath.Join(t.TempDir(), "does-not-exist.git")}
	m, st, rec := newTestManagerEmitError(t, fake)
	_ = st

	// The clone fails every attempt, so the session retries (driven by the poll
	// loop) until MaxConsecutiveErrors, then emits the error event and gives up.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if slices.Contains(rec.types(), session.EventError) {
			return
		}
		m.PollOnce()
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("expected an error event")
}

// TestInitialTaskRetriesTransientFailure verifies that a one-off agent failure
// (e.g. claude exiting 1) doesn't kill the session: the poll loop relaunches the
// initial task and the retry succeeds.
func TestInitialTaskRetriesTransientFailure(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)

	var calls atomic.Int32
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		if calls.Add(1) == 1 {
			return nil, fmt.Errorf("claude failed: exit status 1")
		}
		if err := os.WriteFile(filepath.Join(wd, "feature.txt"), []byte("v1\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-1", Result: "done", CostUSD: 0.01}, nil
	}

	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "add a feature"})
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		cur, ok, _ := st.Get(s.ID)
		if ok && cur.Status == session.StatusWatching {
			if calls.Load() < 2 {
				t.Fatalf("expected a retry, agent ran %d time(s)", calls.Load())
			}
			if cur.ConsecutiveErrors != 0 {
				t.Fatalf("expected error counter reset after success, got %d", cur.ConsecutiveErrors)
			}
			return
		}
		if ok && cur.Status == session.StatusError {
			t.Fatalf("session errored instead of retrying: %s", cur.Error)
		}
		m.PollOnce()
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("timed out waiting for the retried initial task to succeed")
}

// newTestManagerEmitError starts a session whose initial clone fails.
func newTestManagerEmitError(t *testing.T, fake *fakeProvider) (*Manager, store.Store, *recordingNotifier) {
	m, st, rec := newTestManagerN(t, fake)
	m.runAgentOverride = agentStub("unused", nil)
	if _, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "x"}); err != nil {
		t.Fatal(err)
	}
	return m, st, rec
}

func TestNewRepoDesignFlow(t *testing.T) {
	// The bare repo does not exist yet; EnsureRepo creates it.
	fake := &fakeProvider{bare: filepath.Join(t.TempDir(), "new-origin.git")}
	m, st := newTestManager(t, fake)

	var gotPrompt string
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		gotPrompt = prompt
		if err := os.WriteFile(filepath.Join(workdir, "DESIGN.md"), []byte("# Design\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-1", Result: "Proposed design with 3 open questions."}, nil
	}
	s, err := m.CreateSession(CreateParams{
		RepoURL: "owner/newproj",
		Prompt:  "a tool that does a thing",
		NewRepo: true,
		Private: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	s = waitStatus(t, st, s.ID, session.StatusWatching)

	if !strings.Contains(gotPrompt, "DESIGN.md") || !strings.Contains(gotPrompt, "Clarifying questions") {
		t.Fatalf("design prompt missing key instructions:\n%s", gotPrompt)
	}
	if s.BaseBranch != "main" {
		t.Fatalf("new repo base branch = %q, want main", s.BaseBranch)
	}
	if s.PRNumber != 1 {
		t.Fatalf("PR not created: %+v", s)
	}
	// main exists with the init commit; the codey branch carries DESIGN.md.
	if gitOut(t, fake.bare, "rev-parse", "main") == "" {
		t.Fatal("main should exist in the new origin")
	}
	files := gitOut(t, fake.bare, "ls-tree", "--name-only", s.Branch)
	if !strings.Contains(files, "DESIGN.md") {
		t.Fatalf("branch should contain DESIGN.md, has: %s", files)
	}
}

func TestRecoverOnStartupRestartsImplementation(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)

	// A session that died mid-implementation (no PR yet).
	now := time.Now().UTC()
	dead := session.Session{
		ID: "dead01", RepoURL: "owner/repo", Provider: "fake",
		Owner: "owner", Repo: "repo", Prompt: "do it",
		Branch: "codey/dead01", Workspace: filepath.Join(m.cfg.DataDir, "workspaces", "dead01"),
		Status: session.StatusWorking, CreatedAt: now, LastCheckedAt: now,
	}
	if err := st.Put(dead); err != nil {
		t.Fatal(err)
	}
	m.runAgentOverride = agentStub("Done after restart.", map[string]string{"late.txt": "ok\n"})

	if err := m.RecoverOnStartup(); err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, st, "dead01", session.StatusWatching)
	if s.PRNumber == 0 {
		t.Fatal("recovered implementation should have opened a PR")
	}
}

func TestTitleFromPrompt(t *testing.T) {
	cases := []struct{ in, want string }{
		{"add a feature", "add a feature"},
		{"first line\nsecond line", "first line"},
		{"  padded  ", "padded"},
		{strings.Repeat("x", 80), strings.Repeat("x", 67) + "..."},
	}
	for _, c := range cases {
		if got := titleFromPrompt(c.in); got != c.want {
			t.Errorf("titleFromPrompt(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestWorkPromptSections(t *testing.T) {
	fb := []session.Feedback{{Kind: "comment", Author: "alice", Body: "fix the typo", CreatedAt: time.Now()}}
	commits := []session.Commit{{SHA: "abcdef1234567890", Author: "Bob", Subject: "tweak config"}}

	onlyComments := workPrompt(fb, nil, "old", "new")
	if !strings.Contains(onlyComments, "fix the typo") || strings.Contains(onlyComments, "New commits") {
		t.Fatalf("comments-only prompt wrong:\n%s", onlyComments)
	}

	onlyCommits := workPrompt(nil, commits, "oldsha1234", "newsha1234")
	if !strings.Contains(onlyCommits, "tweak config") || strings.Contains(onlyCommits, "New comments") {
		t.Fatalf("commits-only prompt wrong:\n%s", onlyCommits)
	}
	if !strings.Contains(onlyCommits, "Do NOT modify the new code") {
		t.Fatal("review prompt must forbid modifying external commits")
	}

	both := workPrompt(fb, commits, "old", "new")
	if !strings.Contains(both, "fix the typo") || !strings.Contains(both, "tweak config") {
		t.Fatalf("combined prompt missing a section:\n%s", both)
	}
}

// --- issue-driven sessions -------------------------------------------------

// waitForIssueSession returns the session created for the given issue number,
// polling until it appears.
func waitForIssueSession(t *testing.T, st store.Store, issueNum int) session.Session {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		list, err := st.List()
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range list {
			if s.IssueNumber == issueNum {
				return s
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("no session created for issue #%d", issueNum)
	return session.Session{}
}

func TestIssueClarifyThenImplement(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, _ := newTestManagerN(t, fake)
	m.cfg.IssueLabel = "codey"
	fake.searchIssues = []session.Issue{
		{Owner: "owner", Repo: "repo", Number: 7, Title: "Add a --verbose flag", Body: "please add it", HTMLURL: "http://issue/7"},
	}

	// First turn: agent asks a clarifying question (no code changes).
	var firstPrompt string
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		firstPrompt = prompt
		return &agent.Result{SessionID: "cs-1", Result: "What should --verbose default to?"}, nil
	}
	m.PollOnce()
	s := waitForIssueSession(t, st, 7)
	s = waitStatus(t, st, s.ID, session.StatusWatching)

	if s.PRNumber != 0 {
		t.Fatalf("should not have a PR while clarifying: %+v", s)
	}
	if !strings.Contains(firstPrompt, "Add a --verbose flag") || !strings.Contains(firstPrompt, "CLARIFICATION") {
		t.Fatalf("issue prompt wrong:\n%s", firstPrompt)
	}
	if len(fake.posted) != 1 || !strings.Contains(fake.posted[0], "What should --verbose default to?") {
		t.Fatalf("clarifying question not posted to issue: %v", fake.posted)
	}
	if !strings.Contains(fake.posted[0], commentMarker) {
		t.Fatal("issue comment should carry the codey marker")
	}
	if !strings.Contains(fake.posted[0], "Reply by `claude`") {
		t.Fatalf("issue comment should name the agent that made it: %q", fake.posted[0])
	}

	// Answer arrives; agent now implements.
	fake.issueComments = []session.Feedback{
		{Kind: "comment", Author: "alice", Body: "default to false", CreatedAt: time.Now().UTC().Add(time.Second)},
	}
	var resumeID, secondPrompt string
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		resumeID, secondPrompt = resume, prompt
		if err := os.WriteFile(filepath.Join(wd, "verbose.txt"), []byte("flag\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-1", Result: "Added the --verbose flag."}, nil
	}
	m.PollOnce()
	s = waitStatus(t, st, s.ID, session.StatusWatching)

	if resumeID != "cs-1" {
		t.Fatalf("implement turn should resume the agent session, got %q", resumeID)
	}
	if !strings.Contains(secondPrompt, "default to false") {
		t.Fatalf("feedback prompt missing the answer:\n%s", secondPrompt)
	}
	if s.PRNumber == 0 {
		t.Fatal("expected a PR after the issue was clarified")
	}
	if len(fake.prBodies) != 1 || !strings.Contains(fake.prBodies[0], "Closes #7") {
		t.Fatalf("PR body must auto-link the issue with Closes #7: %v", fake.prBodies)
	}
	if !strings.Contains(fake.prBodies[0], "via `"+s.Agent+"`") {
		t.Fatalf("issue PR body should name the agent: %q", fake.prBodies[0])
	}
}

func TestIssueImplementsDirectlyAndDedups(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, _ := newTestManagerN(t, fake)
	m.cfg.IssueLabel = "codey"
	fake.searchIssues = []session.Issue{
		{Owner: "owner", Repo: "repo", Number: 9, Title: "Fix the typo", HTMLURL: "http://issue/9"},
	}
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		if err := os.WriteFile(filepath.Join(wd, "fix.txt"), []byte("x\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-9", Result: "Fixed the typo."}, nil
	}

	m.PollOnce()
	s := waitForIssueSession(t, st, 9)
	s = waitStatus(t, st, s.ID, session.StatusWatching)

	if len(fake.posted) != 0 {
		t.Fatalf("no issue comment expected when implementing directly: %v", fake.posted)
	}
	if s.PRNumber == 0 || len(fake.prBodies) != 1 || !strings.Contains(fake.prBodies[0], "Closes #9") {
		t.Fatalf("expected a PR linking the issue: pr=%d bodies=%v", s.PRNumber, fake.prBodies)
	}

	// Dedup: another poll must not create a second session for the same issue.
	m.PollOnce()
	list, _ := st.List()
	n := 0
	for _, x := range list {
		if x.IssueNumber == 9 {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("expected exactly one session for issue #9, got %d", n)
	}
}

func TestIssuePRClosedReleasesIssue(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, _ := newTestManagerN(t, fake)
	m.cfg.IssueLabel = "codey"
	fake.searchIssues = []session.Issue{
		{Owner: "owner", Repo: "repo", Number: 5, Title: "Do a thing", HTMLURL: "http://issue/5"},
	}
	// Implement directly → PR opens.
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		_ = os.WriteFile(filepath.Join(wd, "f.txt"), []byte("x\n"), 0o644)
		return &agent.Result{SessionID: "cs-5", Result: "Done."}, nil
	}
	m.PollOnce()
	s := waitForIssueSession(t, st, 5)
	s = waitStatus(t, st, s.ID, session.StatusWatching)
	if s.PRNumber == 0 {
		t.Fatal("expected a PR")
	}
	postedBefore := len(fake.posted)

	// The PR is closed without merging.
	fake.state = hosting.PRClosed
	m.PollOnce()
	waitStatus(t, st, s.ID, session.StatusClosed)

	// codey posted a release comment on the issue and removed the label.
	if len(fake.posted) != postedBefore+1 || !strings.Contains(fake.posted[len(fake.posted)-1], "closed without merging") {
		t.Fatalf("expected a release comment on the issue, posted=%v", fake.posted)
	}
	if len(fake.removedLabels) != 1 || fake.removedLabels[0] != "codey" {
		t.Fatalf("expected the codey label to be removed, got %v", fake.removedLabels)
	}
}

func TestCloseSessionReleasesIssue(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, _ := newTestManagerN(t, fake)
	m.cfg.IssueLabel = "codey"
	fake.searchIssues = []session.Issue{
		{Owner: "owner", Repo: "repo", Number: 7, Title: "Do a thing", HTMLURL: "http://issue/7"},
	}
	// Implement directly → PR opens.
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		_ = os.WriteFile(filepath.Join(wd, "f.txt"), []byte("x\n"), 0o644)
		return &agent.Result{SessionID: "cs-7", Result: "Done."}, nil
	}
	m.PollOnce()
	s := waitForIssueSession(t, st, 7)
	s = waitStatus(t, st, s.ID, session.StatusWatching)
	if s.PRNumber == 0 {
		t.Fatal("expected a PR")
	}
	postedBefore := len(fake.posted)

	// Manually close the session via the UI's close button.
	if err := m.CloseSession(s.ID); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	waitStatus(t, st, s.ID, session.StatusClosed)

	// The issue is released: a note is posted and the label removed. The PR is
	// left untouched — we only stop watching it.
	if len(fake.posted) != postedBefore+1 || !strings.Contains(fake.posted[len(fake.posted)-1], "session for this issue was closed") {
		t.Fatalf("expected a release comment on the issue, posted=%v", fake.posted)
	}
	if len(fake.removedLabels) != 1 || fake.removedLabels[0] != "codey" {
		t.Fatalf("expected the codey label to be removed, got %v", fake.removedLabels)
	}
}

func TestPollIssuesStripsLabelFromFinishedIssue(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, _ := newTestManagerN(t, fake)
	m.cfg.IssueLabel = "codey"

	// A finished (closed) session already exists for issue #3, but the issue
	// is still labeled (an earlier label removal didn't take).
	if err := st.Put(session.Session{
		ID: "old", Provider: "fake", Owner: "owner", Repo: "repo",
		IssueNumber: 3, Status: session.StatusClosed, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	fake.searchIssues = []session.Issue{{Owner: "owner", Repo: "repo", Number: 3, Title: "x"}}

	m.PollOnce()

	if len(fake.removedLabels) != 1 || fake.removedLabels[0] != "codey" {
		t.Fatalf("expected the stale label to be removed, got %v", fake.removedLabels)
	}
	list, _ := st.List()
	n := 0
	for _, s := range list {
		if s.IssueNumber == 3 {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("must not create a new session for an issue that already has one; got %d", n)
	}
}

func TestIssueWatchingDisabledWhenNoLabel(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, _ := newTestManagerN(t, fake) // IssueLabel unset → disabled
	fake.searchIssues = []session.Issue{{Owner: "owner", Repo: "repo", Number: 1, Title: "x"}}
	m.PollOnce()
	if list, _ := st.List(); len(list) != 0 {
		t.Fatalf("issue watching should be off with no label; got %d sessions", len(list))
	}
}
