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

	"github.com/pliu/codey/internal/session"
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

func TestBroadcasterAppliesPolicyToAllDestinations(t *testing.T) {
	for _, tc := range []struct {
		name      string
		allEvents bool
		want      int
	}{
		{name: "attention needed", want: 3},
		{name: "all events", allEvents: true, want: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			global := &recorder{}
			srv, bodies, _ := captureServer(t)
			b := NewBroadcaster(global, tc.allEvents)
			for _, ty := range []session.EventType{
				session.EventPROpened, session.EventReplied, session.EventMerged, session.EventClosed, session.EventError,
			} {
				b.Notify(context.Background(), session.Event{Type: ty}, srv.URL)
			}
			if len(global.events) != tc.want || len(*bodies) != tc.want {
				t.Fatalf("delivered global=%d webhook=%d, want %d each", len(global.events), len(*bodies), tc.want)
			}
			if !tc.allEvents {
				for _, e := range global.events {
					if !e.Type.NeedsAttention() {
						t.Fatalf("delivered a non-attention event: %s", e.Type)
					}
				}
			}
		})
	}
}

func TestDiscordPostsContent(t *testing.T) {
	srv, bodies, _ := captureServer(t)
	NewDiscord(srv.URL).Notify(context.Background(), session.Event{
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
	// Links must not unfurl into preview cards.
	if flags, _ := (*bodies)[0]["flags"].(float64); int(flags)&discordSuppressEmbeds == 0 {
		t.Errorf("discord message missing SUPPRESS_EMBEDS flag: %v", (*bodies)[0]["flags"])
	}
}

func TestDiscordLinksIssueWhenNoPR(t *testing.T) {
	srv, bodies, _ := captureServer(t)
	NewDiscord(srv.URL).Notify(context.Background(), session.Event{
		ID: "e2", Type: session.EventReplied, Title: "Clarification needed on o/r#1",
		Message: "codey asked clarifying questions on the issue.", IssueURL: "http://example/issues/1",
	})
	content, _ := (*bodies)[0]["content"].(string)
	if !strings.Contains(content, "http://example/issues/1") {
		t.Errorf("discord content missing issue link: %q", content)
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
	NewWebhook(srv.URL).Notify(context.Background(), session.Event{Type: session.EventError, Title: "x"})
}
