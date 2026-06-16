package notify

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"time"

	"codey.pliu.github.com/internal/session"
)

const (
	whatsappBodyLimit     = 4096
	defaultWhatsAppAPIVer = "v21.0"
)

// WhatsApp sends events through the WhatsApp Business Cloud API (Meta Graph
// API): POST /{phone_number_id}/messages with a Bearer access token.
//
// Caveat: free-form text messages only reach a recipient inside the 24-hour
// customer-service window (i.e. after they have messaged your number).
// Proactively notifying outside that window requires a pre-approved message
// template, which this text-message sender does not use. For a personal
// notification stream, message your own number to keep the window open.
type WhatsApp struct {
	token         string
	phoneNumberID string // your WhatsApp sender's phone number ID
	recipient     string // E.164 digits without '+', e.g. "15551234567"
	apiVersion    string
	client        *http.Client
}

var _ Notifier = (*WhatsApp)(nil)

func NewWhatsApp(token, phoneNumberID, recipient, apiVersion string) *WhatsApp {
	if apiVersion == "" {
		apiVersion = defaultWhatsAppAPIVer
	}
	return &WhatsApp{
		token:         token,
		phoneNumberID: phoneNumberID,
		recipient:     recipient,
		apiVersion:    apiVersion,
		client:        &http.Client{Timeout: 10 * time.Second},
	}
}

func (w *WhatsApp) Notify(ctx context.Context, e session.Event) {
	url := fmt.Sprintf("https://graph.facebook.com/%s/%s/messages", w.apiVersion, w.phoneNumberID)
	body := map[string]any{
		"messaging_product": "whatsapp",
		"to":                w.recipient,
		"type":              "text",
		"text": map[string]any{
			"body":        truncate(formatMessage(e), whatsappBodyLimit),
			"preview_url": true, // let the PR link unfurl
		},
	}
	headers := map[string]string{"Authorization": "Bearer " + w.token}
	if err := postJSON(ctx, w.client, url, headers, body); err != nil {
		log.Printf("notify: whatsapp event %s: %v", e.ID, err)
	}
}
