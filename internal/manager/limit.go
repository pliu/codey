package manager

import (
	"errors"
	"log"
	"time"

	"codey.pliu.github.com/internal/agent"
)

// asLimit reports whether err (or anything it wraps) is a usage/token-limit
// failure, returning the typed error if so.
func asLimit(err error) *agent.LimitError {
	var le *agent.LimitError
	if errors.As(err, &le) {
		return le
	}
	return nil
}

// pauseForLimit holds every session on the agent until its usage limit is
// expected to refresh (the reported reset time, or now + LimitCooldown when the
// agent didn't report one). The paused sessions are retried automatically: the
// poll loop relaunches pending initial tasks and rediscovers watched-PR work
// once the pause lifts.
func (m *Manager) pauseForLimit(le *agent.LimitError, sessionID, agentName string) {
	until := le.RetryAt
	if until.IsZero() {
		until = time.Now().Add(m.cfg.LimitCooldown)
	}
	m.gateFor(agentName).pause(until)
	log.Printf("session %s: agent %q hit a usage limit; pausing its sessions until %s",
		sessionID, agentName, until.UTC().Format(time.RFC3339))
}
