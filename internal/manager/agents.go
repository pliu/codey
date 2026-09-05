package manager

import (
	"log"
	"time"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/session"
)

// Agent selection and gating: which coding agent a session runs on, how many
// of an agent's sessions run at once, and what happens when an agent reports a
// usage limit.

// gateFor returns the gate for an agent, creating it on first use. Each agent
// has its own concurrency cap and usage-limit pause.
func (m *Manager) gateFor(agentName string) *gate {
	m.gatesMu.Lock()
	defer m.gatesMu.Unlock()
	g, ok := m.gates[agentName]
	if !ok {
		g = newGate(m.cfg.MaxConcurrency)
		m.gates[agentName] = g
	}
	return g
}

// agentName resolves the agent a session runs on, falling back to the default
// for older sessions stored before the field existed.
func (m *Manager) agentName(s session.Session) string {
	if s.Agent != "" {
		return s.Agent
	}
	return m.agents.Default()
}

// sessionGate is the gate of the agent a session runs on.
func (m *Manager) sessionGate(s session.Session) *gate { return m.gateFor(m.agentName(s)) }

// availableAgents returns the agents that can take work right now: discovered
// on this host (per the registry's latest probe of installed CLIs) and not
// paused for a usage limit. When exclude is non-empty it is omitted (used when
// reassigning away from a throttled agent).
func (m *Manager) availableAgents(exclude string) []string {
	var available []string
	for _, name := range m.agents.Available() {
		if name == exclude {
			continue
		}
		if _, paused := m.gateFor(name).paused(); !paused {
			available = append(available, name)
		}
	}
	return available
}

// pickAgent resolves the coding agent for a new session. A caller-specified
// agent is honored verbatim. When none is specified, one is chosen at random
// from the agents that are currently available — discovered on this host and
// not paused on a usage limit — so sessions spread across the providers that
// still have budget. When every discovered agent is paused, it falls back to
// the default; if the default itself isn't discovered on this host, another
// discovered agent is picked at random instead. The chosen name is stored on
// the session and reused for every later turn, so a session never switches
// agents mid-flight.
func (m *Manager) pickAgent(requested string) string {
	if requested != "" {
		return requested
	}
	if available := m.availableAgents(""); len(available) > 0 {
		return available[m.randIntn(len(available))]
	}
	discovered := m.agents.Available()
	if len(discovered) == 0 || m.agents.IsAvailable(m.agents.Default()) {
		return m.agents.Default()
	}
	return discovered[m.randIntn(len(discovered))]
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

// handleAgentLimit is what a one-shot task does when its agent turn came back
// throttled: restart the session on another agent if the limit rejected it at
// startup, otherwise hold this agent until its budget refreshes and let the
// poll loop pick the work back up.
//
// Whether the turn was checkpointed does not enter into it. A checkpoint pins
// the partially-completed turn to this agent and workspace, so it can only be
// resumed after a pause — which is what the non-startup branch does anyway, and
// runCheckpointableAgentTurn never reports a checkpoint and a startup limit
// together (a startup limit returns before checkpointing). Callers that keep a
// checkpointed workspace alive rather than reverting it, like runWorkUnit, need
// the flag; deciding between these two responses does not.
func (m *Manager) handleAgentLimit(le *agent.LimitError, s session.Session, startupLimit bool) {
	if startupLimit {
		m.restartAfterStartupLimit(le, s)
		return
	}
	m.pauseForLimit(le, s.ID, m.agentName(s))
}

// restartAfterStartupLimit reacts to a limit that rejected an auto-selected
// agent within the startup window. It pauses that agent, discards any provider
// conversation/resume state the failed startup happened to return, clears the
// workspace, and immediately relaunches the session on another available
// agent. If every other agent is unavailable, the session remains pending and
// retries fresh after the failed agent's pause lifts.
func (m *Manager) restartAfterStartupLimit(le *agent.LimitError, s session.Session) {
	if current, ok, err := m.store.Get(s.ID); err == nil && ok {
		s = current
	}
	current := m.agentName(s)
	m.pauseForLimit(le, s.ID, current)
	available := m.availableAgents(current)
	if len(available) == 0 {
		return // nothing else free; wait out current's throttle
	}
	next := available[m.randIntn(len(available))]
	updated, err := m.updateUnlessTerminal(s.ID, func(x *session.Session) {
		x.Agent = next
		x.AgentSessionID = ""
		x.AgentResumeState = ""
		x.PendingAgentRun = nil
		x.PendingDelivery = nil
		x.ConsecutiveErrors = 0
		x.Error = ""
	})
	if err != nil || !updated {
		if err != nil {
			log.Printf("session %s: reset after agent %q startup limit: %v", s.ID, current, err)
		}
		return
	}
	m.releaseWorkspace(s)
	m.inflightMu.Lock()
	m.relaunchFresh[s.ID] = true
	m.inflightMu.Unlock()
	log.Printf("session %s: agent %q hit a startup limit; restarting fresh on available agent %q",
		s.ID, current, next)
}

// AvailableAgentNames returns the agent names discovered on this host.
// DefaultAgentName returns the default. Both back the GET /api/agents
// endpoint, which deliberately omits undiscovered agents: they can't take
// sessions, so clients have no use for them.
func (m *Manager) AvailableAgentNames() []string { return m.agents.Available() }

func (m *Manager) DefaultAgentName() string { return m.agents.Default() }

// usableAgentOrAuto keeps a requested agent name only when it names an agent
// that can actually run here. Anything else falls back to automatic selection.
// It serves the requests that arrive as text on the hosting provider — a review
// trigger comment, an issue directive — where there is nobody to report a
// validation error to, and refusing the work outright over a typo or a CLI
// missing from this host is worse than picking an agent. Requests made through
// the API get validateRequest instead, which rejects them. source names the
// request in the log line that records the fallback.
func (m *Manager) usableAgentOrAuto(requested, source string) string {
	if requested == "" {
		return ""
	}
	if _, err := m.agents.Get(requested); err != nil {
		log.Printf("%s requested unknown agent %q; selecting an available agent", source, requested)
		return ""
	}
	if !m.agents.IsAvailable(requested) {
		log.Printf("%s requested agent %q, which is not installed on this host; selecting an available agent", source, requested)
		return ""
	}
	return requested
}
