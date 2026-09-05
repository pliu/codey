package manager

import (
	"context"
	"log"

	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
)

// Remote branch cleanup after a session's PR reaches a terminal state: durable
// and bounded, so a provider failure or a restart never leaves the branch
// behind and never reopens the finished session.

const branchCleanupMaxAttempts = 3

// retryBranchCleanup removes codey's remote feature branch and clears the
// durable pending bit. Failures are counted persistently and retried only up
// to branchCleanupMaxAttempts; housekeeping never reopens or fails the
// already-terminal session.
func (m *Manager) retryBranchCleanup(ctx context.Context, prov hosting.Provider, s session.Session) {
	if s.Branch == "" {
		if err := m.clearBranchCleanup(s); err != nil {
			log.Printf("session %s: record empty branch cleanup, will retry: %v", s.ID, err)
		}
		return
	}
	if err := prov.DeleteBranch(ctx, s.Owner, s.Repo, s.Branch); err != nil {
		m.recordBranchCleanupFailure(s, err)
		return
	}
	if err := m.clearBranchCleanup(s); err != nil {
		log.Printf("session %s: record branch cleanup, will retry: %v", s.ID, err)
		return
	}
	log.Printf("session %s: deleted branch %s/%s %q", s.ID, s.Owner, s.Repo, s.Branch)
}

func (m *Manager) clearBranchCleanup(s session.Session) error {
	return m.store.Update(s.ID, func(x *session.Session) {
		if x.Branch == s.Branch {
			x.BranchCleanupPending = false
			x.BranchCleanupAttempts = 0
		}
	})
}

func (m *Manager) recordBranchCleanupFailure(s session.Session, cleanupErr error) {
	attempts := 0
	pending := true
	updated := false
	err := m.store.Update(s.ID, func(x *session.Session) {
		if !x.BranchCleanupPending || x.Branch != s.Branch {
			return
		}
		x.BranchCleanupAttempts++
		attempts = x.BranchCleanupAttempts
		if attempts >= branchCleanupMaxAttempts {
			x.BranchCleanupPending = false
			pending = false
		}
		updated = true
	})
	if err != nil {
		log.Printf("session %s: record failed branch cleanup attempt: %v", s.ID, err)
		return
	}
	if !updated {
		return
	}
	if !pending {
		log.Printf("session %s: delete branch %s/%s %q failed after %d attempts; giving up: %v",
			s.ID, s.Owner, s.Repo, s.Branch, attempts, cleanupErr)
		return
	}
	log.Printf("session %s: delete branch %s/%s %q attempt %d/%d failed, will retry: %v",
		s.ID, s.Owner, s.Repo, s.Branch, attempts, branchCleanupMaxAttempts, cleanupErr)
}
