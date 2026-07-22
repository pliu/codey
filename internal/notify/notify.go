// Package notify delivers session events to chat apps (Discord) and
// per-session webhooks. Implementations satisfy Notifier, while Broadcaster
// applies the delivery policy and fans events out to the configured targets.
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

// Broadcaster applies notification policy and delivers events to the global
// notifier and the session's optional webhook.
type Broadcaster interface {
	Notify(ctx context.Context, e session.Event, webhookURL string)
}

type broadcaster struct {
	global    Notifier
	allEvents bool
}

// NewBroadcaster returns a broadcaster that, unless allEvents is true, drops
// lifecycle events that do not require user attention for both destinations.
func NewBroadcaster(global Notifier, allEvents bool) Broadcaster {
	if global == nil {
		global = Nop{}
	}
	return &broadcaster{global: global, allEvents: allEvents}
}

func (b *broadcaster) Notify(ctx context.Context, e session.Event, webhookURL string) {
	if !b.allEvents && !e.Type.NeedsAttention() {
		return
	}
	b.global.Notify(ctx, e)
	if webhookURL != "" {
		NewWebhook(webhookURL).Notify(ctx, e)
	}
}
