package agent

import (
	"fmt"
	"log"
	"slices"
	"sort"
	"sync"
	"time"
)

// Registry holds the configured agents and a default, and tracks which of
// them are available on this host. Availability is probed at construction and
// re-probed on every Refresh — the server refreshes once a minute, like a
// config reloader, so installing or removing an agent CLI is picked up
// without a restart.
type Registry struct {
	agents       map[string]Agent
	defaultAgent string

	mu        sync.RWMutex
	available map[string]bool
}

// NewRegistry builds a registry. Names must be unique and defaultName must be
// one of them: a registry that silently dropped a colliding agent, or defaulted
// to an agent it does not hold, would fail later as a run-time surprise on some
// session rather than at startup.
func NewRegistry(defaultName string, agents ...Agent) (*Registry, error) {
	m := make(map[string]Agent, len(agents))
	for _, a := range agents {
		name := a.Name()
		if name == "" {
			return nil, fmt.Errorf("agent %T has an empty name", a)
		}
		if _, dup := m[name]; dup {
			return nil, fmt.Errorf("duplicate agent name %q", name)
		}
		m[name] = a
	}
	if _, ok := m[defaultName]; !ok {
		return nil, fmt.Errorf("default agent %q is not configured (configured: %v)", defaultName, sortedNames(m))
	}
	r := &Registry{agents: m, defaultAgent: defaultName}
	r.Refresh()
	return r, nil
}

// Refresh re-probes every agent's availability and returns the names of the
// available ones, sorted. The probes run concurrently: each one spawns the
// agent's CLI to ask whether it is logged in, and they have no reason to queue
// behind each other.
func (r *Registry) Refresh() []string {
	available := make(map[string]bool, len(r.agents))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for name, a := range r.agents {
		wg.Go(func() {
			ok := a.Available()
			mu.Lock()
			defer mu.Unlock()
			available[name] = ok
		})
	}
	wg.Wait()
	r.mu.Lock()
	r.available = available
	r.mu.Unlock()
	return r.Available()
}

// AutoRefresh re-probes availability every interval in a background
// goroutine — like a config reloader, so installing or removing an agent CLI
// is picked up without a restart — and logs whenever the available set
// changes. It returns a function that stops the loop; the server runs it for
// the life of the process and stops it during shutdown.
func (r *Registry) AutoRefresh(interval time.Duration) (stop func()) {
	ticker := time.NewTicker(interval)
	done := make(chan struct{})
	go func() {
		defer ticker.Stop()
		prev := r.Available()
		for {
			select {
			case <-ticker.C:
				cur := r.Refresh()
				if !slices.Equal(cur, prev) {
					log.Printf("agents: available set changed %v -> %v", prev, cur)
					prev = cur
				}
			case <-done:
				return
			}
		}
	}()
	return func() { close(done) }
}

// Available returns the names of the agents available on this host as of the
// last Refresh, sorted.
func (r *Registry) Available() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []string
	for name, ok := range r.available {
		if ok {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// IsAvailable reports whether the named agent was available on this host as
// of the last Refresh.
func (r *Registry) IsAvailable(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.available[name]
}

// Get resolves an agent by name; an empty name yields the default.
func (r *Registry) Get(name string) (Agent, error) {
	if name == "" {
		name = r.defaultAgent
	}
	a, ok := r.agents[name]
	if !ok {
		return nil, fmt.Errorf("unknown agent %q (configured: %v)", name, r.Names())
	}
	return a, nil
}

// Default returns the default agent's name.
func (r *Registry) Default() string { return r.defaultAgent }

// Names returns the configured agent names, sorted.
func (r *Registry) Names() []string { return sortedNames(r.agents) }

func sortedNames(agents map[string]Agent) []string {
	out := make([]string, 0, len(agents))
	for name := range agents {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}
