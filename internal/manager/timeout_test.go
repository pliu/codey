package manager

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/hosting"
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

// feedbackTurnTimesOutOnce returns a runAgentOverride whose first call is cut
// short by the context deadline (as a CLI killed at AgentTimeout would be,
// still naming the conversation it was resuming) and whose later calls finish
// the turn. resumed records the conversation the second call was asked to
// resume.
func feedbackTurnTimesOutOnce(calls *atomic.Int32, resumed *atomic.Value) func(context.Context, string, string, string) (*agent.Result, error) {
	return func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		if calls.Add(1) == 1 {
			<-ctx.Done()
			return &agent.Result{SessionID: resume}, fmt.Errorf("claude failed: signal: killed")
		}
		resumed.Store(resume)
		if err := os.WriteFile(filepath.Join(workdir, "ci.txt"), []byte("v1\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: resume, Result: "Added CI."}, nil
	}
}

// TestFeedbackTimeoutCountsAsErrorAndResumes: a PR work unit cut short by
// AgentTimeout counts one consecutive error, exactly as the first turn of a
// one-shot task and every continuation do, and below the threshold the poll
// loop resumes the checkpointed conversation rather than replaying the
// feedback.
func TestFeedbackTimeoutCountsAsErrorAndResumes(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	m.cfg.MaxConsecutiveErrors = 2
	s := startSession(t, m, st)
	m.cfg.AgentTimeout = 100 * time.Millisecond

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	fake.feedback = []session.Feedback{
		{Kind: session.KindComment, Author: "alice", Body: "please add CI", CreatedAt: time.Now().UTC().Add(time.Second)},
	}
	var calls atomic.Int32
	var resumed atomic.Value
	resumed.Store("")
	m.runAgentOverride = feedbackTurnTimesOutOnce(&calls, &resumed)

	pollAndWait(t, m)
	cur, ok, err := st.Get(s.ID)
	if err != nil || !ok {
		t.Fatalf("get session: ok=%v err=%v", ok, err)
	}
	if cur.ConsecutiveErrors != 1 {
		t.Fatalf("a timed-out work unit should count one error, got %d", cur.ConsecutiveErrors)
	}
	if cur.Status != session.StatusWorking || cur.PendingAgentRun == nil || cur.PendingAgentRun.Kind != session.PendingAgentFeedback {
		t.Fatalf("timed-out work unit should stay checkpointed: status %q pending %+v", cur.Status, cur.PendingAgentRun)
	}

	cur = pollUntilStatus(t, m, st, s.ID, session.StatusWatching)
	if calls.Load() != 2 || resumed.Load() != s.AgentSessionID {
		t.Fatalf("continuation calls=%d resume=%v, want 2 resuming %q", calls.Load(), resumed.Load(), s.AgentSessionID)
	}
	if cur.ConsecutiveErrors != 0 || cur.PendingAgentRun != nil {
		t.Fatalf("completed continuation should clear the error count and checkpoint: %+v", cur)
	}
	if len(fake.posted) != 1 || !strings.Contains(fake.posted[0], "Added CI.") {
		t.Fatalf("reply not posted after continuation: %v", fake.posted)
	}
}

// TestFeedbackTimeoutAtThresholdKeepsCheckpointForRerun: at the error
// threshold a timed-out work unit lands the session in error like any other
// exhausted task, but the checkpoint is kept, so a manual rerun continues the
// conversation instead of replaying the feedback from the top.
func TestFeedbackTimeoutAtThresholdKeepsCheckpointForRerun(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, rec := newTestManagerN(t, fake)
	m.cfg.MaxConsecutiveErrors = 1
	s := startSession(t, m, st)
	m.cfg.AgentTimeout = 100 * time.Millisecond

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	fake.feedback = []session.Feedback{
		{Kind: session.KindComment, Author: "alice", Body: "please add CI", CreatedAt: time.Now().UTC().Add(time.Second)},
	}
	var calls atomic.Int32
	var resumed atomic.Value
	resumed.Store("")
	m.runAgentOverride = feedbackTurnTimesOutOnce(&calls, &resumed)

	pollAndWait(t, m)
	failed := waitStatus(t, st, s.ID, session.StatusError)
	if failed.PendingAgentRun == nil || failed.PendingAgentRun.Kind != session.PendingAgentFeedback {
		t.Fatalf("checkpoint should survive the error state: %+v", failed.PendingAgentRun)
	}
	if !strings.Contains(failed.Error, "AgentTimeout") {
		t.Fatalf("session error should name the timeout, got %q", failed.Error)
	}
	if !slices.Contains(rec.types(), session.EventError) {
		t.Fatalf("expected an error notification, got %v", rec.types())
	}

	// A further poll must not touch an errored session.
	pollAndWait(t, m)
	if calls.Load() != 1 {
		t.Fatalf("errored session should wait for a rerun, agent ran %d times", calls.Load())
	}

	if err := m.Rerun(s.ID); err != nil {
		t.Fatal(err)
	}
	cur := pollUntilStatus(t, m, st, s.ID, session.StatusWatching)
	if calls.Load() != 2 || resumed.Load() != s.AgentSessionID {
		t.Fatalf("rerun calls=%d resume=%v, want 2 resuming %q", calls.Load(), resumed.Load(), s.AgentSessionID)
	}
	if cur.PendingAgentRun != nil || cur.Error != "" || cur.ConsecutiveErrors != 0 {
		t.Fatalf("completed rerun should clear error state: %+v", cur)
	}
	if len(fake.posted) != 1 || !strings.Contains(fake.posted[0], "Added CI.") {
		t.Fatalf("reply not posted after rerun: %v", fake.posted)
	}
}
