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
	"testing"
	"time"

	"codey.pliu.github.com/internal/agent"
	"codey.pliu.github.com/internal/gitops"
	"codey.pliu.github.com/internal/hosting"
	"codey.pliu.github.com/internal/session"
	"codey.pliu.github.com/internal/store"
)

// --- fakes & helpers -------------------------------------------------------

// fakeProvider implements hosting.Provider backed by a local bare git repo,
// so clone/push in the manager hit a real git remote while the PR surface is
// scripted by the test.
type fakeProvider struct {
	bare     string // clone URL: path of the local bare repo
	state    string // PRInfo state
	headSHA  string // PRInfo head
	feedback []session.Feedback
	commits  []session.Commit // CompareCommits result
	posted   []string
	prCount  int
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
	f.prCount++
	return f.prCount, "http://fake/pr/1", nil
}
func (f *fakeProvider) PRInfo(ctx context.Context, owner, repo string, number int) (string, string, error) {
	return f.state, f.headSHA, nil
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
	f.posted = append(f.posted, body)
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
	return New(st, hosting.NewRegistry(fake), agents, rec, cfg), st, rec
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
		return &agent.Result{SessionID: "cs-1", Result: "Renamed as requested."}, nil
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
	if s2.LastHeadSHA == s.LastHeadSHA {
		t.Fatal("head cursor should advance after pushing changes")
	}
	if got := gitOut(t, fake.bare, "rev-parse", s.Branch); got != s2.LastHeadSHA {
		t.Fatalf("pushed sha mismatch: origin=%s cursor=%s", got, s2.LastHeadSHA)
	}
	if !s2.LastCheckedAt.After(commentAt) {
		t.Fatal("comment cursor should advance past the handled comment")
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
	_, st, rec := newTestManagerEmitError(t, fake)
	_ = st

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if slices.Contains(rec.types(), session.EventError) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("expected an error event")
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
