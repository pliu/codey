package manager

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
	"github.com/pliu/codey/internal/store"
	"github.com/pliu/go-utils/set"
)

// --- fakes & helpers -------------------------------------------------------

// fakeProvider implements hosting.Provider backed by a local bare git repo,
// so clone/push in the manager hit a real git remote while the PR surface is
// scripted by the test.
type fakeProvider struct {
	bare                  string // clone URL: path of the local bare repo
	plain                 string // PlainCloneURL override ("" = same as bare)
	state                 string // PRInfo state
	headSHA               string // PRInfo head
	prInfoErr             error  // when set, PRInfo returns this error
	feedback              []session.Feedback
	commits               []session.Commit // CompareCommits result
	posted                []string
	prCount               int
	prTitles              []string // captured PR titles
	prBodies              []string // captured PR bodies
	createPRStarted       chan struct{}
	continueCreatePR      chan struct{}
	searchIssues          []session.Issue
	issueState            string // IssueState ("" = open)
	issueComments         []session.Feedback
	removedLabels         []string
	deletedBranches       []string
	deleteBranchErrs      []error
	deleteBranchAttempts  int
	postCommentStarted    chan struct{}
	continuePostComment   chan struct{}
	prCommentEvents       []session.PRComment
	diffLines             map[string]map[int]bool
	prConversation        session.PRConversation
	prConversationErr     error
	issueConversations    map[int]session.IssueConversation // keyed by issue number
	issueConversationRefs []string                          // resolved references, in order
	postedReviews         []session.Review
	existingReviewMarkers []string
	createPRErrs          []error
	postCommentErrs       []error
	postReviewErrs        []error
	createPRAttempts      int
	postCommentAttempts   int
	postReviewAttempts    int
}

func (f *fakeProvider) Name() string { return "fake" }
func (f *fakeProvider) Match(u string) (string, string, bool) {
	return "owner", "repo", true
}
func (f *fakeProvider) CloneURL(owner, repo string) string { return f.bare }
func (f *fakeProvider) PlainCloneURL(owner, repo string) string {
	if f.plain != "" {
		return f.plain
	}
	return f.bare
}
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
	f.createPRAttempts++
	if f.createPRStarted != nil {
		select {
		case f.createPRStarted <- struct{}{}:
		default:
		}
	}
	if f.continueCreatePR != nil {
		<-f.continueCreatePR
	}
	if len(f.createPRErrs) > 0 {
		err := f.createPRErrs[0]
		f.createPRErrs = f.createPRErrs[1:]
		return 0, "", err
	}
	f.prCount++
	f.prTitles = append(f.prTitles, title)
	f.prBodies = append(f.prBodies, body)
	return f.prCount, "http://fake/pr/1", nil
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
func (f *fakeProvider) DeleteBranch(ctx context.Context, owner, repo, branch string) error {
	f.deleteBranchAttempts++
	if len(f.deleteBranchErrs) > 0 {
		err := f.deleteBranchErrs[0]
		f.deleteBranchErrs = f.deleteBranchErrs[1:]
		return err
	}
	f.deletedBranches = append(f.deletedBranches, branch)
	return nil
}
func (f *fakeProvider) ListRecentSelfPRComments(ctx context.Context) ([]session.PRComment, error) {
	return f.prCommentEvents, nil
}
func (f *fakeProvider) PRDiffLines(ctx context.Context, owner, repo string, number int) (map[string]map[int]bool, error) {
	return f.diffLines, nil
}
func (f *fakeProvider) PRConversation(ctx context.Context, owner, repo string, number int) (session.PRConversation, error) {
	if f.prConversationErr != nil {
		return session.PRConversation{}, f.prConversationErr
	}
	conv := f.prConversation
	conv.Feedback = append(conv.Feedback, f.feedback...)
	return conv, nil
}
func (f *fakeProvider) IssueConversation(ctx context.Context, owner, repo string, number int) (session.IssueConversation, bool, error) {
	f.issueConversationRefs = append(f.issueConversationRefs,
		fmt.Sprintf("%s/%s#%d", owner, repo, number))
	conv, ok := f.issueConversations[number]
	return conv, ok, nil
}
func (f *fakeProvider) PostReview(ctx context.Context, owner, repo string, number int, headSHA string, review session.Review) error {
	f.postReviewAttempts++
	if len(f.postReviewErrs) > 0 {
		err := f.postReviewErrs[0]
		f.postReviewErrs = f.postReviewErrs[1:]
		return err
	}
	f.postedReviews = append(f.postedReviews, review)
	return nil
}
func (f *fakeProvider) ReviewWithMarkerExists(ctx context.Context, owner, repo string, number int, marker string) (bool, error) {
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
	f.postCommentAttempts++
	if f.postCommentStarted != nil {
		select {
		case f.postCommentStarted <- struct{}{}:
		default:
		}
	}
	if f.continuePostComment != nil {
		<-f.continuePostComment
	}
	if len(f.postCommentErrs) > 0 {
		err := f.postCommentErrs[0]
		f.postCommentErrs = f.postCommentErrs[1:]
		return err
	}
	f.posted = append(f.posted, body)
	return nil
}
func (f *fakeProvider) RemoveLabel(ctx context.Context, owner, repo string, number int, label string) error {
	f.removedLabels = append(f.removedLabels, label)
	return nil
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
		WorkspaceDir:         filepath.Join(t.TempDir(), "workspaces"),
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
	// unavailable simulates the agent's CLI missing from the host; the registry
	// picks the change up on its next Refresh.
	unavailable bool
	fn          func(ctx context.Context, workdir, prompt, resume, resumeState string) (*agent.Result, error)
}

func (s *stubAgent) Name() string    { return s.name }
func (s *stubAgent) Available() bool { return !s.unavailable }
func (s *stubAgent) Run(ctx context.Context, wd, p, r, state string) (*agent.Result, error) {
	if s.fn == nil {
		return nil, fmt.Errorf("stubAgent %q has no behavior set", s.name)
	}
	return s.fn(ctx, wd, p, r, state)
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

// pollAndWait runs one poll tick and waits for every task it launched to
// finish, restoring the synchronous semantics most assertions rely on now
// that work units and issue turns run in goroutines. It also drains tasks
// from a previous phase first: a finished task's inflight slot is released
// slightly after its final store update, and a stale slot would silently
// suppress this tick's launch (harmless in production — the next tick
// rediscovers the work — but a race in tests that poll exactly once).
func pollAndWait(t *testing.T, m *Manager) {
	t.Helper()
	waitIdle(t, m)
	m.PollOnce()
	waitIdle(t, m)
}

// waitIdle waits until no launched task is in flight.
func waitIdle(t *testing.T, m *Manager) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		m.inflightMu.Lock()
		n := len(m.inflight)
		m.inflightMu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for launched tasks to finish")
}

func waitInitialIdle(t *testing.T, m *Manager, id string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		m.inflightMu.Lock()
		inflight := m.inflight[id]
		m.inflightMu.Unlock()
		if !inflight {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for initial task %s to finish", id)
}

// startSession runs the initial implement-and-open-PR flow to completion and
// returns the watching session — shared setup for the work-unit tests. It
// waits for the initial task to fully release its inflight slot, so a poll
// that immediately follows can launch a work unit for this session.
func startSession(t *testing.T, m *Manager, st store.Store) session.Session {
	t.Helper()
	m.runAgentOverride = agentStub("Implemented the feature.", map[string]string{"feature.txt": "v1\n"})
	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "add a feature"})
	if err != nil {
		t.Fatal(err)
	}
	cur := waitStatus(t, st, s.ID, session.StatusWatching)
	waitIdle(t, m)
	return cur
}

// --- tests ------------------------------------------------------------------

func TestInitialTaskOpensPR(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)

	s := startSession(t, m, st)

	if s.Mode != session.ModeImplement {
		t.Fatalf("mode = %q, want %q", s.Mode, session.ModeImplement)
	}
	if s.PRNumber != 1 || s.PRURL != "http://fake/pr/1" {
		t.Fatalf("PR not recorded: %+v", s)
	}
	if s.AgentSessionID != "cs-1" {
		t.Fatalf("agent session id = %q", s.AgentSessionID)
	}
	runs, err := st.ListAgentRuns(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].Kind != "initial" || runs[0].CostUSD != 0.01 {
		t.Fatalf("initial agent runs = %+v", runs)
	}
	if runs[0].StartedAt.IsZero() || runs[0].CompletedAt.Before(runs[0].StartedAt) || runs[0].DurationSeconds < 0 {
		t.Fatalf("initial agent run timestamps = %+v", runs[0])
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

func TestInitialPushRetriesWithoutRerunningAgent(t *testing.T) {
	oldInitial, oldMax := retryablePushInitialBackoff, retryablePushMaxBackoff
	retryablePushInitialBackoff = time.Millisecond
	retryablePushMaxBackoff = time.Millisecond
	t.Cleanup(func() {
		retryablePushInitialBackoff = oldInitial
		retryablePushMaxBackoff = oldMax
	})

	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	rejectPushesWithMessageForAttempts(t, fake.bare, "fatal: unable to access remote: connection reset", 1)
	m, st := newTestManager(t, fake)
	var calls atomic.Int32
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		calls.Add(1)
		if err := os.WriteFile(filepath.Join(workdir, "feature.txt"), []byte("v1\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-1", Result: "Implemented."}, nil
	}

	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "add a feature"})
	if err != nil {
		t.Fatal(err)
	}
	cur := waitStatus(t, st, s.ID, session.StatusWatching)
	if calls.Load() != 1 {
		t.Fatalf("agent ran %d times, want 1", calls.Load())
	}
	if countRaw, err := os.ReadFile(filepath.Join(fake.bare, "hooks", "pre-receive.count")); err != nil {
		t.Fatal(err)
	} else if strings.TrimSpace(string(countRaw)) != "2" {
		t.Fatalf("push attempts = %q, want 2", strings.TrimSpace(string(countRaw)))
	}
	if fake.createPRAttempts != 1 || cur.PendingDelivery != nil {
		t.Fatalf("delivery state after retry: attempts=%d pending=%+v", fake.createPRAttempts, cur.PendingDelivery)
	}
}

func TestInitialPRCreationRetryDoesNotRerunAgent(t *testing.T) {
	fake := &fakeProvider{
		bare:         seedOrigin(t, t.TempDir()),
		createPRErrs: []error{fmt.Errorf("temporary GitHub failure")},
	}
	m, st := newTestManager(t, fake)
	m.cfg.MaxConsecutiveErrors = 1
	var calls atomic.Int32
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		calls.Add(1)
		if err := os.WriteFile(filepath.Join(workdir, "feature.txt"), []byte("v1\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-1", Result: "Implemented."}, nil
	}

	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "add a feature"})
	if err != nil {
		t.Fatal(err)
	}
	failed := waitStatus(t, st, s.ID, session.StatusError)
	if failed.PendingDelivery == nil || failed.PendingDelivery.Kind != session.PendingOpenPR || failed.PendingDelivery.Push {
		t.Fatalf("pending PR delivery not preserved after push: %+v", failed.PendingDelivery)
	}
	if err := m.Rerun(s.ID); err != nil {
		t.Fatal(err)
	}
	cur := waitStatus(t, st, s.ID, session.StatusWatching)
	if calls.Load() != 1 {
		t.Fatalf("agent ran %d times, want 1", calls.Load())
	}
	if fake.createPRAttempts != 2 || fake.prCount != 1 {
		t.Fatalf("PR attempts=%d successful PRs=%d, want 2 and 1", fake.createPRAttempts, fake.prCount)
	}
	if cur.PendingDelivery != nil {
		t.Fatalf("pending delivery not cleared: %+v", cur.PendingDelivery)
	}
	runs, err := st.ListAgentRuns(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 {
		t.Fatalf("agent runs=%d, want 1", len(runs))
	}
}

func TestPendingPRDeliveryRecoversWithoutRerunningAgent(t *testing.T) {
	fake := &fakeProvider{
		bare:         seedOrigin(t, t.TempDir()),
		createPRErrs: []error{fmt.Errorf("temporary GitHub failure")},
	}
	m, st := newTestManager(t, fake)
	var calls atomic.Int32
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		calls.Add(1)
		if err := os.WriteFile(filepath.Join(workdir, "feature.txt"), []byte("v1\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-1", Result: "Implemented."}, nil
	}

	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "add a feature"})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	persisted := false
	for time.Now().Before(deadline) {
		cur, ok, getErr := st.Get(s.ID)
		if getErr != nil {
			t.Fatal(getErr)
		}
		if ok && cur.Status == session.StatusWorking && cur.PendingDelivery != nil && cur.ConsecutiveErrors == 1 {
			persisted = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !persisted {
		t.Fatal("timed out waiting for persisted pending PR delivery")
	}
	waitInitialIdle(t, m, s.ID)
	cur, _, err := st.Get(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cur.PendingDelivery == nil {
		t.Fatal("initial delivery was not persisted before recovery")
	}

	if err := m.RecoverOnStartup(); err != nil {
		t.Fatal(err)
	}
	cur = waitStatus(t, st, s.ID, session.StatusWatching)
	if calls.Load() != 1 {
		t.Fatalf("agent ran %d times, want 1", calls.Load())
	}
	if fake.createPRAttempts != 2 || cur.PendingDelivery != nil {
		t.Fatalf("recovered delivery: attempts=%d pending=%+v", fake.createPRAttempts, cur.PendingDelivery)
	}
}

func TestInitialTaskFailsWhenAgentProducesNoChanges(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	m.cfg.MaxConsecutiveErrors = 1
	m.runAgentOverride = agentStub("I thought about it but made no edits.", nil)

	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "add a feature"})
	if err != nil {
		t.Fatal(err)
	}
	// Poll relaunches until MaxConsecutiveErrors flips the session to error.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		cur, ok, _ := st.Get(s.ID)
		if ok && cur.Status == session.StatusError {
			if !strings.Contains(cur.Error, "agent produced no changes") {
				t.Fatalf("error = %q, want agent-agnostic no-changes message", cur.Error)
			}
			return
		}
		m.PollOnce()
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("timed out waiting for no-changes failure")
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

func TestAgentTurnsSeeTokenFreeRemote(t *testing.T) {
	fake := &fakeProvider{
		bare:  seedOrigin(t, t.TempDir()),
		plain: "https://example.invalid/owner/repo.git",
	}
	m, st := newTestManager(t, fake)

	// Record the origin URL as each agent turn would see it.
	var mu sync.Mutex
	var seen []string
	observeRemote := func(result string, files map[string]string) func(context.Context, string, string, string) (*agent.Result, error) {
		stub := agentStub(result, files)
		return func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
			url := gitOut(t, workdir, "remote", "get-url", "origin")
			mu.Lock()
			seen = append(seen, url)
			mu.Unlock()
			return stub(ctx, workdir, prompt, resume)
		}
	}

	// Initial task.
	m.runAgentOverride = observeRemote("Implemented the feature.", map[string]string{"feature.txt": "v1\n"})
	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "add a feature"})
	if err != nil {
		t.Fatal(err)
	}
	s = waitStatus(t, st, s.ID, session.StatusWatching)

	// Feedback work unit (the turn that runs on untrusted comment input).
	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	fake.feedback = []session.Feedback{
		{Kind: "comment", Author: "alice", Body: "please tweak it", CreatedAt: time.Now().UTC().Add(time.Second)},
	}
	m.runAgentOverride = observeRemote("Tweaked.", map[string]string{"feature.txt": "v2\n"})
	pollAndWait(t, m)
	s2 := waitStatus(t, st, s.ID, session.StatusWatching)

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 {
		t.Fatalf("agent turns = %d, want 2 (initial + feedback)", len(seen))
	}
	for i, url := range seen {
		if url != fake.plain {
			t.Fatalf("agent turn %d saw remote %q, want credential-free %q", i, url, fake.plain)
		}
	}
	// Pushes must still land: push() restores the credentialed URL.
	if got := gitOut(t, fake.bare, "rev-parse", s.Branch); got != s2.LastHeadSHA {
		t.Fatalf("pushed sha mismatch: origin=%s cursor=%s", got, s2.LastHeadSHA)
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
		Mode: session.ModeImplement, PRNumber: 7, Status: session.StatusError, ConsecutiveErrors: 3,
		Error: "agent failed: exit status 1", CreatedAt: now, LastCheckedAt: now,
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

func TestRerunRevivesErroredReviewSession(t *testing.T) {
	// Rerun shares resume(): a failed one-shot review goes back to working and
	// relaunches startReview rather than watching.
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir()), state: hosting.PROpen}
	m, st := newTestManager(t, fake)
	now := time.Now().UTC()
	if err := st.Put(session.Session{
		ID: "rev-err", Mode: session.ModeReview, Owner: "owner", Repo: "repo", Provider: "fake",
		Agent: "claude", PRNumber: 3, ReviewTriggerCommentID: 99,
		Status: session.StatusError, ConsecutiveErrors: 3, Error: "boom",
		CreatedAt: now, LastCheckedAt: now, Workspace: filepath.Join(m.cfg.WorkspaceDir, "rev-err"),
	}); err != nil {
		t.Fatal(err)
	}
	// Marker already present: recovery path completes without re-running the agent.
	fake.existingReviewMarkers = []string{reviewMarker(session.Session{ID: "rev-err", ReviewTriggerCommentID: 99})}

	if err := m.Rerun("rev-err"); err != nil {
		t.Fatalf("Rerun: %v", err)
	}
	got := waitStatus(t, st, "rev-err", session.StatusReviewed)
	if got.Error != "" || got.ConsecutiveErrors != 0 {
		t.Fatalf("error state not cleared: %+v", got)
	}
}

// failingUpdateStore proxies a Store but makes Update return a fixed error.
// Used to prove Rerun surfaces persistence failures instead of reporting success.
type failingUpdateStore struct {
	store.Store
	err error
}

func (f *failingUpdateStore) Update(id string, fn func(*session.Session)) error {
	return f.err
}

func TestRerunPropagatesResumeUpdateError(t *testing.T) {
	st, err := store.NewSQLite(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	now := time.Now().UTC()
	orig := session.Session{
		ID: "err-db", Owner: "owner", Repo: "repo", Provider: "fake", Agent: "claude",
		Mode: session.ModeImplement, PRNumber: 7, Status: session.StatusError,
		ConsecutiveErrors: 3, Error: "agent failed: exit status 1",
		CreatedAt: now, LastCheckedAt: now,
	}
	if err := st.Put(orig); err != nil {
		t.Fatal(err)
	}

	failing := &failingUpdateStore{Store: st, err: fmt.Errorf("db down")}
	agents := agent.NewRegistry("claude", &stubAgent{name: "claude"})
	m := New(failing, hosting.NewRegistry(&fakeProvider{}), agents, nil, Config{
		WorkspaceDir: filepath.Join(t.TempDir(), "workspaces"), AgentTimeout: time.Minute, MaxConsecutiveErrors: 3,
	})

	if err := m.Rerun("err-db"); err == nil || !strings.Contains(err.Error(), "db down") {
		t.Fatalf("Rerun error = %v, want db down", err)
	}
	// Atomic clear+transition: a failed Update leaves diagnostics intact.
	got, ok, err := st.Get("err-db")
	if err != nil || !ok {
		t.Fatalf("Get: ok=%v err=%v", ok, err)
	}
	if got.Status != session.StatusError || got.ConsecutiveErrors != 3 || got.Error != orig.Error {
		t.Fatalf("session changed despite failed Update: %+v", got)
	}
}

func TestWithoutCodeyComments(t *testing.T) {
	in := []session.Feedback{
		{Author: "alice", Body: "please fix"},
		{Author: "codey", Body: "done\n\n" + commentMarker},
		{Author: "bob", Body: "also this"},
	}
	got := withoutCodeyComments(in)
	if len(got) != 2 || got[0].Author != "alice" || got[1].Author != "bob" {
		t.Fatalf("withoutCodeyComments = %+v", got)
	}
}

func stringSet(items ...string) *set.Set[string] {
	out := set.NewSet[string]()
	for _, item := range items {
		out.Add(item)
	}
	return out
}

func TestFeedbackFromAllowedUsers(t *testing.T) {
	in := []session.Feedback{
		{Kind: session.KindComment, Author: "alice", Body: "conversation"},
		{Kind: session.KindReviewComment, Author: "Bob", Body: "inline"},
		{Kind: session.KindReview, Author: "carol", Body: "review summary"},
	}

	t.Run("nil allows all", func(t *testing.T) {
		allowed, ignored := feedbackFromAllowedUsers(in, nil)
		if len(allowed) != 3 || len(ignored) != 0 {
			t.Fatalf("allowed=%+v ignored=%+v", allowed, ignored)
		}
	})

	t.Run("configured list filters every feedback kind case-insensitively", func(t *testing.T) {
		allowed, ignored := feedbackFromAllowedUsers(in, stringSet("alice", "bob"))
		if len(allowed) != 2 || allowed[0].Author != "alice" || allowed[1].Author != "Bob" {
			t.Fatalf("allowed = %+v", allowed)
		}
		if len(ignored) != 1 || ignored[0].Author != "carol" {
			t.Fatalf("ignored = %+v", ignored)
		}
	})

	t.Run("empty allows none", func(t *testing.T) {
		allowed, ignored := feedbackFromAllowedUsers(in, stringSet())
		if len(allowed) != 0 || len(ignored) != 3 {
			t.Fatalf("allowed=%+v ignored=%+v", allowed, ignored)
		}
	})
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
	pollAndWait(t, m)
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

func TestPerSessionWebhookReceivesAllEvents(t *testing.T) {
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
	s = waitStatus(t, st, s.ID, session.StatusWatching)
	waitForEvents := func(want int) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			n := len(got)
			mu.Unlock()
			if n >= want {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	// Status changes immediately before emit, so wait for the opened delivery
	// before advancing the fake PR to its terminal state.
	waitForEvents(1)

	// Terminal events are delivered too; there is no attention-only filter.
	fake.state = hosting.PRMerged
	fake.headSHA = s.LastHeadSHA
	m.PollOnce()
	waitStatus(t, st, s.ID, session.StatusMerged)
	waitForEvents(2)
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("per-session webhook received %d events, want 2", len(got))
	}
	if got[0]["type"] != "pr_opened" || got[0]["session_id"] != s.ID {
		t.Fatalf("webhook payload = %v", got[0])
	}
	if got[1]["type"] != "merged" || got[1]["session_id"] != s.ID {
		t.Fatalf("terminal webhook payload = %v", got[1])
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

// TestPickAgentHonorsDiscovery covers autodiscovery-driven selection: agents
// whose CLI isn't discovered on the host are never chosen, and when the
// default is needed but not discovered another discovered agent is picked at
// random instead.
func TestPickAgentHonorsDiscovery(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, _ := newTestManager(t, fake) // agents: claude, codex; default claude

	// Simulate the claude CLI disappearing from the host; the registry sees it
	// on the next refresh (in the server this runs once a minute).
	cl, err := m.agents.Get("claude")
	if err != nil {
		t.Fatal(err)
	}
	cl.(*stubAgent).unavailable = true
	m.agents.Refresh()

	// Auto-selection only considers discovered agents.
	m.randIntn = func(n int) int {
		if n != 1 {
			t.Fatalf("expected 1 available agent, got %d", n)
		}
		return 0
	}
	if got := m.pickAgent(""); got != "codex" {
		t.Fatalf("with claude undiscovered: got %q, want codex", got)
	}

	// Every discovered agent paused and the default undiscovered: pick a
	// discovered agent at random rather than the missing default.
	m.gateFor("codex").pause(time.Now().Add(time.Minute))
	if got := m.pickAgent(""); got != "codex" {
		t.Fatalf("default undiscovered fallback: got %q, want codex", got)
	}

	// Explicitly requesting an undiscovered agent is rejected at creation.
	if _, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "x", Agent: "claude"}); err == nil {
		t.Fatal("expected an error for an explicitly requested undiscovered agent")
	}

	// Nothing discovered at all: fall back to the default as a last resort.
	cx, err := m.agents.Get("codex")
	if err != nil {
		t.Fatal(err)
	}
	cx.(*stubAgent).unavailable = true
	m.agents.Refresh()
	m.randIntn = func(int) int { t.Fatal("randIntn must not be called when nothing is discovered"); return 0 }
	if got := m.pickAgent(""); got != "claude" {
		t.Fatalf("nothing discovered fallback: got %q, want claude (default)", got)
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
	// A prompt-driven session titles its PR from the request it was given.
	if len(fake.prTitles) != 1 || fake.prTitles[0] != "add a feature" {
		t.Fatalf("PR title = %v, want the first line of the prompt", fake.prTitles)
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
	impl := func(name string) func(context.Context, string, string, string, string) (*agent.Result, error) {
		return func(ctx context.Context, workdir, prompt, resume, _ string) (*agent.Result, error) {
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

// TestRunAgentRoundTripsResumeState verifies that agent-reported resume state
// (codex's cumulative usage baseline) is persisted on the session and handed
// back to the agent on the next turn — the piece that keeps a resumed codex
// thread priced on its increment instead of re-billing its whole history.
func TestRunAgentRoundTripsResumeState(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, _ := newTestManagerN(t, fake)

	const state = `{"thread_id":"th-1","usage":{"input_tokens":10}}`
	var gotState string
	cx, _ := m.agents.Get("codex")
	cx.(*stubAgent).fn = func(ctx context.Context, wd, p, r, resumeState string) (*agent.Result, error) {
		gotState = resumeState
		return &agent.Result{SessionID: "th-1", Result: "ok", ResumeState: state}, nil
	}

	s := session.Session{
		ID: "state-rt", Agent: "codex", Status: session.StatusWorking,
		CreatedAt: time.Now().UTC(),
	}
	if err := st.Put(s); err != nil {
		t.Fatal(err)
	}

	if _, err := m.runAgent(context.Background(), s, "initial", t.TempDir(), "p", ""); err != nil {
		t.Fatal(err)
	}
	if gotState != "" {
		t.Fatalf("first run got resume state %q, want empty", gotState)
	}
	cur, _, err := st.Get(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cur.AgentResumeState != state {
		t.Fatalf("stored resume state = %q, want %q", cur.AgentResumeState, state)
	}

	if _, err := m.runAgent(context.Background(), cur, "feedback", t.TempDir(), "p2", "th-1"); err != nil {
		t.Fatal(err)
	}
	if gotState != state {
		t.Fatalf("second run got resume state %q, want %q", gotState, state)
	}
}

func TestRunAgentRecordsInputsAndOutcomes(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := session.Session{
		ID: "run-log", Agent: "codex", Status: session.StatusWorking,
		CreatedAt: time.Now().UTC(),
	}
	if err := st.Put(s); err != nil {
		t.Fatal(err)
	}

	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		if prompt == "successful prompt" {
			return &agent.Result{SessionID: "agent-2", Result: "successful output", CostUSD: 0.25}, nil
		}
		return &agent.Result{SessionID: "agent-2", Result: "partial failed output", CostUSD: 0.5}, fmt.Errorf("agent failed: exit status 1")
	}
	if _, err := m.runAgent(context.Background(), s, "review", t.TempDir(), "successful prompt", "agent-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.runAgent(context.Background(), s, "review", t.TempDir(), "failed prompt", "agent-2"); err == nil {
		t.Fatal("failed run unexpectedly succeeded")
	}

	runs, err := st.ListAgentRuns(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("agent runs = %+v, want success and failure", runs)
	}
	if runs[0].Kind != "review" || runs[0].Agent != "codex" ||
		runs[0].Prompt != "successful prompt" || runs[0].Output != "successful output" ||
		runs[0].AgentSessionID != "agent-2" || runs[0].ResumeAgentSessionID != "agent-1" ||
		runs[0].CostUSD != 0.25 || runs[0].Error != "" {
		t.Fatalf("successful run log = %+v", runs[0])
	}
	if runs[1].Prompt != "failed prompt" || runs[1].Output != "partial failed output" || runs[1].CostUSD != 0.5 ||
		runs[1].Error != "agent failed: exit status 1" || runs[1].ResumeAgentSessionID != "agent-2" {
		t.Fatalf("failed run log = %+v", runs[1])
	}
	for _, run := range runs {
		if run.StartedAt.IsZero() || run.CompletedAt.Before(run.StartedAt) {
			t.Fatalf("invalid run timestamps: %+v", run)
		}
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
// (e.g. the CLI exiting 1) doesn't kill the session: the poll loop relaunches
// the initial task and the retry succeeds.
func TestInitialTaskRetriesTransientFailure(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)

	var calls atomic.Int32
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		if calls.Add(1) == 1 {
			return nil, fmt.Errorf("agent failed: exit status 1")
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
	// A design PR is marked as one in its title, ahead of the derived title.
	if len(fake.prTitles) != 1 || fake.prTitles[0] != "Design: a tool that does a thing" {
		t.Fatalf("PR title = %v, want the design-prefixed prompt title", fake.prTitles)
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
		Branch: "codey/dead01", Workspace: filepath.Join(m.cfg.WorkspaceDir, "dead01"),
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
		// 2-byte runes: the 67-byte cut lands mid-rune and must back up to a
		// rune boundary instead of emitting invalid UTF-8.
		{strings.Repeat("é", 40), strings.Repeat("é", 33) + "..."},
	}
	for _, c := range cases {
		if got := titleFromPrompt(c.in); got != c.want {
			t.Errorf("titleFromPrompt(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestCloseSessionLeavesReviewedSessionTerminal(t *testing.T) {
	m, st := newTestManager(t, &fakeProvider{})
	now := time.Now().UTC()
	if err := st.Put(session.Session{
		ID: "rev-done", Mode: session.ModeReview, Provider: "fake",
		Owner: "owner", Repo: "repo", PRNumber: 4,
		Status: session.StatusReviewed, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.CloseSession("rev-done"); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	s, _, err := st.Get("rev-done")
	if err != nil {
		t.Fatal(err)
	}
	if s.Status != session.StatusReviewed {
		t.Fatalf("closing a reviewed session changed status to %q; terminal states must be preserved", s.Status)
	}
}
