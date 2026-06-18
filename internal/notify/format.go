package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"codey.pliu.github.com/internal/session"
)

// emoji gives each event type a glanceable prefix in chat.
func emoji(t session.EventType) string {
	switch t {
	case session.EventPROpened:
		return "📬"
	case session.EventReplied:
		return "💬"
	case session.EventMerged:
		return "✅"
	case session.EventClosed:
		return "🚫"
	case session.EventError:
		return "❌"
	default:
		return "🔔"
	}
}

// formatMessage renders an event as a short plain-text chat message.
func formatMessage(e session.Event) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s", emoji(e.Type), e.Title)
	if e.Message != "" {
		fmt.Fprintf(&b, "\n%s", e.Message)
	}
	// Link to the PR once one exists, otherwise to the triggering issue (e.g.
	// when codey replies on an issue with clarifying questions and no PR yet).
	if link := e.PRURL; link != "" {
		fmt.Fprintf(&b, "\n%s", link)
	} else if e.IssueURL != "" {
		fmt.Fprintf(&b, "\n%s", e.IssueURL)
	}
	return b.String()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

// postJSON POSTs body as JSON and returns an error for non-2xx responses,
// including a snippet of the response body to aid debugging.
func postJSON(ctx context.Context, client *http.Client, url string, headers map[string]string, body any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(snippet)))
	}
	return nil
}
