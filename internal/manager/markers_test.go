package manager

import (
	"strings"
	"testing"

	"github.com/pliu/codey/internal/session"
)

// Every body codey posts carries a hidden marker for its own bookkeeping and,
// except on a review's inline comments, one visible footer naming the agent
// that wrote it — which is the default agent for a session stored before the
// field existed.
func TestAgentBodiesStampMarkerAndAgent(t *testing.T) {
	m, _ := newTestManager(t, &fakeProvider{})
	review := session.Session{ID: "review-1", Agent: "grok", ReviewTriggerCommentID: 123}
	legacyReview := session.Session{ID: "review-2", ReviewTriggerCommentID: 456}

	for _, tt := range []struct {
		name, got, wantBody, wantMarker, wantFooter string
	}{
		{
			name: "reply", got: m.agentReplyBody(session.Session{Agent: "codex"}, "Done."),
			wantBody: "Done.", wantMarker: commentMarker, wantFooter: "_Reply by `codex`._",
		},
		{
			name: "reply from a legacy session", got: m.agentReplyBody(session.Session{}, "Done."),
			wantBody: "Done.", wantMarker: commentMarker, wantFooter: "_Reply by `claude`._",
		},
		{
			name:     "pull request description",
			got:      m.agentPRBody(session.Session{ID: "abc", Agent: "codex"}, "Implemented the feature.", "Opened by codey session `abc`"),
			wantBody: "Implemented the feature.", wantMarker: commentMarker,
			wantFooter: "_Opened by codey session `abc` via `codex`._",
		},
		{
			name: "review summary", got: m.agentReviewBody(review, "Looks good. "),
			wantBody: "Looks good.", wantMarker: reviewMarker(review), wantFooter: "_Review by `grok`._",
		},
		{
			name: "review summary from a legacy session", got: m.agentReviewBody(legacyReview, "Looks good."),
			wantBody: "Looks good.", wantMarker: reviewMarker(legacyReview), wantFooter: "_Review by `claude`._",
		},
		{
			// The comments hang off a review whose summary already names the
			// agent, so repeating it on every line would bury the review.
			name: "review inline comment", got: m.agentReviewCommentBody(review, "cap this"),
			wantBody: "cap this", wantMarker: reviewMarker(review),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if !strings.Contains(tt.got, tt.wantBody) {
				t.Fatalf("body = %q, want it to contain %q", tt.got, tt.wantBody)
			}
			if !strings.Contains(tt.got, tt.wantMarker) {
				t.Fatalf("body = %q, want it to carry marker %q", tt.got, tt.wantMarker)
			}
			if tt.wantFooter != "" && !strings.Contains(tt.got, tt.wantFooter) {
				t.Fatalf("body = %q, want it to carry footer %q", tt.got, tt.wantFooter)
			}
			if tt.wantFooter == "" && !strings.HasSuffix(tt.got, tt.wantMarker) {
				t.Fatalf("body = %q, want it to end at the marker with no attribution footer", tt.got)
			}
		})
	}
}

// The poller identifies codey's own posts by the marker it stamps them with,
// never by author: it posts through the same account the repository's humans
// use, which may itself be an allowed feedback author.
func TestWithoutCodeyComments(t *testing.T) {
	in := []session.Feedback{
		{Author: "alice", Body: "please fix"},
		{Author: "codey", Body: "done\n\n" + commentMarker},
		{Author: "bob", Body: "also this"},
	}
	got := withoutCodeyComments(in)
	if len(got) != 2 || got[0].Author != "alice" || got[1].Author != "bob" {
		t.Fatalf("withoutCodeyComments = %+v", got)
	}
}

func TestCodeyAuthor(t *testing.T) {
	s := session.Session{ID: "abc123", ReviewTriggerCommentID: 77}
	for _, tt := range []struct {
		name, body, want string
	}{
		{"a human comment", "please cap this", ""},
		{"an unrelated html comment", "a <!-- note --> b", ""},
		{"a session reply", "done\n\n" + commentMarker + "\n_Reply by `claude`._", codeySessionTag},
		{"a review summary", "ok\n\n" + reviewMarker(s) + "\n_Review by `claude`._", codeyReviewTag},
		{"a review's inline comment", "cap this\n\n" + reviewMarker(s), codeyReviewTag},
		// commentMarker is on everything a session posts and never on a review,
		// so it decides when a body somehow carries both.
		{"both markers", "quoted\n\n" + reviewMarker(s) + "\n\n" + commentMarker, codeySessionTag},
		{"an unrecognized codey marker", "hm\n\n<!-- codey future thing -->", codeySessionTag},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := codeyAuthor(tt.body); got != tt.want {
				t.Fatalf("codeyAuthor(%q) = %q, want %q", tt.body, got, tt.want)
			}
		})
	}
}

func TestStripCodeyStamps(t *testing.T) {
	for _, tt := range []struct {
		name, in, want string
	}{
		{"no marker is untouched", "plain body", "plain body"},
		{"unrelated html comment stays", "a <!-- note --> b", "a <!-- note --> b"},
		{"marker-shaped word is not a marker", "<!-- codeyish -->", "<!-- codeyish -->"},
		{"comment marker and its footer", "done\n\n<!-- codey -->\n_Reply by `claude`._", "done\n\n"},
		{"pull request footer", "shipped\n\n<!-- codey -->\n_Opened by codey session `abc` via `codex`._", "shipped\n\n"},
		{"review marker and its footer", "ok\n\n<!-- codey review session: x trigger_comment: 1 -->\n_Review by `claude`._", "ok\n\n"},
		{"review marker without a footer", "ok\n\n<!-- codey review session: x trigger_comment: 1 -->", "ok\n\n"},
		{"carriage returns from the host", "done\r\n\r\n<!-- codey -->\r\n_Reply by `claude`._", "done\r\n\r\n"},
		{"body that is only a marker and footer", "<!-- codey -->\n_Reply by `claude`._", ""},
		// An italic line the author wrote is theirs, not codey's footer: only the
		// one directly after a marker goes.
		{"italics elsewhere stay", "_emphatically_ done\n\n<!-- codey -->\n_Reply by `claude`._", "_emphatically_ done\n\n"},
		{"italics after prose stay", "done\n\n_and tested_", "done\n\n_and tested_"},
		// Only a whole italic line counts as a footer: a line that merely starts
		// with emphasis is the author's prose and is kept.
		{"prose after a marker stays", "done\n\n<!-- codey -->\n_almost_ a footer", "done\n\n_almost_ a footer"},
		{"footer followed by more prose", "done\n\n<!-- codey -->\n_Reply by `claude`._\nps: also fixed the test", "done\n\nps: also fixed the test"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := stripCodeyStamps(tt.in); got != tt.want {
				t.Fatalf("stripCodeyStamps(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
