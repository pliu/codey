// Package agent abstracts the coding agent that implements features and
// addresses feedback. Each implementation drives a CLI (Claude Code, Codex,
// Grok) in a workspace and can resume a prior conversation by id. A Registry
// holds the configured agents and resolves them by name.
package agent

import (
	"context"
	"fmt"
	"sort"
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
}

// Agent runs one turn of a coding agent.
type Agent interface {
	// Name is the stable identifier used in the API and stored on sessions.
	Name() string
	// Run executes one turn in workdir. If resumeID is non-empty the prior
	// conversation is resumed; the returned SessionID is used to resume next
	// time. A failed run may return both a partial Result and an error so callers
	// can retain any output and reported cost. The agent runs unattended (no
	// interactive approvals).
	Run(ctx context.Context, workdir, prompt, resumeID string) (*Result, error)
}

// Registry holds the configured agents and a default.
type Registry struct {
	agents       map[string]Agent
	defaultAgent string
}

// NewRegistry builds a registry. defaultName must be one of the agents' names.
func NewRegistry(defaultName string, agents ...Agent) *Registry {
	m := make(map[string]Agent, len(agents))
	for _, a := range agents {
		m[a.Name()] = a
	}
	return &Registry{agents: m, defaultAgent: defaultName}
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
