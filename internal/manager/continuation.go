package manager

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
)

const continuationInstructions = `Continue the interrupted task from where you left off. Inspect the current workspace and preserve work already completed. Finish the original task, then provide the final response in the format originally requested.`

// continuationPrompt builds the prompt for resuming an interrupted turn.
// Normally the resumed conversation is the one the interrupted run itself
// created, so it already holds the original request and restating it would
// only duplicate context. The exception is a checkpoint that fell back to the
// conversation from before the turn: a usage limit can cut the run off before
// the agent ever received the request (the CLI may fail at startup, returning
// no conversation id), leaving the resumed conversation with no record of what
// this turn was meant to do. Only then is the request restated.
func continuationPrompt(pending session.PendingAgentRun) string {
	if pending.OriginalPrompt == "" || pending.AgentSessionID != pending.PreviousAgentSessionID {
		return continuationInstructions
	}
	return continuationInstructions + "\n\nFor reference, the original request for the interrupted turn was:\n\n" + pending.OriginalPrompt
}

// checkpointAgentRun records an interrupted turn — cut short by a usage limit
// or by AgentTimeout — as a pending agent run, so the work is resumed from the
// agent's own conversation instead of replayed from the top. It needs a
// conversation to resume: without an ID (an agent that died before naming one)
// there is nothing to point a checkpoint at, and the caller falls back to a
// fresh run.
func (m *Manager) checkpointAgentRun(s session.Session, pending session.PendingAgentRun, res *agent.Result, resumeID string) (bool, error) {
	agentSessionID := resumeID
	if res != nil && res.SessionID != "" {
		agentSessionID = res.SessionID
	}
	if agentSessionID == "" {
		return false, nil
	}
	pending.AgentSessionID = agentSessionID
	pending.PreviousAgentSessionID = s.AgentSessionID
	updated, err := m.updateUnlessTerminal(s.ID, func(x *session.Session) {
		x.AgentSessionID = agentSessionID
		x.PendingAgentRun = &pending
	})
	if err != nil {
		return false, err
	}
	if !updated {
		return false, fmt.Errorf("session %s no longer accepts an agent continuation", s.ID)
	}
	log.Printf("session %s: checkpointed interrupted %s run for agent session %s", s.ID, pending.Kind, agentSessionID)
	return true, nil
}

func (m *Manager) startPendingAgentRun(id string) {
	m.launch(id, true, func(s session.Session) bool {
		return s.Status == session.StatusWorking && s.PendingAgentRun != nil
	}, m.runPendingAgentTask)
}

func (m *Manager) runPendingAgentTask(id string) {
	ctx := context.Background()
	s, ok, err := m.store.Get(id)
	if err != nil {
		m.failTask(ctx, id, "agent continuation", "Agent continuation failed", err)
		return
	}
	if !ok || s.PendingAgentRun == nil {
		return
	}
	pending := *s.PendingAgentRun
	prov, err := m.provider(s)
	if err != nil {
		m.failTask(ctx, id, "agent continuation", "Agent continuation failed", err)
		return
	}
	if !workspaceCanResume(s.Workspace) {
		if pending.Kind == session.PendingAgentRebase && s.PendingDelivery != nil {
			// A fresh run cannot replace this turn: the mid-rebase workspace was
			// the whole point. Give the delivery up the way a failed rebase does.
			_ = m.handleNonRetryablePushError(ctx, s, s.PendingDelivery.LastCheckedAt, s.PendingDelivery.HeadSHA,
				&rebaseFailure{rejection: "push of the reply was rejected because the branch moved (non-fast-forward)",
					reason: "the mid-rebase workspace is missing"})
			return
		}
		m.abandonAgentContinuation(s, "workspace is missing or is not a Git repository")
		return
	}
	if pending.Kind == session.PendingAgentReview {
		proceed, guardErr := m.reviewStillCurrent(ctx, prov, s, pending)
		if guardErr != nil {
			m.failTask(ctx, id, "agent continuation", "Agent continuation failed", guardErr)
			return
		}
		if !proceed {
			return
		}
	}

	res := &agent.Result{SessionID: pending.AgentSessionID, Result: pending.CompletedOutput}
	if !pending.Completed {
		prompt := continuationPrompt(pending)
		if pending.NotStarted {
			// A checkpoint written before its turn ran: this is the turn, not
			// a continuation of it. Clear the mark first, so an interruption
			// from here on resumes rather than restarts.
			prompt = pending.OriginalPrompt
			pending.NotStarted = false
			updated, saveErr := m.updateUnlessTerminal(id, func(x *session.Session) {
				if x.PendingAgentRun != nil {
					x.PendingAgentRun.NotStarted = false
				}
			})
			if saveErr != nil || !updated {
				if saveErr == nil {
					saveErr = fmt.Errorf("session %s no longer accepts an agent run", id)
				}
				m.failTask(ctx, id, "agent continuation", "Agent continuation failed", saveErr)
				return
			}
		}
		res, err = m.runAgentTurn(ctx, prov, s, pending.Kind, prompt, pending.AgentSessionID)
		if err != nil {
			if le := agent.AsLimit(err); le != nil {
				if res != nil && res.SessionID != "" {
					pending.AgentSessionID = res.SessionID
					_, _ = m.updateUnlessTerminal(id, func(x *session.Session) {
						x.AgentSessionID = res.SessionID
						if x.PendingAgentRun != nil {
							x.PendingAgentRun.AgentSessionID = res.SessionID
						}
					})
				}
				m.pauseForLimit(le, id, m.agentName(s))
				return
			}
			m.failTask(ctx, id, "agent continuation", "Agent continuation failed", err)
			return
		}
		if res == nil {
			m.failTask(ctx, id, "agent continuation", "Agent continuation failed", fmt.Errorf("agent continuation returned no result"))
			return
		}
		if res.SessionID == "" {
			res.SessionID = pending.AgentSessionID
		}
		pending.AgentSessionID = res.SessionID
		pending.Completed = true
		pending.CompletedOutput = res.Result
		updated, saveErr := m.updateUnlessTerminal(id, func(x *session.Session) {
			x.AgentSessionID = res.SessionID
			x.PendingAgentRun = &pending
		})
		if saveErr != nil || !updated {
			if saveErr == nil {
				saveErr = fmt.Errorf("session %s no longer accepts a completed continuation", id)
			}
			m.failTask(ctx, id, "agent continuation", "Agent continuation failed", saveErr)
			return
		}
	}

	if err := m.completeAgentContinuation(ctx, prov, s, pending, res); err != nil {
		if pending.WatchDriven {
			// Watch-driven work historically retries transient failures without
			// consuming its feedback cursor. The completed output remains durable,
			// so the next poll retries only local/provider finalization.
			log.Printf("session %s: completed %s continuation finalization failed, will retry without rerunning agent: %v", id, pending.Kind, err)
			return
		}
		m.failTask(ctx, id, "agent continuation", "Agent continuation failed", err)
	}
}

func (m *Manager) completeAgentContinuation(ctx context.Context, prov hosting.Provider, s session.Session, pending session.PendingAgentRun, res *agent.Result) error {
	s.PendingAgentRun = &pending
	s.AgentSessionID = pending.AgentSessionID
	switch pending.Kind {
	case session.PendingAgentInitial:
		return m.completeInitialTurn(ctx, prov, s, res)
	case session.PendingAgentIssue:
		return m.completeIssueTurn(ctx, prov, s, res, pending.LastCheckedAt)
	case session.PendingAgentFeedback:
		return m.completeFeedbackTurn(ctx, prov, s, res, pending)
	case session.PendingAgentRebase:
		return m.completeRebaseTurn(ctx, prov, s, res)
	case session.PendingAgentReview:
		// Re-check even though runPendingAgentTask guarded before the agent ran:
		// the PR may have closed or gained commits during the (long) agent turn.
		proceed, err := m.reviewStillCurrent(ctx, prov, s, pending)
		if err != nil || !proceed {
			return err
		}
		diffLines, err := prov.PRDiffLines(ctx, s.Owner, s.Repo, s.PRNumber)
		if err != nil {
			return err
		}
		return m.completeReviewTurn(ctx, prov, s, res, pending.HeadSHA, diffLines)
	default:
		return fmt.Errorf("unknown pending agent run kind %q", pending.Kind)
	}
}

// reviewStillCurrent re-checks that a paused review's PR is still open at the
// same head. When it isn't, the session is finished (PR closed) or the
// continuation abandoned (head moved), and proceed is false.
func (m *Manager) reviewStillCurrent(ctx context.Context, prov hosting.Provider, s session.Session, pending session.PendingAgentRun) (proceed bool, err error) {
	state, headSHA, err := prov.PRInfo(ctx, s.Owner, s.Repo, s.PRNumber)
	if err != nil {
		return false, err
	}
	if state != hosting.PROpen {
		m.finish(s, session.StatusClosed)
		return false, nil
	}
	if headSHA != pending.HeadSHA {
		m.abandonAgentContinuation(s, "pull request head changed while the review was paused")
		return false, nil
	}
	return true, nil
}

func workspaceCanResume(workspace string) bool {
	info, err := os.Stat(filepath.Join(workspace, ".git"))
	return err == nil && info.IsDir()
}

func (m *Manager) abandonAgentContinuation(s session.Session, reason string) {
	next := session.StatusWorking
	if s.PendingAgentRun != nil && s.PendingAgentRun.WatchDriven {
		next = session.StatusWatching
	}
	_, _ = m.updateIfStatus(s.ID, session.StatusWorking, func(x *session.Session) {
		x.AgentSessionID = s.PendingAgentRun.PreviousAgentSessionID
		x.PendingAgentRun = nil
		x.Status = next
	})
	m.releaseWorkspace(s)
	log.Printf("session %s: cannot resume interrupted agent run (%s); falling back to a fresh run", s.ID, reason)
}
