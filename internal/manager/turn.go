package manager

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
)

// errAgentTimeout marks a turn that AgentTimeout cut short. It is recognized
// rather than merely reported because the work the agent did before the
// deadline is still in the workspace and in its conversation: like a usage
// limit, a timeout is a turn to resume, not one to replay. Unlike a usage
// limit it is still a failure — an agent that never finishes must not be
// resumed forever — so every timeout, on any attempt of any kind of turn,
// counts against MaxConsecutiveErrors (see failTask and finishWatchTask); the
// checkpoint is what makes the retries continuations rather than replays.
var errAgentTimeout = errors.New("agent run exceeded AgentTimeout")

// runAgentTurn applies the mechanics shared by every agent invocation: remove
// provider credentials from the workspace, enforce the configured timeout,
// and run the recorded agent call.
func (m *Manager) runAgentTurn(ctx context.Context, prov hosting.Provider, s session.Session, kind, prompt, resumeID string) (*agent.Result, error) {
	if err := stripRemoteToken(ctx, prov, s); err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, m.cfg.AgentTimeout)
	defer cancel()
	res, err := m.runAgent(cctx, s, kind, s.Workspace, prompt, resumeID)
	// The CLI reports being killed, not why; the deadline that did it is known
	// here. An outer cancellation (server shutdown) leaves cctx canceled rather
	// than expired, so it isn't mistaken for a timeout.
	if err != nil && cctx.Err() == context.DeadlineExceeded {
		err = fmt.Errorf("%w (%s): %w", errAgentTimeout, m.cfg.AgentTimeout, err)
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return res, err
}

// runCheckpointableAgentTurn owns conversation and output checkpointing for
// fresh and resumed turns alike. startupLimit permits the caller to reassign
// only a new conversation rejected before any useful work could start.
func (m *Manager) runCheckpointableAgentTurn(ctx context.Context, prov hosting.Provider, s session.Session, kind, prompt, resumeID string, pending session.PendingAgentRun) (*agent.Result, bool, error) {
	started := time.Now()
	res, err := m.runAgentTurn(ctx, prov, s, kind, prompt, resumeID)
	outcome := classifyTurnError(err)
	startupLimit := outcome == turnLimited && s.PendingAgentRun == nil && s.AgentAutoSelected && s.AgentSessionID == "" && resumeID == "" && time.Since(started) <= m.startupLimitWindow
	if startupLimit {
		return res, true, err
	}
	if outcome == turnLimited || outcome == turnTimedOut || ctx.Err() != nil {
		if saveErr := m.checkpointAgentRun(s, pending, res, resumeID); saveErr != nil && ctx.Err() == nil {
			return res, false, saveErr
		}
	} else if err == nil {
		if res == nil {
			return nil, false, fmt.Errorf("agent returned no result")
		}
		if res.SessionID == "" {
			res.SessionID = resumeID
		}
		pending.AgentSessionID = res.SessionID
		if s.PendingAgentRun != nil {
			pending.PreviousAgentSessionID = s.PendingAgentRun.PreviousAgentSessionID
		} else {
			pending.PreviousAgentSessionID = s.AgentSessionID
		}
		pending.Completed, pending.CompletedOutput = true, res.Result
		updated, saveErr := m.updateUnlessTerminal(s.ID, func(x *session.Session) {
			x.AgentSessionID = res.SessionID
			x.PendingAgentRun = &pending
		})
		if saveErr != nil {
			return res, false, saveErr
		}
		if !updated {
			return res, false, fmt.Errorf("session %s no longer accepts a completed turn", s.ID)
		}
	}
	return res, false, err
}

type turnOutcome uint8

const (
	turnSucceeded turnOutcome = iota
	turnFailed
	turnLimited
	turnTimedOut
	turnCanceled
	turnMissing
)

func classifyTurnError(err error) turnOutcome {
	switch {
	case err == nil:
		return turnSucceeded
	case errors.Is(err, errAgentTimeout):
		return turnTimedOut
	case errors.Is(err, context.Canceled):
		return turnCanceled
	case agent.AsLimit(err) != nil:
		return turnLimited
	case errors.Is(err, hosting.ErrNotFound):
		return turnMissing
	default:
		return turnFailed
	}
}

type failurePolicy uint8

const (
	countFailures failurePolicy = iota
	retryWatchFailures
	retryFinalizationFailures
)

// handleTaskError classifies once, then applies the operation's explicit
// retry policy. Finalizing completed watch work never replays the agent.
func (m *Manager) handleTaskError(ctx context.Context, s session.Session, policy failurePolicy, kind, title string, err error) {
	if err == nil || ctx.Err() != nil {
		return
	}
	switch classifyTurnError(err) {
	case turnCanceled:
		return
	case turnLimited:
		m.pauseForLimit(agent.AsLimit(err), s.ID, m.agentName(s))
		return
	case turnMissing:
		if policy == retryWatchFailures {
			m.failPoll(s, err)
			return
		}
	case turnTimedOut:
		m.countTaskFailure(ctx, s.ID, kind, title, err)
		return
	}
	if policy != countFailures {
		log.Printf("session %s: %s failed, will retry: %v", s.ID, kind, err)
		return
	}
	m.countTaskFailure(ctx, s.ID, kind, title, err)
}
