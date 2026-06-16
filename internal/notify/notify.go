// Package notify delivers session events to chat apps (Discord, WhatsApp).
// Implementations satisfy Notifier; Multi fans an event out to several, and
// OnlyNeedsReview filters down to the "ready for review" events.
package notify

import (
	"context"

	"codey.pliu.github.com/internal/session"
)

// Notifier delivers a single event. Implementations must not block for long;
// the manager calls Notify on its work goroutines, and delivery is
// best-effort (failures are logged, not retried).
type Notifier interface {
	Notify(ctx context.Context, e session.Event)
}

// Nop discards events. Used as the default when no channel is configured.
type Nop struct{}

func (Nop) Notify(context.Context, session.Event) {}

// Multi fans an event out to several notifiers in order.
type Multi struct {
	notifiers []Notifier
}

func NewMulti(notifiers ...Notifier) *Multi {
	return &Multi{notifiers: notifiers}
}

func (m *Multi) Notify(ctx context.Context, e session.Event) {
	for _, n := range m.notifiers {
		n.Notify(ctx, e)
	}
}

// OnlyNeedsReview wraps a notifier so it only forwards events that mean the PR
// is waiting on the user (PR opened / replied) — the rest (merged/closed/
// error) are dropped.
func OnlyNeedsReview(n Notifier) Notifier {
	return needsReviewFilter{inner: n}
}

type needsReviewFilter struct{ inner Notifier }

func (f needsReviewFilter) Notify(ctx context.Context, e session.Event) {
	if e.Type.NeedsReview() {
		f.inner.Notify(ctx, e)
	}
}
