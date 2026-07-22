// Package agent abstracts the coding agent that implements features and
// addresses feedback. Each implementation drives a CLI (Claude Code, Codex,
// Grok) in a workspace and can resume a prior conversation by id. A Registry
// holds the configured agents, resolves them by name, and tracks which of
// them are available on this host (their CLI is installed).
package agent

import (
	"context"
	"fmt"
	"log"
	"os/exec"
	"slices"
	"sort"
	"sync"
	"time"
)

// Result is the outcome of one agent turn.
type Result struct {
	// SessionID identifies the agent's conversation, passed back on the next
	// turn to resume with full context.
	SessionID string
	// Result is the agent's final message (used as the PR description or the
	// reply comment).
	Result string
	// CostUSD is the run cost if the agent reports it (0 if it doesn't).
	CostUSD float64
	// ResumeState is opaque agent-specific state to persist alongside
	// SessionID and pass back as resumeState on the next resumed turn. Codex
	// uses it to carry the thread's cumulative token usage so a resumed run is
	// priced on its increment only; agents that don't need it leave it empty.
	ResumeState string
}

// Agent runs one turn of a coding agent.
type Agent interface {
	// Name is the stable identifier used in the API and stored on sessions.
	Name() string
	// Available reports whether the agent can run on this host right now —
	// for the CLI-driven implementations, whether the CLI is on PATH. The
	// Registry probes it periodically to keep the selectable set current.
	Available() bool
	// Run executes one turn in workdir. If resumeID is non-empty the prior
	// conversation is resumed; the returned SessionID is used to resume next
	// time, and resumeState echoes back the previous turn's ResumeState (empty
	// when there is none). A failed run may return both a partial Result and an
	// error so callers can retain any output and reported cost. The agent runs
	// unattended (no interactive approvals).
	Run(ctx context.Context, workdir, prompt, resumeID, resumeState string) (*Result, error)
}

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

// NewRegistry builds a registry. defaultName must be one of the agents' names.
func NewRegistry(defaultName string, agents ...Agent) *Registry {
	m := make(map[string]Agent, len(agents))
	for _, a := range agents {
		m[a.Name()] = a
	}
	r := &Registry{agents: m, defaultAgent: defaultName}
	r.Refresh()
	return r
}

// Refresh re-probes every agent's availability and returns the names of the
// available ones, sorted.
func (r *Registry) Refresh() []string {
	available := make(map[string]bool, len(r.agents))
	for name, a := range r.agents {
		available[name] = a.Available()
	}
	r.mu.Lock()
	r.available = available
	r.mu.Unlock()
	return r.Available()
}

// AutoRefresh re-probes availability every interval in a background
// goroutine — like a config reloader, so installing or removing an agent CLI
// is picked up without a restart — and logs whenever the available set
// changes. It returns a function that stops the loop; the server runs it for
// the life of the process and never calls it.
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

// cliInstalled reports whether the named executable is on PATH; it backs the
// CLI-driven agents' Available methods.
func cliInstalled(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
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
func (r *Registry) Names() []string {
	out := make([]string, 0, len(r.agents))
	for name := range r.agents {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}
