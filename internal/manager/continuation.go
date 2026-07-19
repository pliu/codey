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

const continuationPrompt = `Continue the interrupted task from where you left off. Inspect the current workspace and preserve work already completed. Finish the original task, then provide the final response in the format originally requested.`

func (m *Manager) checkpointAgentLimit(s session.Session, pending session.PendingAgentRun, res *agent.Result, resumeID string) (bool, error) {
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
	if !workspaceCanResume(s.Workspace) {
		m.abandonAgentContinuation(s, "workspace is missing or is not a Git repository")
		return
	}
	prov, err := m.provider(s)
	if err != nil {
		m.failTask(ctx, id, "agent continuation", "Agent continuation failed", err)
		return
	}
	if pending.Kind == session.PendingAgentReview {
		state, headSHA, infoErr := prov.PRInfo(ctx, s.Owner, s.Repo, s.PRNumber)
		if infoErr != nil {
			m.failTask(ctx, id, "agent continuation", "Agent continuation failed", infoErr)
			return
		}
		if state != hosting.PROpen {
			m.finish(s, session.StatusClosed)
			return
		}
		if headSHA != pending.HeadSHA {
			m.abandonAgentContinuation(s, "pull request head changed while the review was paused")
			return
		}
	}

	res := &agent.Result{SessionID: pending.AgentSessionID, Result: pending.CompletedOutput}
	if !pending.Completed {
		if err := stripRemoteToken(prov, s); err != nil {
			m.failTask(ctx, id, "agent continuation", "Agent continuation failed", err)
			return
		}
		cctx, cancel := context.WithTimeout(ctx, m.cfg.AgentTimeout)
		res, err = m.runAgent(cctx, s, pending.Kind, s.Workspace, continuationPrompt, pending.AgentSessionID)
		cancel()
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
	case session.PendingAgentReview:
		state, headSHA, err := prov.PRInfo(ctx, s.Owner, s.Repo, s.PRNumber)
		if err != nil {
			return err
		}
		if state != hosting.PROpen {
			m.finish(s, session.StatusClosed)
			return nil
		}
		if headSHA != pending.HeadSHA {
			m.abandonAgentContinuation(s, "pull request head changed while the review was paused")
			return nil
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
