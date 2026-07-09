// Package notify delivers session events to chat apps (Discord).
// Implementations satisfy Notifier; Multi fans an event out to several, and
// OnlyNeedsAttention filters down to events that require user attention.
package notify

import (
	"context"

	"github.com/pliu/codey/internal/session"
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

// OnlyNeedsAttention wraps a notifier so it only forwards events that mean codey
// is waiting on the user (PR opened / replied / error) — the rest
// (merged/closed) are dropped.
func OnlyNeedsAttention(n Notifier) Notifier {
	return needsAttentionFilter{inner: n}
}

type needsAttentionFilter struct{ inner Notifier }

func (f needsAttentionFilter) Notify(ctx context.Context, e session.Event) {
	if e.Type.NeedsAttention() {
		f.inner.Notify(ctx, e)
	}
}
