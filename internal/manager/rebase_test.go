package manager

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/gitops"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
	"github.com/pliu/codey/internal/store"
)

// pushAsBob pushes a commit by someone else to branch on the bare origin, from
// a clone in dir. It is called from inside an agent stub — i.e. while codey's
// workspace is already cloned and its agent is working — which is what makes
// codey's own push a non-fast-forward. It returns errors rather than failing
// the test because the stub runs off the test goroutine.
func pushAsBob(bare, dir, branch, file, content string) error {
	if err := gitT(nil, "", "clone", "--branch", branch, bare, dir); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"add", "-A"},
		{"-c", "user.name=Bob", "-c", "user.email=bob@example.com", "commit", "-m", "Bob's change"},
		{"push", "origin", branch},
	} {
		if err := gitT(nil, dir, args...); err != nil {
			return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
		}
	}
	return nil
}

// movedBranchSession is a watched session with one pending comment. It returns
// the session and the clone dir for pushAsBob.
func movedBranchSession(t *testing.T, fake *fakeProvider, m *Manager, st store.Store) (session.Session, string) {
	t.Helper()
	s := startSession(t, m, st)
	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	fake.feedback = []session.Feedback{
		{Kind: session.KindComment, Author: "alice", Body: "please update the feature", CreatedAt: time.Now().UTC().Add(time.Second)},
	}
	return s, filepath.Join(t.TempDir(), "bob")
}

// conflictingFeedbackTurn is the agent stub for a feedback turn that collides
// with Bob: both change the same line of feature.txt, so the rebase conflicts.
func conflictingFeedbackTurn(fake *fakeProvider, bobDir string, s session.Session, workdir, resume string) (*agent.Result, error) {
	if err := pushAsBob(fake.bare, bobDir, s.Branch, "feature.txt", "bob\n"); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(workdir, "feature.txt"), []byte("codey\n"), 0o644); err != nil {
		return nil, err
	}
	return &agent.Result{SessionID: resume, Result: "Updated the feature."}, nil
}

// requireConflictCheckpoint asserts the state a conflicted rebase leaves
// behind for the poll loop: the delivery still pending, a not-yet-run rebase
// turn checkpointed, and the workspace mid-rebase.
func requireConflictCheckpoint(t *testing.T, st store.Store, s session.Session) session.Session {
	t.Helper()
	cur, ok, err := st.Get(s.ID)
	if err != nil || !ok {
		t.Fatalf("get session: ok=%v err=%v", ok, err)
	}
	if cur.Status != session.StatusWorking || cur.PendingDelivery == nil || !cur.PendingDelivery.Push {
		t.Fatalf("conflict should leave the delivery pending: status %q pending %+v", cur.Status, cur.PendingDelivery)
	}
	if cur.PendingAgentRun == nil || cur.PendingAgentRun.Kind != session.PendingAgentRebase || !cur.PendingAgentRun.NotStarted {
		t.Fatalf("conflict should checkpoint a not-started rebase turn: %+v", cur.PendingAgentRun)
	}
	if !gitops.RebaseInProgress(context.Background(), cur.Workspace) {
		t.Fatal("workspace should be left mid-rebase for the agent")
	}
	return cur
}

// TestPushRejectedByOtherCommitsRebasesAndReplies: when someone pushes to
// codey's branch during its turn, the reply's push is rebased onto their
// commit and pushed again, with no agent involvement when the rebase is clean.
// The head cursor stays at the head the turn was based on, so their commit is
// still picked up as new activity on the next poll and reviewed like any other
// external commit.
func TestPushRejectedByOtherCommitsRebasesAndReplies(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s, bobDir := movedBranchSession(t, fake, m, st)

	var prompts []string
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		prompts = append(prompts, prompt)
		if len(prompts) == 1 {
			if err := pushAsBob(fake.bare, bobDir, s.Branch, "bob.txt", "bob\n"); err != nil {
				return nil, err
			}
			if err := os.WriteFile(filepath.Join(workdir, "ci.txt"), []byte("v1\n"), 0o644); err != nil {
				return nil, err
			}
			return &agent.Result{SessionID: resume, Result: "Added CI."}, nil
		}
		return &agent.Result{SessionID: resume, Result: "Reviewed."}, nil
	}

	pollAndWait(t, m)
	cur := waitStatus(t, st, s.ID, session.StatusWatching)

	if len(fake.posted) != 1 || !strings.Contains(fake.posted[0], "Added CI.") || strings.Contains(fake.posted[0], "Rebased") {
		t.Fatalf("a clean rebase should post the reply unchanged: %v", fake.posted)
	}
	if cur.Error != "" || cur.ConsecutiveErrors != 0 || cur.PendingDelivery != nil || cur.PendingAgentRun != nil {
		t.Fatalf("rebased delivery should complete cleanly: %+v", cur)
	}
	for _, f := range []string{"bob.txt", "ci.txt"} {
		if _, err := gitOutErr(fake.bare, "show", s.Branch+":"+f); err != nil {
			t.Fatalf("%s missing from the pushed branch: %v", f, err)
		}
	}
	if committer := gitOut(t, fake.bare, "log", "-1", "--format=%cn", s.Branch); committer != gitops.CommitterName {
		t.Fatalf("rebased commit committer = %q, want %q", committer, gitops.CommitterName)
	}
	if cur.LastHeadSHA != s.LastHeadSHA {
		t.Fatalf("head cursor = %s, want the head the turn was based on %s so Bob's commit is reviewed next", cur.LastHeadSHA, s.LastHeadSHA)
	}
	if runs, _ := st.ListAgentRuns(s.ID); len(runs) != 2 {
		t.Fatalf("a clean rebase needs no agent turn, got runs %+v", runs)
	}

	// Next poll: the remote head now differs from the cursor, and the commits
	// in between include Bob's, which is reviewed as external activity.
	fake.headSHA = gitOut(t, fake.bare, "rev-parse", s.Branch)
	fake.commits = []session.Commit{{SHA: "bob", Author: "Bob", Committer: "Bob", Subject: "Bob's change"}}
	pollAndWait(t, m)
	waitStatus(t, st, s.ID, session.StatusWatching)
	if len(prompts) != 2 || !strings.Contains(prompts[1], "New commits were pushed to the branch by someone else") || !strings.Contains(prompts[1], "Bob's change") {
		t.Fatalf("Bob's commit should be reviewed on the next poll; prompts = %d, last:\n%s", len(prompts), prompts[len(prompts)-1])
	}
}

// TestRebaseConflictIsResolvedByTheAgent: when the rebase conflicts, the
// delivery checkpoints a rebase turn for the poll loop, which resumes the same
// agent conversation with the conflicted files; the server then continues the
// rebase with what the agent leaves in the working tree and posts the reply
// with the agent's account of the resolution appended.
func TestRebaseConflictIsResolvedByTheAgent(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s, bobDir := movedBranchSession(t, fake, m, st)

	var calls atomic.Int32
	var conflictPrompt, conflictResume, conflictedContent atomic.Value
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		switch calls.Add(1) {
		case 1:
			return conflictingFeedbackTurn(fake, bobDir, s, workdir, resume)
		case 2:
			conflictPrompt.Store(prompt)
			conflictResume.Store(resume)
			content, err := os.ReadFile(filepath.Join(workdir, "feature.txt"))
			if err != nil {
				return nil, err
			}
			conflictedContent.Store(string(content))
			if err := os.WriteFile(filepath.Join(workdir, "feature.txt"), []byte("bob\ncodey\n"), 0o644); err != nil {
				return nil, err
			}
			return &agent.Result{SessionID: resume, Result: "Kept both lines."}, nil
		}
		return nil, fmt.Errorf("unexpected agent call %d", calls.Load())
	}

	// The work unit's delivery hits the conflict and hands it off.
	pollAndWait(t, m)
	if calls.Load() != 1 {
		t.Fatalf("the delivery must not run the conflict turn inline; agent calls = %d", calls.Load())
	}
	requireConflictCheckpoint(t, st, s)

	// The poll loop launches the rebase turn through the agent gate.
	cur := pollUntilStatus(t, m, st, s.ID, session.StatusWatching)

	if calls.Load() != 2 {
		t.Fatalf("agent calls = %d, want the turn and one conflict resolution", calls.Load())
	}
	if conflictResume.Load() != "cs-1" {
		t.Fatalf("conflict resolution should resume the session's conversation, resumed %v", conflictResume.Load())
	}
	if p, _ := conflictPrompt.Load().(string); !strings.Contains(p, "conflicts in:\n- feature.txt") || !strings.Contains(p, "Do NOT run git add") || strings.Contains(p, continuationInstructions) {
		t.Fatalf("the first launch should send the conflict prompt itself:\n%s", p)
	}
	if c, _ := conflictedContent.Load().(string); !strings.Contains(c, "<<<<<<<") || !strings.Contains(c, "bob") || !strings.Contains(c, "codey") {
		t.Fatalf("agent should see the conflict markers, saw %q", c)
	}
	if got, _ := gitOutErr(fake.bare, "show", s.Branch+":feature.txt"); got != "bob\ncodey" {
		t.Fatalf("pushed feature.txt = %q, want the merged result", got)
	}
	if len(fake.posted) != 1 {
		t.Fatalf("reply not posted: %v", fake.posted)
	}
	reply := fake.posted[0]
	body, note, marker := strings.Index(reply, "Updated the feature."), strings.Index(reply, "Kept both lines."), strings.Index(reply, commentMarker)
	if body < 0 || note < 0 || marker < 0 || !(body < note && note < marker) || !strings.Contains(reply, "**Rebased**") {
		t.Fatalf("reply should carry the resolution note between the reply and the stamp:\n%s", reply)
	}
	if cur.Error != "" || cur.ConsecutiveErrors != 0 || cur.LastHeadSHA != s.LastHeadSHA || cur.PendingAgentRun != nil {
		t.Fatalf("resolved delivery should complete cleanly with the base head as cursor: %+v", cur)
	}
	runs, _ := st.ListAgentRuns(s.ID)
	if len(runs) != 3 || runs[2].Kind != "rebase" || runs[2].ResumeAgentSessionID != "cs-1" {
		t.Fatalf("conflict resolution should be recorded as a rebase run, got %+v", runs)
	}
}

// TestRebaseTurnWaitsForAgentSlot: the rebase turn takes a concurrency slot
// for its agent like any other turn; while the agent is at capacity it is not
// launched, and it runs once a slot frees.
func TestRebaseTurnWaitsForAgentSlot(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	m.cfg.MaxConcurrency = 1
	s, bobDir := movedBranchSession(t, fake, m, st)

	var calls atomic.Int32
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		if calls.Add(1) == 1 {
			return conflictingFeedbackTurn(fake, bobDir, s, workdir, resume)
		}
		if err := os.WriteFile(filepath.Join(workdir, "feature.txt"), []byte("bob\ncodey\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: resume, Result: "Kept both lines."}, nil
	}

	pollAndWait(t, m)
	requireConflictCheckpoint(t, st, s)

	// Another task holds claude's only slot: the rebase turn must wait.
	g := m.gateFor("claude")
	if !g.acquire() {
		t.Fatal("test could not take the agent slot")
	}
	pollAndWait(t, m)
	cur := requireConflictCheckpoint(t, st, s)
	if calls.Load() != 1 || !cur.PendingAgentRun.NotStarted {
		t.Fatalf("rebase turn ran without a slot: calls=%d checkpoint=%+v", calls.Load(), cur.PendingAgentRun)
	}

	g.release()
	pollUntilStatus(t, m, st, s.ID, session.StatusWatching)
	if calls.Load() != 2 || len(fake.posted) != 1 {
		t.Fatalf("rebase turn should run once the slot frees: calls=%d posted=%v", calls.Load(), fake.posted)
	}
}

// TestRebaseTurnPausesOnUsageLimit: a usage limit during conflict resolution
// pauses the agent and keeps the checkpoint, and the turn is resumed — in the
// same conversation, mid-rebase — once the pause lifts.
func TestRebaseTurnPausesOnUsageLimit(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s, bobDir := movedBranchSession(t, fake, m, st)

	var calls atomic.Int32
	var resumedPrompt atomic.Value
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		switch calls.Add(1) {
		case 1:
			return conflictingFeedbackTurn(fake, bobDir, s, workdir, resume)
		case 2:
			return &agent.Result{SessionID: resume}, &agent.LimitError{Agent: "claude", RetryAt: time.Now().Add(300 * time.Millisecond)}
		}
		resumedPrompt.Store(prompt)
		if err := os.WriteFile(filepath.Join(workdir, "feature.txt"), []byte("bob\ncodey\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: resume, Result: "Kept both lines."}, nil
	}

	pollAndWait(t, m)
	requireConflictCheckpoint(t, st, s)

	pollAndWait(t, m)
	waitPaused(t, m, "claude")
	cur, _, _ := st.Get(s.ID)
	if calls.Load() != 2 || cur.Status != session.StatusWorking || cur.PendingAgentRun == nil || cur.PendingAgentRun.NotStarted || cur.ConsecutiveErrors != 0 {
		t.Fatalf("limit should pause with the checkpoint kept, not fail: calls=%d session=%+v", calls.Load(), cur)
	}
	if !gitops.RebaseInProgress(context.Background(), cur.Workspace) {
		t.Fatal("workspace should stay mid-rebase through the pause")
	}

	cur = pollUntilStatus(t, m, st, s.ID, session.StatusWatching)
	if calls.Load() != 3 || len(fake.posted) != 1 {
		t.Fatalf("turn should resume after the pause: calls=%d posted=%v", calls.Load(), fake.posted)
	}
	if p, _ := resumedPrompt.Load().(string); !strings.Contains(p, continuationInstructions) {
		t.Fatalf("the resumed turn should continue rather than restart:\n%s", p)
	}
	if cur.Error != "" || cur.PendingAgentRun != nil {
		t.Fatalf("resumed delivery should complete cleanly: %+v", cur)
	}
}

// TestRebaseConflictTheAgentNeverResolvesGivesUp: an agent that keeps leaving
// the conflict markers in place is given maxConflictTurns turns, then the
// delivery falls back to the give-up path — the rebase abandoned, the reply
// dropped, the session notified and returned to watching with cursors
// advanced — rather than committing markers or looping forever.
func TestRebaseConflictTheAgentNeverResolvesGivesUp(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, rec := newTestManagerN(t, fake)
	m.cfg.MaxConsecutiveErrors = 1
	s, bobDir := movedBranchSession(t, fake, m, st)

	var calls atomic.Int32
	var prompts []string
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		if calls.Add(1) == 1 {
			return conflictingFeedbackTurn(fake, bobDir, s, workdir, resume)
		}
		prompts = append(prompts, prompt)
		// Claims success without touching the file.
		return &agent.Result{SessionID: resume, Result: "Resolved."}, nil
	}

	pollAndWait(t, m)
	requireConflictCheckpoint(t, st, s)
	cur := pollUntilStatus(t, m, st, s.ID, session.StatusWatching)
	waitIdle(t, m)

	if calls.Load() != 1+maxConflictTurns {
		t.Fatalf("agent calls = %d, want the turn plus %d resolution attempts", calls.Load(), maxConflictTurns)
	}
	if len(prompts) < 2 || strings.Contains(prompts[0], "still stopped") || !strings.Contains(prompts[1], "still stopped") {
		t.Fatalf("later attempts should say the rebase is still stopped; prompts:\n%s", strings.Join(prompts, "\n---\n"))
	}
	if len(fake.posted) != 0 {
		t.Fatalf("a dropped reply must not be posted: %v", fake.posted)
	}
	if !strings.Contains(cur.Error, "rebasing onto the updated branch failed") || !strings.Contains(cur.Error, "still conflicted") {
		t.Fatalf("session error should say why the rebase was abandoned, got %q", cur.Error)
	}
	if cur.PendingDelivery != nil || cur.PendingAgentRun != nil || cur.ConsecutiveErrors != 0 || cur.LastHeadSHA != s.LastHeadSHA {
		t.Fatalf("give-up should drop the delivery and keep the base head as cursor: %+v", cur)
	}
	if _, err := os.Stat(s.Workspace); !os.IsNotExist(err) {
		t.Fatalf("give-up should release the workspace, stat err = %v", err)
	}
	if got, _ := gitOutErr(fake.bare, "show", s.Branch+":feature.txt"); got != "bob" {
		t.Fatalf("origin should be left as Bob pushed it, feature.txt = %q", got)
	}
	if !slices.Contains(rec.types(), session.EventError) {
		t.Fatalf("expected an error notification, got %v", rec.types())
	}
}

// gitOutErr is gitOut for use where a failure is an answer rather than a
// test failure.
func gitOutErr(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}
