package notify

import (
	"context"
	"log"
	"net/http"
	"time"

	"codey.pliu.github.com/internal/session"
)

// discordContentLimit is the max length of a Discord webhook message.
const discordContentLimit = 2000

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
	body := map[string]any{"content": truncate(formatMessage(e), discordContentLimit)}
	if err := postJSON(ctx, d.client, d.url, nil, body); err != nil {
		log.Printf("notify: discord event %s: %v", e.ID, err)
	}
}
