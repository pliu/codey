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

// runningTask owns cancellation and workspace cleanup until its worker exits.
type runningTask struct {
	cancel  context.CancelFunc
	cleanup bool
}

// launch admits an expected action under the session's inflight lock. It
// revalidates immediately before dispatch, so every task has the same guard.
func (m *Manager) launch(id string, action sessionAction, task func(context.Context, session.Session)) {
	m.inflightMu.Lock()
	if m.ctx.Err() != nil || m.stopping || m.inflight[id] != nil {
		m.inflightMu.Unlock()
		return
	}
	s, ok, err := m.store.Get(id)
	if err != nil || !ok || !action.ready(s) {
		m.inflightMu.Unlock()
		return
	}
	var g *gate
	if action != actionDeliver {
		g = m.sessionGate(s)
	}
	if g != nil && !g.acquire() {
		m.inflightMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(m.ctx)
	running := &runningTask{cancel: cancel}
	m.inflight[id] = running
	m.tasks.Add(1)
	m.inflightMu.Unlock()
	go func() {
		defer m.tasks.Done()
		defer func() {
			cancel()
			if g != nil {
				g.release()
			}
			m.inflightMu.Lock()
			// Keep admission locked until terminal cleanup finishes.
			if running.cleanup {
				m.releaseWorkspace(s)
			}
			delete(m.inflight, id)
			relaunch := m.relaunchFresh[id]
			delete(m.relaunchFresh, id)
			m.inflightMu.Unlock()
			if relaunch {
				m.startFreshSession(id)
			}
		}()
		current, ok, err := m.store.Get(id)
		if err != nil || !ok || !action.ready(current) || ctx.Err() != nil {
			return
		}
		task(ctx, current)
	}()
}

// Shutdown stops admission and cancels owned tasks, then waits for their
// checkpoints and process cleanup before the caller closes persistence.
func (m *Manager) Shutdown(ctx context.Context) error {
	m.inflightMu.Lock()
	m.stopping = true
	m.cancel()
	m.inflightMu.Unlock()
	done := make(chan struct{})
	go func() { m.tasks.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// releaseWhenIdle prevents a close from deleting an active agent's workspace.
func (m *Manager) releaseWhenIdle(s session.Session) {
	m.inflightMu.Lock()
	defer m.inflightMu.Unlock()
	if task := m.inflight[s.ID]; task != nil {
		task.cleanup = true
		task.cancel()
		return
	}
	m.releaseWorkspace(s)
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
	s, ok, getErr := m.store.Get(id)
	if getErr != nil || !ok {
		return
	}
	m.handleTaskError(ctx, s, countFailures, kind, eventTitle, err)
}

func (m *Manager) countTaskFailure(ctx context.Context, id, kind, eventTitle string, err error) {
	if ctx.Err() != nil {
		return
	}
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
