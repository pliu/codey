package manager

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/session"
)

// TestInitialTimeoutResumesConversation: a turn killed by AgentTimeout is
// checkpointed like a usage-limited one, so the retry continues the agent's own
// conversation in the workspace it was working in — the alternative being to
// throw away everything the run did before the deadline.
func TestInitialTimeoutResumesConversation(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	m.cfg.AgentTimeout = 100 * time.Millisecond

	var calls atomic.Int32
	var resumed atomic.Value
	var preserved atomic.Bool
	resumed.Store("")
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		if calls.Add(1) == 1 {
			if err := os.WriteFile(filepath.Join(workdir, "partial.txt"), []byte("kept\n"), 0o644); err != nil {
				return nil, err
			}
			// What a killed CLI leaves behind: an error, and the conversation
			// id codey chose before starting it.
			<-ctx.Done()
			return &agent.Result{SessionID: "timed-out-session"}, fmt.Errorf("claude failed: signal: killed")
		}
		resumed.Store(resume)
		if content, err := os.ReadFile(filepath.Join(workdir, "partial.txt")); err == nil && string(content) == "kept\n" {
			preserved.Store(true)
		}
		if err := os.WriteFile(filepath.Join(workdir, "done.txt"), []byte("done\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "timed-out-session", Result: "completed"}, nil
	}

	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "add a feature", Agent: "claude"})
	if err != nil {
		t.Fatal(err)
	}

	checkpoint := waitPendingAgentRun(t, st, s.ID)
	if checkpoint.PendingAgentRun.Kind != session.PendingAgentInitial || checkpoint.PendingAgentRun.AgentSessionID != "timed-out-session" {
		t.Fatalf("timeout checkpoint = %+v", checkpoint.PendingAgentRun)
	}

	cur := pollUntilStatus(t, m, st, s.ID, session.StatusWatching)
	if calls.Load() != 2 || resumed.Load() != "timed-out-session" || !preserved.Load() {
		t.Fatalf("continuation calls=%d resume=%v workspace_preserved=%v", calls.Load(), resumed.Load(), preserved.Load())
	}
	if cur.PendingAgentRun != nil || cur.PRNumber == 0 {
		t.Fatalf("completed timeout continuation = %+v", cur)
	}
}

// TestAgentTimeoutIsDistinguishedFromOtherFailures: only the run codey's own
// deadline cut short is resumable. An agent that fails on its own — however
// long it took — has nothing half-done to continue, and replaying it fresh is
// the right response.
func TestAgentTimeoutIsDistinguishedFromOtherFailures(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	m.cfg.MaxConsecutiveErrors = 1

	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		return &agent.Result{SessionID: "failed-session"}, fmt.Errorf("claude failed: exit status 1")
	}

	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "add a feature", Agent: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	cur := waitStatus(t, st, s.ID, session.StatusError)
	if cur.PendingAgentRun != nil {
		t.Fatalf("an ordinary agent failure must not be checkpointed: %+v", cur.PendingAgentRun)
	}
}
