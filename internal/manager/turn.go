package manager

import (
	"context"
	"errors"
	"fmt"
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
	if err := stripRemoteToken(prov, s); err != nil {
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
	return res, err
}

// runCheckpointableAgentTurn additionally persists enough state to resume a
// turn interrupted by a usage limit or by AgentTimeout. checkpointed is true
// only when a usable agent conversation ID was available and the continuation
// was saved. startupLimit identifies an auto-selected new session rejected
// within five seconds of starting its agent: even if the provider returned a
// conversation ID, that attempt is deliberately not checkpointed so it can
// restart fresh on a different agent.
func (m *Manager) runCheckpointableAgentTurn(ctx context.Context, prov hosting.Provider, s session.Session, kind, prompt, resumeID string, pending session.PendingAgentRun) (*agent.Result, bool, bool, error) {
	started := time.Now()
	res, err := m.runAgentTurn(ctx, prov, s, kind, prompt, resumeID)
	limit := agent.AsLimit(err)
	if limit == nil && !errors.Is(err, errAgentTimeout) {
		return res, false, false, err
	}
	startupLimit := limit != nil && s.AgentAutoSelected && s.AgentSessionID == "" && resumeID == "" && time.Since(started) <= m.startupLimitWindow
	if startupLimit {
		return res, false, true, err
	}
	checkpointed, saveErr := m.checkpointAgentRun(s, pending, res, resumeID)
	if saveErr != nil {
		return res, false, false, saveErr
	}
	return res, checkpointed, false, err
}
