package manager

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
	"github.com/pliu/codey/internal/store"
)

func waitPendingAgentRun(t *testing.T, st store.Store, id string) session.Session {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		s, ok, err := st.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if ok && s.PendingAgentRun != nil {
			return s
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for pending agent continuation")
	return session.Session{}
}

func pollUntilStatus(t *testing.T, m *Manager, st store.Store, id string, want session.Status) session.Session {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		m.PollOnce()
		if s, ok, err := st.Get(id); err != nil {
			t.Fatal(err)
		} else if ok && s.Status == want {
			return s
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out polling for status %q", want)
	return session.Session{}
}

// TestInitialTaskRetriesAfterLimit: when the agent reports a usage limit on the
// initial run, the session is not failed — it stays pending, the agent is
// paused, and a later poll retries and opens the PR.
func TestInitialTaskRetriesAfterLimit(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	m.cfg.LimitCooldown = 50 * time.Millisecond

	var calls int32
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		if atomic.AddInt32(&calls, 1) == 1 {
			return nil, &agent.LimitError{Agent: "claude"}
		}
		if err := os.WriteFile(filepath.Join(workdir, "f.txt"), []byte("v1\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-1", Result: "done"}, nil
	}

	// Pin the agent so the first-run limit is waited out on claude (cooldown
	// retry) rather than reassigned to another available agent.
	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "add a feature", Agent: "claude"})
	if err != nil {
		t.Fatal(err)
	}

	// Wait for the limit to register as a pause on the claude agent.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, paused := m.gateFor("claude").paused(); paused {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, paused := m.gateFor("claude").paused(); !paused {
		t.Fatal("claude should be paused after the limit")
	}
	// The session must still be pending (not failed) and have no PR yet.
	cur, _, _ := st.Get(s.ID)
	if cur.Status != session.StatusWorking || cur.PRNumber != 0 {
		t.Fatalf("session should stay pending after a limit, got status=%s pr=%d", cur.Status, cur.PRNumber)
	}

	// Drive polls until the cooldown elapses and the retry opens the PR.
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		m.PollOnce()
		if cur, ok, _ := st.Get(s.ID); ok && cur.Status == session.StatusWatching {
			if cur.PRNumber == 0 {
				t.Fatal("retried session should have opened a PR")
			}
			if atomic.LoadInt32(&calls) < 2 {
				t.Fatalf("agent should have been retried, calls=%d", calls)
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("session never recovered after the usage limit lifted")
}

func TestInitialLimitResumesConversationAndWorkspace(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	m.cfg.LimitCooldown = 40 * time.Millisecond

	var calls atomic.Int32
	var resumed atomic.Value
	var preserved atomic.Bool
	resumed.Store("")
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		if calls.Add(1) == 1 {
			if err := os.WriteFile(filepath.Join(workdir, "partial.txt"), []byte("kept\n"), 0o644); err != nil {
				return nil, err
			}
			return &agent.Result{SessionID: "initial-resume", Result: "partially done"}, &agent.LimitError{Agent: "claude"}
		}
		resumed.Store(resume)
		if content, err := os.ReadFile(filepath.Join(workdir, "partial.txt")); err == nil && string(content) == "kept\n" {
			preserved.Store(true)
		}
		if err := os.WriteFile(filepath.Join(workdir, "done.txt"), []byte("done\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "initial-resume", Result: "completed"}, nil
	}

	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "add a feature", Agent: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := waitPendingAgentRun(t, st, s.ID)
	if checkpoint.PendingAgentRun.Kind != session.PendingAgentInitial || checkpoint.PendingAgentRun.AgentSessionID != "initial-resume" {
		t.Fatalf("initial checkpoint = %+v", checkpoint.PendingAgentRun)
	}
	cur := pollUntilStatus(t, m, st, s.ID, session.StatusWatching)
	if calls.Load() != 2 || resumed.Load() != "initial-resume" || !preserved.Load() {
		t.Fatalf("continuation calls=%d resume=%v workspace_preserved=%v", calls.Load(), resumed.Load(), preserved.Load())
	}
	if cur.AgentSessionID != "initial-resume" || cur.PendingAgentRun != nil || cur.PRNumber == 0 {
		t.Fatalf("completed initial continuation = %+v", cur)
	}
	runs, err := st.ListAgentRuns(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 || runs[1].ResumeAgentSessionID != "initial-resume" || runs[1].Prompt != continuationPrompt(*checkpoint.PendingAgentRun) {
		t.Fatalf("continuation agent runs = %+v", runs)
	}
}

// TestContinuationPromptRestatesRequestOnlyOnFallback: the resumed
// conversation usually already contains the interrupted turn's request, so the
// continuation prompt must not repeat it. It is repeated only when the
// checkpoint fell back to the conversation from before the turn, which never
// saw the request.
func TestContinuationPromptRestatesRequestOnlyOnFallback(t *testing.T) {
	turnConversation := continuationPrompt(session.PendingAgentRun{
		AgentSessionID:         "turn-session",
		PreviousAgentSessionID: "earlier-session",
		OriginalPrompt:         "implement the feature",
	})
	if turnConversation != continuationInstructions {
		t.Fatalf("resuming the turn's own conversation should not restate the request: %q", turnConversation)
	}

	fresh := continuationPrompt(session.PendingAgentRun{
		AgentSessionID: "turn-session",
		OriginalPrompt: "implement the feature",
	})
	if fresh != continuationInstructions {
		t.Fatalf("a turn that started a new conversation should not restate the request: %q", fresh)
	}

	fallback := continuationPrompt(session.PendingAgentRun{
		AgentSessionID:         "earlier-session",
		PreviousAgentSessionID: "earlier-session",
		OriginalPrompt:         "implement the feature",
	})
	if !strings.Contains(fallback, "implement the feature") {
		t.Fatalf("falling back to the pre-turn conversation should restate the request: %q", fallback)
	}
}

func TestInterruptedAgentRunRecoversAfterManagerRestart(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	m.cfg.LimitCooldown = time.Hour
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		if err := os.WriteFile(filepath.Join(workdir, "partial.txt"), []byte("restart-safe\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "restart-resume", Result: "partial"}, &agent.LimitError{Agent: "claude"}
	}

	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "add a feature", Agent: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	waitPendingAgentRun(t, st, s.ID)
	waitInitialIdle(t, m, s.ID)

	// A new manager has no in-memory inflight or pause state, just the durable
	// session and workspace left by the interrupted process.
	m2 := New(st, m.registry, m.agents, m.notifier, m.cfg)
	m2.randIntn = func(int) int { return 0 }
	var calls atomic.Int32
	var preserved atomic.Bool
	var resumed atomic.Value
	resumed.Store("")
	m2.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		calls.Add(1)
		resumed.Store(resume)
		if content, err := os.ReadFile(filepath.Join(workdir, "partial.txt")); err == nil && string(content) == "restart-safe\n" {
			preserved.Store(true)
		}
		if err := os.WriteFile(filepath.Join(workdir, "done.txt"), []byte("done\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "restart-resume", Result: "completed"}, nil
	}
	if err := m2.RecoverOnStartup(); err != nil {
		t.Fatal(err)
	}
	cur := waitStatus(t, st, s.ID, session.StatusWatching)
	if calls.Load() != 1 || resumed.Load() != "restart-resume" || !preserved.Load() {
		t.Fatalf("restart continuation calls=%d resume=%v workspace_preserved=%v", calls.Load(), resumed.Load(), preserved.Load())
	}
	if cur.PendingAgentRun != nil || cur.PRNumber == 0 {
		t.Fatalf("recovered continuation = %+v", cur)
	}
}

func TestCompletedContinuationRecoverySkipsAgent(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	m.cfg.LimitCooldown = time.Hour
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		if err := os.WriteFile(filepath.Join(workdir, "completed.txt"), []byte("done\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "completed-resume", Result: "partial"}, &agent.LimitError{Agent: "claude"}
	}

	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "add a feature", Agent: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	waitPendingAgentRun(t, st, s.ID)
	waitInitialIdle(t, m, s.ID)
	if err := st.Update(s.ID, func(x *session.Session) {
		x.PendingAgentRun.Completed = true
		x.PendingAgentRun.CompletedOutput = "completed before restart"
	}); err != nil {
		t.Fatal(err)
	}

	m2 := New(st, m.registry, m.agents, m.notifier, m.cfg)
	var called atomic.Bool
	m2.runAgentOverride = func(context.Context, string, string, string) (*agent.Result, error) {
		called.Store(true)
		return nil, nil
	}
	if err := m2.RecoverOnStartup(); err != nil {
		t.Fatal(err)
	}
	cur := waitStatus(t, st, s.ID, session.StatusWatching)
	if called.Load() {
		t.Fatal("completed continuation recovery must not invoke the agent")
	}
	if cur.PRNumber == 0 || cur.PendingAgentRun != nil {
		t.Fatalf("completed continuation recovery = %+v", cur)
	}
}

// TestPausedAgentSkipsPolling: a watched session whose agent is paused is not
// polled at all (no host calls), and resumes once the pause lifts.
func TestPausedAgentSkipsPolling(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	fake.feedback = []session.Feedback{
		{Kind: "comment", Author: "alice", Body: "please tweak", CreatedAt: time.Now().UTC().Add(time.Second)},
	}

	// Pause the agent; the comment must be ignored while paused.
	m.gateFor("claude").pause(time.Now().Add(80 * time.Millisecond))
	var called atomic.Bool
	m.runAgentOverride = func(context.Context, string, string, string) (*agent.Result, error) {
		called.Store(true)
		return &agent.Result{SessionID: "cs-1", Result: "tweaked"}, nil
	}
	pollAndWait(t, m)
	if called.Load() {
		t.Fatal("work unit must not run while the agent is paused")
	}

	// Once the pause elapses, the same comment is picked up.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		m.PollOnce()
		if called.Load() {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !called.Load() {
		t.Fatal("work unit should run after the pause lifts")
	}
	waitStatus(t, st, s.ID, session.StatusWatching)
}

// TestIssueSessionRetriesAfterLimit: an issue-driven session that hits a usage
// limit on its initial turn is not failed — it stays pending, the agent is
// paused, and a later poll retries and opens the PR (the issue's analog of
// TestInitialTaskRetriesAfterLimit, guarding the issue-launch path).
func TestIssueSessionRetriesAfterLimit(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, _ := newTestManagerN(t, fake)
	m.cfg.IssueLabel = "codey"
	m.cfg.LimitCooldown = 50 * time.Millisecond
	fake.searchIssues = []session.Issue{
		{Owner: "owner", Repo: "repo", Number: 11, Title: "Fix the bug", Body: "Fix the reported bug.", HTMLURL: "http://issue/11"},
	}
	// Issue sessions are auto-selected; pause the alternative agent so the
	// first-run limit has nowhere to reassign and is waited out on claude.
	m.gateFor("codex").pause(time.Now().Add(time.Hour))

	var calls int32
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		if atomic.AddInt32(&calls, 1) == 1 {
			return nil, &agent.LimitError{Agent: "claude"}
		}
		if err := os.WriteFile(filepath.Join(wd, "fix.txt"), []byte("fixed\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-1", Result: "Fixed it."}, nil
	}

	m.PollOnce()
	s := waitForIssueSession(t, st, 11)

	// The limit must register as a pause, not a failure.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, paused := m.gateFor("claude").paused(); paused {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, paused := m.gateFor("claude").paused(); !paused {
		t.Fatal("claude should be paused after the issue turn hit a limit")
	}
	cur, _, _ := st.Get(s.ID)
	if cur.Status != session.StatusWorking || cur.PRNumber != 0 {
		t.Fatalf("issue session should stay pending after a limit, got status=%s pr=%d", cur.Status, cur.PRNumber)
	}

	// Drive polls until the cooldown elapses and the retry opens the PR.
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		m.PollOnce()
		if cur, ok, _ := st.Get(s.ID); ok && cur.Status == session.StatusWatching {
			if cur.PRNumber == 0 {
				t.Fatal("retried issue session should have opened a PR")
			}
			if atomic.LoadInt32(&calls) < 2 {
				t.Fatalf("agent should have been retried, calls=%d", calls)
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("issue session never recovered after the usage limit lifted")
}

func TestIssueLimitResumesConversationAndWorkspace(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, _ := newTestManagerN(t, fake)
	m.cfg.IssueLabel = "codey"
	m.cfg.LimitCooldown = 40 * time.Millisecond
	fake.searchIssues = []session.Issue{{
		Owner: "owner", Repo: "repo", Number: 12, Title: "Fix it", Body: "claude Fix the reported problem.", HTMLURL: "http://issue/12",
	}}

	var calls atomic.Int32
	var resumed atomic.Value
	var preserved atomic.Bool
	resumed.Store("")
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		if calls.Add(1) == 1 {
			if err := os.WriteFile(filepath.Join(workdir, "partial.txt"), []byte("issue\n"), 0o644); err != nil {
				return nil, err
			}
			return &agent.Result{SessionID: "issue-resume", Result: "partial"}, &agent.LimitError{Agent: "claude"}
		}
		resumed.Store(resume)
		if content, err := os.ReadFile(filepath.Join(workdir, "partial.txt")); err == nil && string(content) == "issue\n" {
			preserved.Store(true)
		}
		if err := os.WriteFile(filepath.Join(workdir, "fix.txt"), []byte("fixed\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "issue-resume", Result: "Fixed."}, nil
	}

	m.PollOnce()
	s := waitForIssueSession(t, st, 12)
	checkpoint := waitPendingAgentRun(t, st, s.ID)
	if checkpoint.PendingAgentRun.Kind != session.PendingAgentIssue || checkpoint.PendingAgentRun.AgentSessionID != "issue-resume" {
		t.Fatalf("issue checkpoint = %+v", checkpoint.PendingAgentRun)
	}
	cur := pollUntilStatus(t, m, st, s.ID, session.StatusWatching)
	if calls.Load() != 2 || resumed.Load() != "issue-resume" || !preserved.Load() {
		t.Fatalf("continuation calls=%d resume=%v workspace_preserved=%v", calls.Load(), resumed.Load(), preserved.Load())
	}
	if cur.Agent != "claude" || cur.PRNumber == 0 || cur.PendingAgentRun != nil {
		t.Fatalf("completed issue continuation = %+v", cur)
	}
}

func TestFeedbackLimitResumesConversationAndWorkspace(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)
	m.cfg.LimitCooldown = 40 * time.Millisecond
	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	fake.feedback = []session.Feedback{{
		Kind: session.KindComment, Author: "alice", Body: "please update", CreatedAt: time.Now().UTC().Add(time.Second),
	}}

	var calls atomic.Int32
	var resumed atomic.Value
	var preserved atomic.Bool
	resumed.Store("")
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		if calls.Add(1) == 1 {
			if err := os.WriteFile(filepath.Join(workdir, "partial.txt"), []byte("feedback\n"), 0o644); err != nil {
				return nil, err
			}
			return &agent.Result{SessionID: s.AgentSessionID, Result: "partial"}, &agent.LimitError{Agent: "claude"}
		}
		resumed.Store(resume)
		if content, err := os.ReadFile(filepath.Join(workdir, "partial.txt")); err == nil && string(content) == "feedback\n" {
			preserved.Store(true)
		}
		if err := os.WriteFile(filepath.Join(workdir, "feature.txt"), []byte("v2\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: s.AgentSessionID, Result: "Updated."}, nil
	}

	pollAndWait(t, m)
	checkpoint := waitPendingAgentRun(t, st, s.ID)
	if checkpoint.PendingAgentRun.Kind != session.PendingAgentFeedback || !checkpoint.PendingAgentRun.WatchDriven {
		t.Fatalf("feedback checkpoint = %+v", checkpoint.PendingAgentRun)
	}
	cur := pollUntilStatus(t, m, st, s.ID, session.StatusWatching)
	if calls.Load() != 2 || resumed.Load() != s.AgentSessionID || !preserved.Load() {
		t.Fatalf("continuation calls=%d resume=%v workspace_preserved=%v", calls.Load(), resumed.Load(), preserved.Load())
	}
	if cur.PendingAgentRun != nil || len(fake.posted) != 1 {
		t.Fatalf("completed feedback continuation = %+v posted=%v", cur, fake.posted)
	}
}

func TestReviewLimitResumesConversationAndWorkspace(t *testing.T) {
	dir := t.TempDir()
	bare := seedOrigin(t, dir)
	head := seedPullRef(t, bare, 1)
	fake := &fakeProvider{
		bare: bare, state: hosting.PROpen, headSHA: head,
		prCommentEvents: []session.PRComment{{
			PR:      session.PullRequest{Owner: "owner", Repo: "repo", Number: 1, HTMLURL: "http://fake/pr/1"},
			Comment: session.Comment{ID: 404, Author: "codey-bot", Body: "/codey review claude", CreatedAt: time.Now().UTC()},
		}},
		diffLines: map[string]map[int]bool{"README.md": {1: true}},
	}
	m, st := newTestManager(t, fake)
	m.cfg.PRReviewTrigger = "/codey review"
	m.cfg.LimitCooldown = 40 * time.Millisecond

	var calls atomic.Int32
	var resumed atomic.Value
	var preserved atomic.Bool
	resumed.Store("")
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		if calls.Add(1) == 1 {
			if err := os.WriteFile(filepath.Join(workdir, "partial.txt"), []byte("review\n"), 0o644); err != nil {
				return nil, err
			}
			return &agent.Result{SessionID: "review-resume", Result: "partial"}, &agent.LimitError{Agent: "claude"}
		}
		resumed.Store(resume)
		if content, err := os.ReadFile(filepath.Join(workdir, "partial.txt")); err == nil && string(content) == "review\n" {
			preserved.Store(true)
		}
		return &agent.Result{SessionID: "review-resume", Result: `{"event":"COMMENT","summary":"Looks good.","comments":[]}`}, nil
	}

	m.PollOnce()
	reviewSession := waitForReviewTriggerPendingAgent(t, st, 404)
	if reviewSession.PendingAgentRun.Kind != session.PendingAgentReview || reviewSession.PendingAgentRun.AgentSessionID != "review-resume" {
		t.Fatalf("review checkpoint = %+v", reviewSession.PendingAgentRun)
	}
	cur := pollUntilStatus(t, m, st, reviewSession.ID, session.StatusReviewed)
	if calls.Load() != 2 || resumed.Load() != "review-resume" || !preserved.Load() {
		t.Fatalf("continuation calls=%d resume=%v workspace_preserved=%v", calls.Load(), resumed.Load(), preserved.Load())
	}
	if cur.PendingAgentRun != nil || len(fake.postedReviews) != 1 {
		t.Fatalf("completed review continuation = %+v reviews=%v", cur, fake.postedReviews)
	}
}

func waitForReviewTriggerPendingAgent(t *testing.T, st store.Store, triggerID int64) session.Session {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		list, err := st.List()
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range list {
			if s.ReviewTriggerCommentID == triggerID && s.PendingAgentRun != nil {
				return s
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for review trigger %d continuation", triggerID)
	return session.Session{}
}

// TestStartupLimitRestartsFreshOnAnotherAgent: an auto-selected session whose
// chosen agent is immediately unavailable is restarted from scratch on another
// agent, even if the rejected startup returned provider conversation state.
func TestStartupLimitRestartsFreshOnAnotherAgent(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	// A long cooldown means the only way to make progress is to switch agents:
	// if the session waited on claude, it could not open a PR within the test.
	m.cfg.LimitCooldown = time.Hour

	var calls int32
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		if atomic.AddInt32(&calls, 1) == 1 {
			if err := os.WriteFile(filepath.Join(wd, "partial.txt"), []byte("discard me\n"), 0o644); err != nil {
				return nil, err
			}
			return &agent.Result{
				SessionID:   "rejected-conversation",
				Result:      "partial",
				ResumeState: `{"thread_id":"rejected-conversation"}`,
			}, &agent.LimitError{Agent: "claude"}
		}
		if resume != "" {
			t.Fatalf("replacement agent resumed rejected conversation %q", resume)
		}
		if _, err := os.Stat(filepath.Join(wd, "partial.txt")); !os.IsNotExist(err) {
			t.Fatalf("replacement workspace retained partial file; stat error = %v", err)
		}
		if err := os.WriteFile(filepath.Join(wd, "f.txt"), []byte("v1\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-1", Result: "done"}, nil
	}

	// No agent specified → auto-selected. newTestManager pins randIntn to 0, so
	// claude (first sorted) is chosen, then reassigned to codex on the limit.
	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "add a feature"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Agent != "claude" || !s.AgentAutoSelected {
		t.Fatalf("expected an auto-selected claude session, got agent=%q auto=%v", s.Agent, s.AgentAutoSelected)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cur, ok, _ := st.Get(s.ID); ok && cur.Status == session.StatusWatching {
			if cur.Agent != "codex" {
				t.Fatalf("session should have switched to codex, got agent=%q", cur.Agent)
			}
			if cur.PRNumber == 0 {
				t.Fatal("reassigned session should have opened a PR")
			}
			if _, paused := m.gateFor("claude").paused(); !paused {
				t.Fatal("the throttled claude agent should still be paused")
			}
			if cur.AgentSessionID != "cs-1" || cur.AgentResumeState != "" || cur.PendingAgentRun != nil {
				t.Fatalf("replacement session retained rejected provider state: %+v", cur)
			}
			runs, err := st.ListAgentRuns(s.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(runs) != 2 || runs[0].Agent != "claude" || runs[1].Agent != "codex" {
				t.Fatalf("agent runs = %+v, want claude then codex", runs)
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("session never opened a PR after first-run reassignment")
}

func TestLimitAfterStartupWindowStaysWithOriginalAgent(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	m.cfg.LimitCooldown = time.Hour
	m.startupLimitWindow = 20 * time.Millisecond

	var calls atomic.Int32
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		calls.Add(1)
		time.Sleep(40 * time.Millisecond)
		return &agent.Result{SessionID: "partial-conversation", Result: "partial"}, &agent.LimitError{Agent: "claude"}
	}

	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "add a feature"})
	if err != nil {
		t.Fatal(err)
	}
	cur := waitPendingAgentRun(t, st, s.ID)
	waitInitialIdle(t, m, s.ID)
	if cur.Agent != "claude" || cur.PendingAgentRun.AgentSessionID != "partial-conversation" {
		t.Fatalf("slower interrupted session should remain checkpointed on claude: %+v", cur)
	}
	if calls.Load() != 1 {
		t.Fatalf("agent calls = %d, want 1 while claude is paused", calls.Load())
	}
	if _, paused := m.gateFor("claude").paused(); !paused {
		t.Fatal("claude should be paused after the limit")
	}
}
