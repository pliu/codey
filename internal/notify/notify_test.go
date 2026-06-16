package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"codey.pliu.github.com/internal/session"
)

type recorder struct {
	mu     sync.Mutex
	events []session.Event
}

func (r *recorder) Notify(_ context.Context, e session.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func TestMultiFansOut(t *testing.T) {
	a, b := &recorder{}, &recorder{}
	NewMulti(a, b).Notify(context.Background(), session.Event{ID: "x", Type: session.EventPROpened})
	if len(a.events) != 1 || len(b.events) != 1 {
		t.Fatalf("fan-out: a=%d b=%d", len(a.events), len(b.events))
	}
}

func TestOnlyNeedsReview(t *testing.T) {
	r := &recorder{}
	n := OnlyNeedsReview(r)
	for _, ty := range []session.EventType{
		session.EventPROpened, session.EventReplied, session.EventMerged, session.EventClosed, session.EventError,
	} {
		n.Notify(context.Background(), session.Event{Type: ty})
	}
	if len(r.events) != 2 {
		t.Fatalf("delivered %d, want 2 (pr_opened + replied)", len(r.events))
	}
	for _, e := range r.events {
		if !e.Type.NeedsReview() {
			t.Fatalf("delivered a non-review event: %s", e.Type)
		}
	}
}

// captureServer records the JSON bodies POSTed to it.
func captureServer(t *testing.T) (*httptest.Server, *[]map[string]any, *[]http.Header) {
	t.Helper()
	var (
		mu      sync.Mutex
		bodies  []map[string]any
		headers []http.Header
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		mu.Lock()
		bodies = append(bodies, m)
		headers = append(headers, r.Header.Clone())
		mu.Unlock()
		w.WriteHeader(200)
	}))
	t.Cleanup(srv.Close)
	return srv, &bodies, &headers
}

func TestDiscordPostsContent(t *testing.T) {
	srv, bodies, _ := captureServer(t)
	d := NewDiscord(srv.URL)
	d.Notify(context.Background(), session.Event{
		ID: "e1", Type: session.EventPROpened, Title: "Pull request opened: o/r #1",
		Message: "Add a feature", PRURL: "http://example/pr/1",
	})
	if len(*bodies) != 1 {
		t.Fatalf("discord posted %d times", len(*bodies))
	}
	content, _ := (*bodies)[0]["content"].(string)
	for _, want := range []string{"Pull request opened: o/r #1", "Add a feature", "http://example/pr/1", "📬"} {
		if !strings.Contains(content, want) {
			t.Errorf("discord content missing %q: %q", want, content)
		}
	}
}

func TestDiscordTruncatesLongContent(t *testing.T) {
	srv, bodies, _ := captureServer(t)
	NewDiscord(srv.URL).Notify(context.Background(), session.Event{
		Type: session.EventReplied, Title: strings.Repeat("x", 5000),
	})
	content, _ := (*bodies)[0]["content"].(string)
	if len([]rune(content)) > discordContentLimit {
		t.Fatalf("content not truncated: %d runes", len([]rune(content)))
	}
}

func TestWhatsAppPayloadAndAuth(t *testing.T) {
	srv, bodies, headers := captureServer(t)
	// Point the client at the test server by overriding the base via a custom
	// API version path is not enough; NewWhatsApp builds graph.facebook.com.
	// Instead, construct directly and swap the client's transport.
	w := NewWhatsApp("tok123", "PNID", "15551234567", "")
	// Redirect graph.facebook.com to the test server, keeping the path.
	w.client.Transport = rewriteHost{to: srv.URL, rt: http.DefaultTransport}

	w.Notify(context.Background(), session.Event{
		Type: session.EventReplied, Title: "Replied on o/r #2", Message: "Addressed 1 comment.",
	})

	if len(*bodies) != 1 {
		t.Fatalf("whatsapp posted %d times", len(*bodies))
	}
	body := (*bodies)[0]
	if body["messaging_product"] != "whatsapp" || body["to"] != "15551234567" || body["type"] != "text" {
		t.Fatalf("whatsapp envelope wrong: %v", body)
	}
	text, _ := body["text"].(map[string]any)
	if s, _ := text["body"].(string); !strings.Contains(s, "Replied on o/r #2") {
		t.Fatalf("whatsapp text wrong: %v", text)
	}
	if got := (*headers)[0].Get("Authorization"); got != "Bearer tok123" {
		t.Fatalf("whatsapp auth header = %q", got)
	}
}

func TestWhatsAppDefaultAPIVersion(t *testing.T) {
	if w := NewWhatsApp("t", "p", "r", ""); w.apiVersion != defaultWhatsAppAPIVer {
		t.Fatalf("default api version = %q", w.apiVersion)
	}
	if w := NewWhatsApp("t", "p", "r", "v20.0"); w.apiVersion != "v20.0" {
		t.Fatalf("explicit api version = %q", w.apiVersion)
	}
}

// rewriteHost sends every request to a fixed base URL (the test server),
// preserving the original path so we can assert the Graph API path shape.
type rewriteHost struct {
	to string
	rt http.RoundTripper
}

func (rw rewriteHost) RoundTrip(req *http.Request) (*http.Response, error) {
	u := req.URL
	target := rw.to + u.Path
	r2, err := http.NewRequestWithContext(req.Context(), req.Method, target, req.Body)
	if err != nil {
		return nil, err
	}
	r2.Header = req.Header
	return rw.rt.RoundTrip(r2)
}

func TestWebhookPostsRawEventJSON(t *testing.T) {
	srv, bodies, _ := captureServer(t)
	NewWebhook(srv.URL).Notify(context.Background(), session.Event{
		ID: "ev1", SessionID: "s1", Type: session.EventPROpened,
		Title: "opened", Message: "msg", PRURL: "http://example/pr/1",
	})
	if len(*bodies) != 1 {
		t.Fatalf("webhook posted %d times", len(*bodies))
	}
	b := (*bodies)[0]
	if b["id"] != "ev1" || b["session_id"] != "s1" || b["type"] != "pr_opened" || b["pr_url"] != "http://example/pr/1" {
		t.Fatalf("raw event JSON wrong: %v", b)
	}
}

func TestValidWebhookURL(t *testing.T) {
	for _, ok := range []string{"http://x.com/h", "https://x.com/h", "https://x.com:8443/a/b"} {
		if !ValidWebhookURL(ok) {
			t.Errorf("ValidWebhookURL(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", "ftp://x.com", "not a url", "/relative", "x.com/h"} {
		if ValidWebhookURL(bad) {
			t.Errorf("ValidWebhookURL(%q) = true, want false", bad)
		}
	}
}

func TestDeliveryFailureIsSwallowed(t *testing.T) {
	// A server that always 500s must not panic the notifier.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", 500)
	}))
	defer srv.Close()
	NewDiscord(srv.URL).Notify(context.Background(), session.Event{Type: session.EventError, Title: "x"})
}
