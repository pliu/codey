package manager

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
)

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

	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "add a feature"})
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
	called := false
	m.runAgentOverride = func(context.Context, string, string, string) (*agent.Result, error) {
		called = true
		return &agent.Result{SessionID: "cs-1", Result: "tweaked"}, nil
	}
	m.PollOnce()
	if called {
		t.Fatal("work unit must not run while the agent is paused")
	}

	// Once the pause elapses, the same comment is picked up.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		m.PollOnce()
		if called {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !called {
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
		{Owner: "owner", Repo: "repo", Number: 11, Title: "Fix the bug", HTMLURL: "http://issue/11"},
	}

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
