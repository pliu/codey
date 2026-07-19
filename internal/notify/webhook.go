package notify

import (
	"context"
	"log"
	"net/http"
	"net/url"
	"time"

	"github.com/pliu/codey/internal/session"
)

// Webhook POSTs each event as raw JSON (the session.Event shape) to an
// arbitrary URL. Used for the per-session webhook supplied at session-creation
// time; the body is the event as-is, with no per-provider formatting.
type Webhook struct {
	url    string
	client *http.Client
}

var _ Notifier = (*Webhook)(nil)

// webhookClient is shared by all Webhook notifiers: the manager constructs one
// per event for per-session webhooks, and a shared client reuses connections
// instead of building a new pool each time.
var webhookClient = &http.Client{Timeout: 10 * time.Second}

func NewWebhook(rawURL string) *Webhook {
	return &Webhook{url: rawURL, client: webhookClient}
}

func (w *Webhook) Notify(ctx context.Context, e session.Event) {
	if err := postJSON(ctx, w.client, w.url, nil, e); err != nil {
		log.Printf("notify: webhook event %s: %v", e.ID, err)
	}
}

// ValidWebhookURL reports whether rawURL is an acceptable webhook target: a
// well-formed absolute http(s) URL.
func ValidWebhookURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}
