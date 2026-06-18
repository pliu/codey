// Package store persists sessions so open sessions survive server restarts.
package store

import "github.com/pliu/codey/internal/session"

// Store is the persistence interface for sessions.
type Store interface {
	// List returns all sessions, oldest first.
	List() ([]session.Session, error)
	// Get returns the session with the given ID, and whether it exists.
	Get(id string) (session.Session, bool, error)
	// Put inserts or replaces a session.
	Put(s session.Session) error
	// Update applies fn to the stored session atomically (read-modify-write
	// under a transaction or lock), stamps UpdatedAt, and persists it.
	Update(id string, fn func(*session.Session)) error

	Close() error
}
