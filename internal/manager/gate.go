package manager

import (
	"sync"
	"time"
)

// gate governs when a session task may run. It enforces two policies the
// resource-limit handling needs:
//
//   - A cap on the number of sessions running at once (maxConcurrent), so a
//     shared token budget isn't split across more sessions than can complete.
//   - A per-agent pause: when an agent hits a usage/token limit, every session
//     on that agent is held until the limit is expected to refresh.
//
// A task acquires a slot before running and releases it when done.
type gate struct {
	mu            sync.Mutex
	maxConcurrent int                  // 0 means unlimited
	running       int                  // currently in-flight tasks
	paused        map[string]time.Time // agent name -> resume time
}

func newGate(maxConcurrent int) *gate {
	return &gate{
		maxConcurrent: maxConcurrent,
		paused:        make(map[string]time.Time),
	}
}

// acquire reserves a concurrency slot for a task on the named agent. It returns
// false (reserving nothing) when the agent is paused for a usage limit or no
// slot is free. On success the caller must call release when the task finishes.
func (g *gate) acquire(agent string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if until, ok := g.paused[agent]; ok {
		if time.Now().Before(until) {
			return false
		}
		delete(g.paused, agent) // pause elapsed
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

// pause holds all sessions on agent until at least the given time. A later
// reset extends an existing pause; an earlier one is ignored.
func (g *gate) pause(agent string, until time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if cur, ok := g.paused[agent]; !ok || until.After(cur) {
		g.paused[agent] = until
	}
}

// pausedUntil reports the active pause for an agent, if any.
func (g *gate) pausedUntil(agent string) (time.Time, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	until, ok := g.paused[agent]
	if ok && time.Now().Before(until) {
		return until, true
	}
	return time.Time{}, false
}
