// Package agent abstracts the coding agent that implements features and
// addresses feedback. Each implementation drives a CLI (Claude Code, Codex,
// Grok, opencode, agy) in a workspace and can resume a prior conversation by id. A
// Registry holds the configured agents, resolves them by name, and tracks
// which of them are available on this host (their CLI is installed and logged
// in).
package agent

import "context"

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
	// for the CLI-driven implementations, whether the CLI is on PATH and
	// reports credentials to run with. The Registry probes it periodically to
	// keep the selectable set current. It may spawn a process, so it is called
	// on the Registry's refresh schedule rather than per turn.
	Available() bool
	// Run executes one turn in workdir. If resumeID is non-empty the prior
	// conversation is resumed; the returned SessionID is used to resume next
	// time, and resumeState echoes back the previous turn's ResumeState (empty
	// when there is none).
	//
	// A failed run returns both a Result and an error whenever it knows the
	// conversation id, so callers can retain any output and reported cost and
	// can resume the conversation rather than replaying the turn from nothing.
	// Implementations that can name the conversation before starting it always
	// return a non-nil Result; a nil Result means the turn left nothing to
	// resume from. The agent runs unattended (no interactive approvals).
	Run(ctx context.Context, workdir, prompt, resumeID, resumeState string) (*Result, error)
}
