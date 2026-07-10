// Package store persists sessions so open sessions survive server restarts.
package store

import "github.com/pliu/codey/internal/session"

// Store is the persistence interface for sessions.
type Store interface {
	// List returns all sessions, oldest first.
	List() ([]session.Session, error)
	// Get returns the session with the given ID, and whether it exists.
	Get(id string) (session.Session, bool, error)
	// GetByIssue returns the session that claimed an issue, and whether it exists.
	GetByIssue(provider, owner, repo string, issueNumber int) (session.Session, bool, error)
	// Put inserts a new session. It errors if the id (or another unique claim
	// such as issue/review-trigger) is already taken; use Update for changes.
	Put(s session.Session) error
	// Update applies fn to the stored session atomically (read-modify-write
	// under a transaction or lock), stamps UpdatedAt, and persists it.
	Update(id string, fn func(*session.Session)) error
	// GetMeta returns a small persistent metadata value, used for global
	// poller cursors that don't belong to one session.
	GetMeta(key string) (value string, ok bool, err error)
	// PutMeta stores a small persistent metadata value.
	PutMeta(key, value string) error

	Close() error
}
