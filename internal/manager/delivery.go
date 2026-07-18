package manager

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
)

// startPendingDelivery launches a persisted post-agent continuation. The
// per-session inflight flag prevents a retry from racing another turn, while
// deliberately avoiding the agent gate: pushing and provider API calls do not
// consume coding-agent quota or concurrency.
func (m *Manager) startPendingDelivery(id string) {
	s, ok, err := m.store.Get(id)
	if err != nil || !ok || s.Status != session.StatusWorking || s.PendingDelivery == nil {
		return
	}
	m.inflightMu.Lock()
	if m.inflight[id] {
		m.inflightMu.Unlock()
		return
	}
	m.inflight[id] = true
	m.inflightMu.Unlock()
	go func() {
		defer func() {
			m.inflightMu.Lock()
			delete(m.inflight, id)
			m.inflightMu.Unlock()
		}()
		m.runPendingDeliveryTask(id)
	}()
}

func (m *Manager) runPendingDeliveryTask(id string) {
	ctx := context.Background()
	s, ok, err := m.store.Get(id)
	if err != nil {
		m.failTask(ctx, id, "pending delivery", "Delivery failed", err)
		return
	}
	if !ok || s.PendingDelivery == nil {
		return
	}
	prov, err := m.provider(s)
	if err == nil {
		err = m.deliverPending(ctx, prov, s)
	}
	if err != nil {
		m.failTask(ctx, id, "pending delivery", "Delivery failed", err)
	}
}

func (m *Manager) savePendingDelivery(id, agentSessionID string, pending session.PendingDelivery) error {
	updated, err := m.updateUnlessTerminal(id, func(s *session.Session) {
		s.AgentSessionID = agentSessionID
		s.PendingDelivery = &pending
	})
	if err != nil {
		return err
	}
	if !updated {
		return fmt.Errorf("session %s no longer accepts pending delivery", id)
	}
	return nil
}

func (m *Manager) deliverPending(ctx context.Context, prov hosting.Provider, s session.Session) error {
	pending := s.PendingDelivery
	if pending == nil {
		return nil
	}
	if pending.Push {
		if err := m.pushWithRetry(ctx, prov, s); err != nil {
			return err
		}
		updated, err := m.updateUnlessTerminal(s.ID, func(x *session.Session) {
			if x.PendingDelivery != nil {
				x.PendingDelivery.Push = false
			}
		})
		if err != nil {
			return err
		}
		if !updated {
			return nil
		}
		pending.Push = false
	}

	switch pending.Kind {
	case session.PendingOpenPR:
		return m.deliverOpenPR(ctx, prov, s, *pending)
	case session.PendingComment:
		return m.deliverComment(ctx, prov, s, *pending)
	case session.PendingReview:
		return m.deliverReview(ctx, prov, s, *pending)
	default:
		return fmt.Errorf("unknown pending delivery kind %q", pending.Kind)
	}
}

func (m *Manager) deliverOpenPR(ctx context.Context, prov hosting.Provider, s session.Session, pending session.PendingDelivery) error {
	num, url, err := prov.CreatePR(ctx, s.Owner, s.Repo, pending.Title, pending.Body, s.Branch, s.BaseBranch)
	if err != nil {
		return err
	}
	updated, err := m.updateIfStatus(s.ID, session.StatusWorking, func(x *session.Session) {
		x.PRNumber = num
		x.PRURL = url
		x.Status = session.StatusWatching
		x.LastHeadSHA = pending.HeadSHA
		x.LastCheckedAt = time.Now().UTC()
		x.ConsecutiveErrors = 0
		x.Error = ""
		x.PendingDelivery = nil
	})
	if err != nil {
		return err
	}
	if !updated {
		return nil
	}
	m.releaseWorkspace(s)
	s.PRNumber, s.PRURL = num, url
	if s.IssueNumber != 0 {
		m.emit(ctx, s, session.EventPROpened,
			fmt.Sprintf("Pull request opened for issue #%d: %s/%s #%d", s.IssueNumber, s.Owner, s.Repo, num),
			pending.Title)
		log.Printf("session %s: opened PR %s/%s#%d for issue %s/%s#%d", s.ID, s.Owner, s.Repo, num, s.Owner, s.Repo, s.IssueNumber)
		return nil
	}
	kind := "Pull request opened"
	if s.NewRepo {
		kind = "Design proposal opened"
	}
	m.emit(ctx, s, session.EventPROpened,
		fmt.Sprintf("%s: %s/%s #%d", kind, s.Owner, s.Repo, num), pending.Title)
	log.Printf("session %s: opened PR %s/%s#%d %s", s.ID, s.Owner, s.Repo, num, url)
	return nil
}

func (m *Manager) deliverComment(ctx context.Context, prov hosting.Provider, s session.Session, pending session.PendingDelivery) error {
	target := s.PRNumber
	if target == 0 {
		target = s.IssueNumber
	}
	if err := prov.PostComment(ctx, s.Owner, s.Repo, target, pending.Body); err != nil {
		return err
	}
	updated, err := m.updateIfStatus(s.ID, session.StatusWorking, func(x *session.Session) {
		x.Status = session.StatusWatching
		x.LastCheckedAt = pending.LastCheckedAt
		if pending.LastHeadSHA != "" {
			x.LastHeadSHA = pending.LastHeadSHA
		}
		x.ConsecutiveErrors = 0
		x.Error = ""
		x.PendingDelivery = nil
	})
	if err != nil {
		return err
	}
	if !updated {
		return nil
	}
	m.releaseWorkspace(s)
	if s.PRNumber != 0 {
		m.emit(ctx, s, session.EventReplied,
			fmt.Sprintf("Replied on %s/%s #%d", s.Owner, s.Repo, s.PRNumber), pending.Summary)
		log.Printf("session %s: replied on PR %s/%s#%d", s.ID, s.Owner, s.Repo, s.PRNumber)
	} else {
		m.emit(ctx, s, session.EventReplied,
			fmt.Sprintf("Clarification needed on %s/%s#%d", s.Owner, s.Repo, s.IssueNumber), pending.Summary)
		log.Printf("session %s: asked clarifying questions on issue %s/%s#%d", s.ID, s.Owner, s.Repo, s.IssueNumber)
	}
	return nil
}

func (m *Manager) deliverReview(ctx context.Context, prov hosting.Provider, s session.Session, pending session.PendingDelivery) error {
	marker := reviewMarker(s)
	exists, err := prov.ReviewWithMarkerExists(ctx, s.Owner, s.Repo, s.PRNumber, marker)
	if err != nil {
		return err
	}
	if !exists {
		if err := prov.PostReview(ctx, s.Owner, s.Repo, s.PRNumber, pending.HeadSHA, pending.Review); err != nil {
			return err
		}
	}
	m.completeReviewSession(ctx, s, pending.HeadSHA, "Posted PR review")
	return nil
}
