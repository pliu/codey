package manager

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/pliu/codey/internal/gitops"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
	"github.com/pliu/codey/internal/textutil"
)

// startPendingDelivery launches a persisted post-agent continuation. It runs
// ungated (only the inflight dedup applies): pushing and provider API calls do
// not consume coding-agent quota or concurrency.
func (m *Manager) startPendingDelivery(id string) {
	m.launch(id, actionDeliver, m.runPendingDeliveryTask)
}

func (m *Manager) runPendingDeliveryTask(ctx context.Context, s session.Session) {
	id := s.ID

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
		s.PendingAgentRun = nil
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
	if ctx.Err() != nil {
		return ctx.Err()
	}
	pending := s.PendingDelivery
	if pending == nil {
		return nil
	}
	if pending.Push {
		var err error
		if pending.MergeHeadSHA != "" {
			// Recover an integration checkpoint before any push, including a
			// crash between starting a merge and scheduling its conflict turn.
			err = m.integrateLeaseHead(ctx, s, pending)
		}
		if err == nil {
			err = m.pushWithRetry(ctx, prov, s)
		}
		if errors.Is(err, errRebaseAwaitingAgent) {
			return nil
		}
		prReply := pending.Kind == session.PendingComment && s.PRNumber != 0
		var integrationFailure *rebaseFailure
		if err != nil && prReply && !errors.As(err, &integrationFailure) && gitops.IsNonFastForward(err) {
			// Someone pushed to the branch meanwhile: rebase onto their commits
			// and push again. A rebase that conflicts is handed to the agent as
			// a pending run of its own; the delivery is then neither done nor
			// failed, and nothing here may touch the workspace or the pending
			// state, so it reports success and completeRebaseTurn finishes it.
			if pending.LeaseSHA != "" {
				err = m.mergeAndRepush(ctx, prov, s, pending, err)
			} else {
				err = m.rebaseAndRepush(ctx, prov, s, pending, err)
			}
			if errors.Is(err, errRebaseAwaitingAgent) {
				return nil
			}
		}
		if err != nil {
			// A PR reply whose push the remote rejects outright is given up on
			// here, whichever attempt this is — the first, or a retry from the
			// poll loop or startup recovery — so the outcome doesn't depend on
			// when the rejection happened to land. Every other push (opening a
			// PR has nowhere to fall back to) and every retryable failure
			// propagates, leaving the delivery persisted for another attempt.
			if prReply && isNonRetryablePush(err) {
				return m.handleNonRetryablePushError(ctx, s, *pending, err)
			}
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

// finishDelivery consumes a completed delivery: the guarded update applies the
// delivery's cursor/PR fields, flips working → watching, and clears the error
// counters and pending payload; the workspace is then released. It reports
// whether the update applied, so callers only notify for the attempt that
// actually completed the delivery.
func (m *Manager) finishDelivery(s session.Session, apply func(*session.Session)) (bool, error) {
	updated, err := m.updateIfStatus(s.ID, session.StatusWorking, func(x *session.Session) {
		apply(x)
		x.Status = session.StatusWatching
		x.ConsecutiveErrors = 0
		x.Error = ""
		x.PendingDelivery = nil
	})
	if err != nil || !updated {
		return updated, err
	}
	m.releaseWorkspace(s)
	return true, nil
}

func (m *Manager) deliverOpenPR(ctx context.Context, prov hosting.Provider, s session.Session, pending session.PendingDelivery) error {
	num, url, err := prov.CreatePR(ctx, s.Owner, s.Repo, pending.Title, pending.Body, s.Branch, s.BaseBranch)
	if err != nil {
		return err
	}
	updated, err := m.finishDelivery(s, func(x *session.Session) {
		x.PRNumber = num
		x.PRURL = url
		x.LastHeadSHA = pending.HeadSHA
		x.LastCheckedAt = time.Now().UTC()
	})
	if err != nil {
		return err
	}
	if !updated {
		return nil
	}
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
	updated, err := m.finishDelivery(s, func(x *session.Session) {
		x.LastCheckedAt = pending.LastCheckedAt
		if pending.LastHeadSHA != "" {
			x.LastHeadSHA = pending.LastHeadSHA
		}
	})
	if err != nil {
		return err
	}
	if !updated {
		return nil
	}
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
		if pending.Review == nil {
			return fmt.Errorf("session %s: pending review delivery has no review payload", s.ID)
		}
		if err := prov.PostReview(ctx, s.Owner, s.Repo, s.PRNumber, pending.HeadSHA, *pending.Review); err != nil {
			return err
		}
	}
	m.completeReviewSession(ctx, s, pending.HeadSHA, "Posted PR review")
	return nil
}

// Push retry policy: transient failures are retried with exponential backoff,
// capped per attempt by retryablePushMaxElapsed. When that runs out the error
// is returned to the caller, which leaves the pending delivery persisted and
// retries it on a later poll tick — so a long outage (or a rejection
// misclassified as retryable) never wedges the poll loop or pins a concurrency
// slot indefinitely. Variables so tests can shrink them.
var (
	retryablePushInitialBackoff = time.Second
	retryablePushMaxBackoff     = time.Minute
	retryablePushMaxElapsed     = 15 * time.Minute
)

func (m *Manager) pushWithRetry(ctx context.Context, prov hosting.Provider, s session.Session) error {
	backoff := retryablePushInitialBackoff
	deadline := time.Now().Add(retryablePushMaxElapsed)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := m.push(ctx, prov, s)
		if err == nil {
			return nil
		}
		if gitops.ClassifyPushError(err) == gitops.PushErrorNonRetryable {
			return err
		}
		if !time.Now().Add(backoff).Before(deadline) {
			return fmt.Errorf("push retries exhausted after %s: %w", retryablePushMaxElapsed, err)
		}
		log.Printf("session %s: retryable push error, retrying in %s: %v", s.ID, backoff, err)
		if backoff > 0 {
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		backoff = nextPushBackoff(backoff)
	}
}

func nextPushBackoff(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	next := d * 2
	if retryablePushMaxBackoff > 0 && next > retryablePushMaxBackoff {
		return retryablePushMaxBackoff
	}
	return next
}

// handleNonRetryablePushError gives up on a PR reply whose push the remote
// rejected outright: the reply is dropped, the cursors advance past the
// activity it answered (to the remote head that activity was seen at; a
// delivery persisted before that head was recorded leaves the head cursor
// alone), and the session goes back to watching. The rejection is
// surfaced on chat rather than retried, since repeating the same push cannot
// get past it. When the cause was someone else's push to the branch, this is
// reached only after rebasing onto their commits failed (see rebaseAndRepush);
// the next poll then sees their commits as new activity and reviews them in
// the usual way.
func (m *Manager) handleNonRetryablePushError(ctx context.Context, s session.Session, pending session.PendingDelivery, pushErr error) error {
	msg := gitops.RedactToken(pushErr.Error())
	updated, err := m.updateIfStatus(s.ID, session.StatusWorking, func(x *session.Session) {
		x.Status = session.StatusWatching
		x.LastCheckedAt = pending.LastCheckedAt
		if pending.BaseHeadSHA != "" {
			x.LastHeadSHA = pending.BaseHeadSHA
		}
		x.ConsecutiveErrors = 0
		x.Error = msg
		x.PendingAgentRun = nil
		x.PendingDelivery = nil
	})
	if err != nil {
		return err
	}
	m.releaseWorkspace(s)
	if !updated {
		return nil
	}
	m.emit(ctx, s, session.EventError,
		fmt.Sprintf("Push failed on %s/%s #%d", s.Owner, s.Repo, s.PRNumber),
		"Git rejected the push with a non-retryable error:\n\n"+textutil.Truncate(msg, 1500)+
			"\n\nThe reply for this activity was dropped and won't be retried automatically. If the branch moved because someone else pushed, codey tried to rebase onto their commits and could not (details above); it reviews their commits on its next poll. For an authorization or repository policy rejection, fix the cause and comment on the PR to retrigger codey.")
	log.Printf("session %s: non-retryable push rejected on PR %s/%s#%d; advanced cursors and waiting for new activity",
		s.ID, s.Owner, s.Repo, s.PRNumber)
	return nil
}
