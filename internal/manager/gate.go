package manager

import (
	"sync"
	"time"
)

// gate governs when a single coding agent's sessions may run. Each agent gets
// its own gate (the manager holds a map of them), because both policies it
// enforces are per-agent:
//
//   - A cap on the number of that agent's sessions running at once
//     (maxConcurrent), so the agent's shared token budget isn't split across
//     more sessions than can complete.
//   - A pause: when the agent hits a usage/token limit, all of its sessions are
//     held until the limit is expected to refresh — without blocking sessions
//     on other agents, which have independent budgets.
//
// A task acquires a slot before running and releases it when done.
type gate struct {
	mu            sync.Mutex
	maxConcurrent int       // 0 means unlimited
	running       int       // currently in-flight tasks for this agent
	pausedUntil   time.Time // zero when not paused
}

func newGate(maxConcurrent int) *gate {
	return &gate{maxConcurrent: maxConcurrent}
}

// acquire reserves a concurrency slot for a task. It returns false (reserving
// nothing) when the agent is paused for a usage limit or no slot is free. On
// success the caller must call release when the task finishes.
func (g *gate) acquire() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.pausedUntil.IsZero() {
		if time.Now().Before(g.pausedUntil) {
			return false
		}
		g.pausedUntil = time.Time{} // pause elapsed
	}
	if g.maxConcurrent > 0 && g.running >= g.maxConcurrent {
		return false
	}
	g.running++
	return true
}

// release returns a slot reserved by acquire.
func (g *gate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.running > 0 {
		g.running--
	}
}

// pause holds the agent's sessions until at least the given time. A later reset
// extends an existing pause; an earlier one is ignored.
func (g *gate) pause(until time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if until.After(g.pausedUntil) {
		g.pausedUntil = until
	}
}

// paused reports the active pause, if any.
func (g *gate) paused() (time.Time, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.pausedUntil.IsZero() && time.Now().Before(g.pausedUntil) {
		return g.pausedUntil, true
	}
	return time.Time{}, false
}
