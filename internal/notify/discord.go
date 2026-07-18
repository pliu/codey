package notify

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/pliu/codey/internal/session"
	"github.com/pliu/codey/internal/textutil"
)

// discordContentLimit is the max length of a Discord webhook message.
const discordContentLimit = 2000

// discordSuppressEmbeds is the SUPPRESS_EMBEDS message flag (1<<2): the PR or
// issue link stays clickable but Discord doesn't unfurl it into a preview
// card, keeping notifications compact.
const discordSuppressEmbeds = 1 << 2

// Discord posts events to a Discord channel via an incoming webhook URL
// (Server Settings → Integrations → Webhooks → New Webhook → Copy URL).
type Discord struct {
	url    string
	client *http.Client
}

var _ Notifier = (*Discord)(nil)

func NewDiscord(webhookURL string) *Discord {
	return &Discord{url: webhookURL, client: &http.Client{Timeout: 10 * time.Second}}
}

func (d *Discord) Notify(ctx context.Context, e session.Event) {
	body := map[string]any{
		"content": textutil.Truncate(formatMessage(e), discordContentLimit),
		"flags":   discordSuppressEmbeds,
	}
	if err := postJSON(ctx, d.client, d.url, nil, body); err != nil {
		log.Printf("notify: discord event %s: %v", e.ID, err)
	}
}
