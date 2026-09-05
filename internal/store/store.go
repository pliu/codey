// Package store persists sessions so open sessions survive server restarts.
package store

import (
	"errors"

	"github.com/pliu/codey/internal/session"
)

var (
	ErrIDConflict    = errors.New("session id already exists")
	ErrClaimConflict = errors.New("issue or review trigger already claimed")
)

// Store is the persistence interface for sessions.
type Store interface {
	// List returns all sessions, oldest first.
	List() ([]session.Session, error)
	// ListSummaries returns public views with totals, without loading run payloads.
	ListSummaries() ([]session.Summary, error)
	GetSummary(id string) (session.Summary, bool, error)
	ListAgentRunsPage(sessionID string, afterID int64, limit int) (session.AgentRunPage, error)
	// Get returns the session with the given ID, and whether it exists.
	Get(id string) (session.Session, bool, error)
	// GetByIssue returns the session that claimed an issue, and whether it exists.
	GetByIssue(provider, owner, repo string, issueNumber int) (session.Session, bool, error)
	// Put inserts a new session. It errors if the id (or another unique claim
	// such as issue/review-trigger) is already taken, wrapping ErrIDConflict
	// or ErrClaimConflict respectively; use Update for changes.
	Put(s session.Session) error
	// Update applies fn to the stored session atomically (read-modify-write
	// under a transaction or lock), stamps UpdatedAt, and persists it. When fn
	// leaves the session unchanged, nothing is written and UpdatedAt keeps its
	// value.
	Update(id string, fn func(*session.Session)) error
	// RecordAgentRun appends a diagnostic record for an agent invocation.
	RecordAgentRun(run session.AgentRun) error
	// ListAgentRuns returns a session's agent invocations in execution order.
	ListAgentRuns(sessionID string) ([]session.AgentRun, error)

	Close() error
}
