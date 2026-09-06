package manager

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/gitops"
	"github.com/pliu/codey/internal/session"
)

func TestFeedbackRebasesDefaultBranch(t *testing.T) {
	for _, branch := range []string{"main", "master", "trunk"} {
		t.Run(branch, func(t *testing.T) {
			fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
			if branch != "main" {
				gitT(t, fake.bare, "branch", "-m", "main", branch)
				gitT(t, fake.bare, "symbolic-ref", "HEAD", "refs/heads/"+branch)
			}
			m, st := newTestManager(t, fake)
			s, _ := movedBranchSession(t, fake, m, st)
			if err := pushAsBob(fake.bare, filepath.Join(t.TempDir(), "base"), branch, "base.txt", "upstream\n"); err != nil {
				t.Fatal(err)
			}
			base := gitOut(t, fake.bare, "rev-parse", branch)
			var received string
			m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
				received = prompt
				if ok, err := gitops.IsAncestor(ctx, wd, base, "HEAD"); err != nil || !ok {
					return nil, fmt.Errorf("base not incorporated: %v", err)
				}
				return &agent.Result{SessionID: resume, Result: "No further edits needed."}, nil
			}
			pollAndWait(t, m)
			cur := waitStatus(t, st, s.ID, session.StatusWatching)
			if !strings.Contains(received, "rebased onto the latest origin/"+branch) || !strings.Contains(received, "please update the feature") {
				t.Fatalf("missing rebase/request context: %s", received)
			}
			if ok, err := gitops.IsAncestor(context.Background(), fake.bare, base, s.Branch); err != nil || !ok {
				t.Fatalf("rebased branch was not published: %v", err)
			}
			if cur.LastHeadSHA == s.LastHeadSHA || len(fake.posted) != 1 {
				t.Fatalf("rebase without agent edits must push and reply: %+v, %v", cur, fake.posted)
			}
		})
	}
}

func TestFeedbackWithoutBaseChangesDoesNotAnnounceRebase(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s, _ := movedBranchSession(t, fake, m, st)
	var received string
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		received = prompt
		return &agent.Result{SessionID: resume, Result: "No changes needed."}, nil
	}
	pollAndWait(t, m)
	waitStatus(t, st, s.ID, session.StatusWatching)
	if strings.Contains(received, "rebased") || gitOut(t, fake.bare, "rev-parse", s.Branch) != s.LastHeadSHA {
		t.Fatalf("up-to-date branch changed or announced a rebase: %s", received)
	}
}

func TestBaseConflictResolvesBeforeFeedback(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s, _ := movedBranchSession(t, fake, m, st)
	if err := pushAsBob(fake.bare, filepath.Join(t.TempDir(), "base"), "main", "feature.txt", "upstream\n"); err != nil {
		t.Fatal(err)
	}
	pollAndWait(t, m)
	cur, _, _ := st.Get(s.ID)
	if cur.PendingAgentRun == nil || cur.PendingAgentRun.Kind != session.PendingAgentBaseRebase || cur.PendingAgentRun.Feedback.LeaseSHA != s.LastHeadSHA {
		t.Fatalf("missing conflict/feedback checkpoint: %+v", cur.PendingAgentRun)
	}
	if !gitops.RebaseInProgress(context.Background(), s.Workspace) || len(fake.posted) != 0 {
		t.Fatal("conflict must precede feedback and delivery")
	}
	// Recover through a new manager, using the persisted conflict checkpoint.
	if err := m.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	m = New(context.Background(), st, m.registry, m.agents, nil, m.cfg)
	t.Cleanup(func() { m.Shutdown(context.Background()) })
	calls := 0
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		calls++
		if calls == 1 {
			if !strings.Contains(prompt, "merge conflicts in:\n- feature.txt") || !strings.Contains(prompt, "context only") || !strings.Contains(prompt, "please update the feature") {
				return nil, fmt.Errorf("bad conflict prompt: %s", prompt)
			}
			return &agent.Result{SessionID: resume, Result: "Kept both."}, os.WriteFile(filepath.Join(wd, "feature.txt"), []byte("upstream\nv1\n"), 0o644)
		}
		if gitops.RebaseInProgress(ctx, wd) || !strings.Contains(prompt, "rebased onto the latest origin/main") {
			return nil, fmt.Errorf("feedback ran before completed rebase: %s", prompt)
		}
		return &agent.Result{SessionID: resume, Result: "Addressed feedback."}, os.WriteFile(filepath.Join(wd, "feedback.txt"), []byte("done\n"), 0o644)
	}
	pollUntilStatus(t, m, st, s.ID, session.StatusWatching)
	waitIdle(t, m)
	if calls != 2 || len(fake.posted) != 1 {
		t.Fatalf("expected resolution then feedback: calls=%d replies=%v", calls, fake.posted)
	}
	if got := gitOut(t, fake.bare, "show", s.Branch+":feature.txt"); got != "upstream\nv1" {
		t.Fatalf("lost resolution: %q", got)
	}
	if got := gitOut(t, fake.bare, "show", s.Branch+":feedback.txt"); got != "done" {
		t.Fatalf("lost feedback: %q", got)
	}
}

func TestRebasedLeasePreservesConcurrentPush(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(fmt.Sprint(conflict), func(t *testing.T) {
			fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
			m, st := newTestManager(t, fake)
			s, bob := movedBranchSession(t, fake, m, st)
			if err := pushAsBob(fake.bare, filepath.Join(t.TempDir(), "base"), "main", "base.txt", "upstream\n"); err != nil {
				t.Fatal(err)
			}
			base := gitOut(t, fake.bare, "rev-parse", "main")
			calls := 0
			var incoming string
			m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
				calls++
				if calls == 1 {
					file := "bob.txt"
					if conflict {
						file = "feature.txt"
					}
					if err := pushAsBob(fake.bare, bob, s.Branch, file, "bob\n"); err != nil {
						return nil, err
					}
					incoming, _ = gitOutErr(fake.bare, "rev-parse", s.Branch)
					// Even a fetch during the agent's turn must not weaken the lease.
					if err := gitops.Fetch(ctx, wd); err != nil {
						return nil, err
					}
					return &agent.Result{SessionID: resume, Result: "Updated."}, os.WriteFile(filepath.Join(wd, "feature.txt"), []byte("codey\n"), 0o644)
				}
				if !conflict || !gitops.MergeInProgress(ctx, wd) || !strings.Contains(prompt, "force-with-lease") {
					return nil, fmt.Errorf("unexpected resolution: %s", prompt)
				}
				return &agent.Result{SessionID: resume, Result: "Kept both lines."}, os.WriteFile(filepath.Join(wd, "feature.txt"), []byte("bob\ncodey\n"), 0o644)
			}
			pollAndWait(t, m)
			pollUntilStatus(t, m, st, s.ID, session.StatusWatching)
			waitIdle(t, m)
			for _, ancestor := range []string{base, incoming} {
				if ok, err := gitops.IsAncestor(context.Background(), fake.bare, ancestor, s.Branch); err != nil || !ok {
					t.Fatalf("lost commit %s: %v", ancestor, err)
				}
			}
			wantCalls := 1
			if conflict {
				wantCalls = 2
			}
			if calls != wantCalls || len(fake.posted) != 1 {
				t.Fatalf("calls=%d replies=%v", calls, fake.posted)
			}
			if conflict && !strings.Contains(fake.posted[0], "Merged concurrent changes") {
				t.Fatalf("missing resolution note: %v", fake.posted)
			}
		})
	}
}

func TestLeaseRejectsRemoteRewriteOrDeletion(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		t.Run(fmt.Sprint(deleted), func(t *testing.T) {
			fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
			m, st := newTestManager(t, fake)
			s, _ := movedBranchSession(t, fake, m, st)
			if err := pushAsBob(fake.bare, filepath.Join(t.TempDir(), "base"), "main", "base.txt", "new base\n"); err != nil {
				t.Fatal(err)
			}
			base := gitOut(t, fake.bare, "rev-parse", "main")
			m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
				args := []string{"update-ref", "refs/heads/" + s.Branch, base}
				if deleted {
					args = []string{"update-ref", "-d", "refs/heads/" + s.Branch}
				}
				return &agent.Result{SessionID: resume, Result: "Done."}, gitT(nil, fake.bare, args...)
			}
			pollAndWait(t, m)
			cur := waitStatus(t, st, s.ID, session.StatusWatching)
			if cur.Error == "" || len(fake.posted) != 0 || cur.PendingDelivery != nil {
				t.Fatalf("must drop/report unsafe push: %+v, %v", cur, fake.posted)
			}
			if deleted {
				if gitops.RefExists(context.Background(), fake.bare, "refs/heads/"+s.Branch) {
					t.Fatal("deleted branch was recreated")
				}
			} else if got := gitOut(t, fake.bare, "rev-parse", s.Branch); got != base {
				t.Fatalf("rewritten remote was overwritten: %s", got)
			}
		})
	}
}

// Exercise the crash windows both before merge and after Git completed it,
// before the updated lease was persisted. Neither may rerun the coding agent.
func TestLeaseIntegrationCheckpointRecovery(t *testing.T) {
	for _, merged := range []bool{false, true} {
		t.Run(fmt.Sprint(merged), func(t *testing.T) {
			fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
			m, st := newTestManager(t, fake)
			s, bob := movedBranchSession(t, fake, m, st)
			ctx := context.Background()
			if err := pushAsBob(fake.bare, filepath.Join(t.TempDir(), "base"), "main", "base.txt", "new base\n"); err != nil {
				t.Fatal(err)
			}
			if err := freshWorkspace(ctx, fake, s, s.Branch); err != nil {
				t.Fatal(err)
			}
			if conflict, err := gitops.Rebase(ctx, s.Workspace, "origin/main"); err != nil || conflict {
				t.Fatalf("prepare rebase: %v, %v", conflict, err)
			}
			if err := pushAsBob(fake.bare, bob, s.Branch, "bob.txt", "bob\n"); err != nil {
				t.Fatal(err)
			}
			if err := gitops.Fetch(ctx, s.Workspace); err != nil {
				t.Fatal(err)
			}
			remote := gitOut(t, fake.bare, "rev-parse", s.Branch)
			pending := session.PendingDelivery{
				Kind: session.PendingComment, Body: "Already finished.", Push: true,
				LeaseSHA: s.LastHeadSHA, MergeHeadSHA: remote, RebaseRounds: 1,
				BaseHeadSHA: s.LastHeadSHA, LastCheckedAt: fake.feedback[0].CreatedAt,
			}
			if err := st.Update(s.ID, func(x *session.Session) {
				x.Status = session.StatusWorking
				x.PendingDelivery = &pending
			}); err != nil {
				t.Fatal(err)
			}
			if merged {
				if err := gitops.ConnectRebasedHistory(ctx, s.Workspace, pending.LeaseSHA); err != nil {
					t.Fatal(err)
				}
				if conflict, err := gitops.Merge(ctx, s.Workspace, remote); err != nil || conflict {
					t.Fatalf("prepare merge: %v, %v", conflict, err)
				}
			}
			m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
				return nil, fmt.Errorf("must not rerun completed coding work")
			}
			pollUntilStatus(t, m, st, s.ID, session.StatusWatching)
			waitIdle(t, m)
			if len(fake.posted) != 1 {
				t.Fatalf("delivery missing: %v", fake.posted)
			}
			for _, ref := range []string{"main", remote} {
				if ok, err := gitops.IsAncestor(ctx, fake.bare, ref, s.Branch); err != nil || !ok {
					t.Fatalf("lost %s: %v", ref, err)
				}
			}
		})
	}
}

func TestBaseConflictResolutionIsBounded(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s, _ := movedBranchSession(t, fake, m, st)
	if err := pushAsBob(fake.bare, filepath.Join(t.TempDir(), "base"), "main", "feature.txt", "upstream\n"); err != nil {
		t.Fatal(err)
	}
	calls := 0
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		calls++
		return &agent.Result{SessionID: resume, Result: "Resolved."}, nil
	}
	pollAndWait(t, m)
	cur := pollUntilStatus(t, m, st, s.ID, session.StatusError)
	waitIdle(t, m)
	if calls != maxConflictTurns || !strings.Contains(cur.Error, "still has conflicts") || len(fake.posted) != 0 {
		t.Fatalf("unbounded conflict or premature reply: calls=%d session=%+v replies=%v", calls, cur, fake.posted)
	}
	if got := gitOut(t, fake.bare, "rev-parse", s.Branch); got != s.LastHeadSHA {
		t.Fatal("unresolved branch was pushed")
	}
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		return &agent.Result{SessionID: resume, Result: "Resolved."}, os.WriteFile(filepath.Join(wd, "feature.txt"), []byte("upstream\nv1\n"), 0o644)
	}
	if err := m.Rerun(s.ID); err != nil {
		t.Fatal(err)
	}
	pollUntilStatus(t, m, st, s.ID, session.StatusWatching)
	waitIdle(t, m)
	if len(fake.posted) != 1 {
		t.Fatalf("manual rerun did not finish the request: %v", fake.posted)
	}
}

func TestLeaseRecoveryStopsWhenBranchKeepsMoving(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s, _ := movedBranchSession(t, fake, m, st)
	if err := pushAsBob(fake.bare, filepath.Join(t.TempDir(), "base"), "main", "base.txt", "upstream\n"); err != nil {
		t.Fatal(err)
	}
	bobRoot := t.TempDir()
	calls := 0
	m.runAgentOverride = func(ctx context.Context, wd, prompt, resume string) (*agent.Result, error) {
		calls++
		if err := pushAsBob(fake.bare, filepath.Join(bobRoot, fmt.Sprint(calls)), s.Branch, "feature.txt", fmt.Sprintf("bob %d\n", calls)); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: resume, Result: "Resolved."}, os.WriteFile(filepath.Join(wd, "feature.txt"), []byte(fmt.Sprintf("codey %d\n", calls)), 0o644)
	}
	pollAndWait(t, m)
	cur := pollUntilStatus(t, m, st, s.ID, session.StatusWatching)
	waitIdle(t, m)
	if calls != 1+maxRebaseRounds || !strings.Contains(cur.Error, "branch moved again") || len(fake.posted) != 0 {
		t.Fatalf("expected bounded recovery: calls=%d error=%s posted=%v", calls, cur.Error, fake.posted)
	}
	if got := gitOut(t, fake.bare, "show", s.Branch+":feature.txt"); got != fmt.Sprintf("bob %d", calls) {
		t.Fatalf("overwrote concurrent push: %s", got)
	}
}
