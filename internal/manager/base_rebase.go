package manager

import (
	"context"
	"fmt"
	"strings"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/gitops"
	"github.com/pliu/codey/internal/session"
)

// rebaseFeedback runs on the fresh clone, whose origin refs and default branch
// were just fetched. Interrupted turns resume their checkpoint without fetching
// or rebasing again over the agent's unfinished work.
func (m *Manager) rebaseFeedback(ctx context.Context, s session.Session, feedback *session.PendingAgentRun) (bool, error) {
	branch, err := gitops.DefaultBranch(ctx, s.Workspace)
	if err != nil {
		return false, fmt.Errorf("find repository default branch: %w", err)
	}
	base, err := gitops.RefSHA(ctx, s.Workspace, "origin/"+branch)
	if err != nil {
		return false, err
	}
	current, err := gitops.HeadSHA(ctx, s.Workspace)
	if err != nil {
		return false, err
	}
	upToDate, err := gitops.IsAncestor(ctx, s.Workspace, base, current)
	if err != nil || upToDate {
		return false, err
	}
	feedback.LeaseSHA = current
	conflicted, err := gitops.Rebase(ctx, s.Workspace, base)
	if err != nil {
		return false, err
	}
	if !conflicted {
		feedback.OriginalPrompt = baseRebasedPrompt(branch, feedback.OriginalPrompt)
		return false, nil
	}
	pending := session.PendingAgentRun{
		Kind: session.PendingAgentBaseRebase, WatchDriven: true,
		Feedback: feedback, RebaseBranch: branch, RebaseHeadSHA: base,
	}
	return true, m.scheduleBaseConflict(ctx, s, pending)
}

func baseRebasedPrompt(branch, prompt string) string {
	return fmt.Sprintf("The branch was rebased onto the latest origin/%s before this turn because the default branch had new commits. Review the updated code when addressing the request. Any rebase conflicts have been resolved.\n\n%s", branch, prompt)
}

func (m *Manager) savePreparedTurn(s session.Session, pending session.PendingAgentRun) error {
	pending.AgentSessionID = s.AgentSessionID
	pending.PreviousAgentSessionID = s.AgentSessionID
	pending.Completed, pending.CompletedOutput = false, ""
	pending.NotStarted = true
	updated, err := m.updateUnlessTerminal(s.ID, func(x *session.Session) {
		x.AgentSessionID = s.AgentSessionID
		x.PendingAgentRun = &pending
	})
	if err == nil && !updated {
		err = fmt.Errorf("session %s no longer accepts a prepared turn", s.ID)
	}
	return err
}

func (m *Manager) scheduleBaseConflict(ctx context.Context, s session.Session, pending session.PendingAgentRun) error {
	files, err := gitops.ConflictedFiles(ctx, s.Workspace)
	if err != nil {
		return err
	}
	pending.ConflictTurns++
	pending.OriginalPrompt = fmt.Sprintf(`Rebasing this branch onto the latest origin/%s before responding to new activity stopped with merge conflicts in:
- %s

Resolve these conflicts in the working tree, preserving the intent of both changes and removing all conflict markers. Handle deleted or renamed files as needed. A previous resolution may have left markers, or another commit may now conflict.
Do NOT run git add, git rebase --continue, git rebase --abort, or other commands that modify Git state. The server stages the resolution and continues the rebase. Give a brief account of the resolution.

The triggering request below is context only for this turn. Wait until the server finishes the rebase and sends the request again before implementing it:

%s`, pending.RebaseBranch, strings.Join(files, "\n- "), pending.Feedback.OriginalPrompt)
	return m.savePreparedTurn(s, pending)
}

func (m *Manager) completeBaseRebaseTurn(ctx context.Context, s session.Session, pending session.PendingAgentRun, res *agent.Result) error {
	if pending.Feedback == nil {
		return fmt.Errorf("base rebase has no feedback to resume")
	}
	s.AgentSessionID = res.SessionID
	if gitops.RebaseInProgress(ctx, s.Workspace) {
		conflicted, err := m.continueRebase(ctx, s)
		if err != nil {
			return err
		}
		if conflicted {
			if pending.ConflictTurns >= maxConflictTurns {
				// Keep the checkpoint and workspace for diagnosis/manual retry,
				// but stop automatic retries of a resolution that never finishes.
				reason := fmt.Sprintf("rebase onto %s still has conflicts after %d agent turns", pending.RebaseBranch, pending.ConflictTurns)
				updated, err := m.updateUnlessTerminal(s.ID, func(x *session.Session) {
					x.Status, x.Error = session.StatusError, reason
				})
				if err == nil && updated {
					m.emit(ctx, s, session.EventError, "Rebase conflict resolution failed", reason)
				}
				return err
			}
			return m.scheduleBaseConflict(ctx, s, pending)
		}
	}
	incorporated, err := gitops.IsAncestor(ctx, s.Workspace, pending.RebaseHeadSHA, "HEAD")
	if err != nil {
		return err
	}
	if !incorporated {
		return fmt.Errorf("rebase onto %s did not incorporate the fetched default branch commit", pending.RebaseBranch)
	}
	feedback := *pending.Feedback
	feedback.OriginalPrompt = baseRebasedPrompt(pending.RebaseBranch, feedback.OriginalPrompt)
	return m.savePreparedTurn(s, feedback)
}
