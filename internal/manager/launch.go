package manager

import (
	"context"
	"log"

	"github.com/pliu/codey/internal/gitops"
	"github.com/pliu/codey/internal/session"
)

// Task launching: every unit of agent work runs as a launched task, deduped
// per session and gated per agent, with one error policy for tasks that give
// up.

// launch runs task(id) in a goroutine when a concurrency slot is free for the
// session's agent, the agent is not paused for a usage limit, and the session
// isn't already launched. Otherwise it does nothing: the session stays pending
// and the poll loop relaunches it once a slot frees or the pause lifts. A
// non-nil ready filter can veto the launch based on the loaded session. When
// gated is false the agent gate is bypassed — only the inflight dedup applies —
// for tasks that don't consume coding-agent quota or concurrency.
func (m *Manager) launch(id string, gated bool, ready func(session.Session) bool, task func(string)) {
	s, ok, err := m.store.Get(id)
	if err != nil || !ok {
		return
	}
	if ready != nil && !ready(s) {
		return
	}
	var g *gate
	if gated {
		g = m.sessionGate(s)
	}
	m.inflightMu.Lock()
	if m.inflight[id] {
		m.inflightMu.Unlock()
		return
	}
	if g != nil && !g.acquire() {
		m.inflightMu.Unlock()
		return
	}
	m.inflight[id] = true
	m.inflightMu.Unlock()
	go func() {
		defer func() {
			if g != nil {
				g.release()
			}
			m.inflightMu.Lock()
			delete(m.inflight, id)
			relaunchFresh := m.relaunchFresh[id]
			delete(m.relaunchFresh, id)
			m.inflightMu.Unlock()
			if relaunchFresh {
				m.startFreshSession(id)
			}
		}()
		task(id)
	}()
}

// startFreshSession starts the initial action for a just-reassigned session.
// It is called only after the previous launch released its inflight marker and
// old agent gate, so the replacement agent can acquire its own slot at once.
func (m *Manager) startFreshSession(id string) {
	s, ok, err := m.store.Get(id)
	if err != nil || !ok || s.Status != session.StatusWorking {
		return
	}
	if start := m.starter(nextSessionAction(s)); start != nil {
		start(id)
	}
}

// failTask counts one failed attempt at a session's task. Until the configured
// MaxConsecutiveErrors threshold is reached, the session is left pending and
// the poll loop relaunches it. At the threshold it flips to error and emits an
// event. This mirrors how the poll loop retries
// watched-PR work and how usage-limit pauses resume, so a transient agent
// error (e.g. the CLI exiting 1) gets another shot rather than killing the
// session outright. kind names the task in logs; eventTitle heads the
// notification when the session gives up.
func (m *Manager) failTask(ctx context.Context, id, kind, eventTitle string, err error) {
	gaveUp := false
	updated, _ := m.updateUnlessTerminal(id, func(s *session.Session) {
		s.ConsecutiveErrors++
		if s.ConsecutiveErrors >= m.cfg.MaxConsecutiveErrors {
			s.Status = session.StatusError
			s.Error = gitops.RedactToken(err.Error())
			gaveUp = true
		}
	})
	if !updated {
		return
	}
	if !gaveUp {
		log.Printf("session %s: %s failed, will retry: %v", id, kind, err)
		return
	}
	log.Printf("session %s: %s failed, giving up after %d attempts: %v",
		id, kind, m.cfg.MaxConsecutiveErrors, err)
	if cur, ok, _ := m.store.Get(id); ok {
		m.emit(ctx, cur, session.EventError, eventTitle, gitops.RedactToken(err.Error()))
	}
}
