package manager

import (
	"context"
	"time"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
)

// runAgentTurn applies the mechanics shared by every agent invocation: remove
// provider credentials from the workspace, enforce the configured timeout,
// and run the recorded agent call.
func (m *Manager) runAgentTurn(ctx context.Context, prov hosting.Provider, s session.Session, kind, prompt, resumeID string) (*agent.Result, error) {
	if err := stripRemoteToken(prov, s); err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, m.cfg.AgentTimeout)
	defer cancel()
	return m.runAgent(cctx, s, kind, s.Workspace, prompt, resumeID)
}

// runCheckpointableAgentTurn additionally persists enough state to resume a
// turn interrupted by a usage limit. checkpointed is true only when a usable
// agent conversation ID was available and the continuation was saved.
// startupLimit identifies an auto-selected new session rejected within five
// seconds of starting its agent: even if the provider returned a conversation
// ID, that attempt is deliberately not checkpointed so it can restart fresh on
// a different agent.
func (m *Manager) runCheckpointableAgentTurn(ctx context.Context, prov hosting.Provider, s session.Session, kind, prompt, resumeID string, pending session.PendingAgentRun) (*agent.Result, bool, bool, error) {
	started := time.Now()
	res, err := m.runAgentTurn(ctx, prov, s, kind, prompt, resumeID)
	if agent.AsLimit(err) == nil {
		return res, false, false, err
	}
	startupLimit := s.AgentAutoSelected && s.AgentSessionID == "" && resumeID == "" && time.Since(started) <= m.startupLimitWindow
	if startupLimit {
		return res, false, true, err
	}
	checkpointed, saveErr := m.checkpointAgentLimit(s, pending, res, resumeID)
	if saveErr != nil {
		return res, false, false, saveErr
	}
	return res, checkpointed, false, err
}
