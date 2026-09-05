package hosting

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/pliu/codey/internal/session"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestGitHubMatch(t *testing.T) {
	gh := NewGitHub("tok")
	cases := []struct {
		in          string
		owner, repo string
		ok          bool
	}{
		{"pliu/myrepo", "pliu", "myrepo", true},
		{"pliu/myrepo.git", "pliu", "myrepo", true},
		{"https://github.com/pliu/myrepo", "pliu", "myrepo", true},
		{"https://github.com/pliu/myrepo.git", "pliu", "myrepo", true},
		{"https://github.com/pliu/myrepo/", "pliu", "myrepo", true},
		{"git@github.com:pliu/myrepo.git", "pliu", "myrepo", true},
		{"git@github.com:pliu/myrepo", "pliu", "myrepo", true},
		{"https://gitlab.com/pliu/myrepo", "", "", false},
		{"not a url at all", "", "", false},
		{"https://github.com/onlyowner", "", "", false},
	}
	for _, c := range cases {
		owner, repo, ok := gh.Match(c.in)
		if ok != c.ok || owner != c.owner || repo != c.repo {
			t.Errorf("Match(%q) = (%q, %q, %v), want (%q, %q, %v)",
				c.in, owner, repo, ok, c.owner, c.repo, c.ok)
		}
	}
}

// stubProvider overrides just Name/Match; other Provider methods come from
// the embedded nil interface and would panic if called (they aren't).
type stubProvider struct {
	Provider
	name    string
	matchFn func(string) (string, string, bool)
}

func (s stubProvider) Name() string { return s.name }
func (s stubProvider) Match(u string) (string, string, bool) {
	return s.matchFn(u)
}

func TestRegistryResolve(t *testing.T) {
	// First provider claims bare owner/repo (default); second claims a host.
	first := stubProvider{name: "first", matchFn: func(u string) (string, string, bool) {
		if u == "o/r" || u == "https://first.example/o/r" {
			return "o", "r", true
		}
		return "", "", false
	}}
	second := stubProvider{name: "second", matchFn: func(u string) (string, string, bool) {
		if u == "https://second.example/o/r" {
			return "o", "r", true
		}
		return "", "", false
	}}
	reg := NewRegistry(first, second)

	p, owner, repo, err := reg.Resolve("o/r")
	if err != nil || p.Name() != "first" || owner != "o" || repo != "r" {
		t.Fatalf("Resolve bare = (%v, %q, %q, %v)", p, owner, repo, err)
	}
	p, _, _, err = reg.Resolve("https://second.example/o/r")
	if err != nil || p.Name() != "second" {
		t.Fatalf("Resolve second host: %v, %v", p, err)
	}
	if _, _, _, err := reg.Resolve("https://nowhere.example/o/r"); err == nil {
		t.Fatal("Resolve of unknown host should error")
	}
}

func TestRegistryGet(t *testing.T) {
	reg := NewRegistry(stubProvider{name: "github"})
	if p, err := reg.Get("github"); err != nil || p.Name() != "github" {
		t.Fatalf("Get github: %v, %v", p, err)
	}
	if _, err := reg.Get("gitlab"); err == nil {
		t.Fatal("Get of unconfigured provider should error")
	}
}

func TestCreatePRReusesExistingOpenPR(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /repos/o/r/pulls", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprint(w, `{"message":"Validation Failed","errors":[{"message":"A pull request already exists for o:codey/abc."}]}`)
	})
	var listedHead string
	mux.HandleFunc("GET /repos/o/r/pulls", func(w http.ResponseWriter, r *http.Request) {
		listedHead = r.URL.Query().Get("head")
		fmt.Fprint(w, `[{"number":7,"html_url":"https://github.com/o/r/pull/7"}]`)
	})
	c := newTestGitHub(t, mux)

	num, url, err := c.CreatePR(context.Background(), "o", "r", "title", "body", "codey/abc", "main")
	if err != nil {
		t.Fatalf("CreatePR should reuse the existing PR, got error: %v", err)
	}
	if num != 7 || url != "https://github.com/o/r/pull/7" {
		t.Fatalf("CreatePR = (%d, %q), want existing PR 7", num, url)
	}
	if listedHead != "o:codey/abc" {
		t.Fatalf("existing-PR lookup used head %q, want %q", listedHead, "o:codey/abc")
	}
}

func TestCreatePRFailsWhenNoExistingPR(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /repos/o/r/pulls", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprint(w, `{"message":"Validation Failed"}`)
	})
	mux.HandleFunc("GET /repos/o/r/pulls", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[]`)
	})
	c := newTestGitHub(t, mux)

	if _, _, err := c.CreatePR(context.Background(), "o", "r", "title", "body", "codey/abc", "main"); err == nil {
		t.Fatal("CreatePR should fail when creation fails and no open PR exists for the branch")
	}
}

func TestDeleteBranch(t *testing.T) {
	var gotGet, gotDelete bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/o/r/git/ref/heads/codey/abc", func(w http.ResponseWriter, r *http.Request) {
		gotGet = true
		fmt.Fprint(w, `{"ref":"refs/heads/codey/abc"}`)
	})
	mux.HandleFunc("DELETE /repos/o/r/git/refs/heads/codey/abc", func(w http.ResponseWriter, r *http.Request) {
		gotDelete = true
		w.WriteHeader(http.StatusNoContent)
	})
	c := newTestGitHub(t, mux)

	if err := c.DeleteBranch(context.Background(), "o", "r", "codey/abc"); err != nil {
		t.Fatal(err)
	}
	if !gotGet || !gotDelete {
		t.Fatalf("DeleteBranch requests: get=%v delete=%v, want both", gotGet, gotDelete)
	}
}

func TestDeleteBranchIsIdempotentWhenRefIsMissing(t *testing.T) {
	deleteCalled := false
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/o/r/git/ref/heads/codey/gone", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":"Not Found"}`)
	})
	mux.HandleFunc("DELETE /repos/o/r/git/refs/heads/codey/gone", func(w http.ResponseWriter, r *http.Request) {
		deleteCalled = true
		w.WriteHeader(http.StatusNoContent)
	})
	c := newTestGitHub(t, mux)

	if err := c.DeleteBranch(context.Background(), "o", "r", "codey/gone"); err != nil {
		t.Fatal(err)
	}
	if deleteCalled {
		t.Fatal("DeleteBranch should not delete after confirming the ref is already gone")
	}
}

func TestGitHubPRConversationGathersFullHistory(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/o/r/pulls/12", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"number":12,"body":"Closes #7","user":{"login":"alice"}}`)
	})
	var sinceParams []string
	mux.HandleFunc("GET /repos/o/r/issues/12/comments", func(w http.ResponseWriter, r *http.Request) {
		sinceParams = append(sinceParams, r.URL.Query().Get("since"))
		fmt.Fprint(w, `[{"body":"why exponential?","created_at":"2024-01-01T00:00:00Z","user":{"login":"bob"}}]`)
	})
	mux.HandleFunc("GET /repos/o/r/pulls/12/comments", func(w http.ResponseWriter, r *http.Request) {
		sinceParams = append(sinceParams, r.URL.Query().Get("since"))
		fmt.Fprint(w, `[{"body":"cap this","path":"retry.go","line":40,"position":3,"created_at":"2024-01-02T00:00:00Z","user":{"login":"carol"}}]`)
	})
	mux.HandleFunc("GET /repos/o/r/pulls/12/reviews", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"body":"needs a test","state":"CHANGES_REQUESTED","submitted_at":"2024-01-03T00:00:00Z","user":{"login":"dave"}}]`)
	})
	c := newTestGitHub(t, mux)

	conv, err := c.PRConversation(context.Background(), "o", "r", 12)
	if err != nil {
		t.Fatal(err)
	}
	if conv.Body != "Closes #7" || conv.Author != "alice" {
		t.Fatalf("PR description not gathered: %+v", conv)
	}
	if len(conv.Feedback) != 3 {
		t.Fatalf("comment history = %+v, want all three kinds", conv.Feedback)
	}
	if conv.Feedback[0].Author != "bob" || conv.Feedback[2].Author != "dave" {
		t.Fatalf("comment history not oldest first: %+v", conv.Feedback)
	}
	// The full history must be requested without a `since` cutoff.
	for _, since := range sinceParams {
		if since != "" {
			t.Fatalf("full-history request sent since=%q", since)
		}
	}
}

// A review comment GitHub still reports a current line for is anchored to the
// current diff. Once the code changes, line becomes null and only original_line
// remains. The deprecated position field is not useful for this distinction:
// GitHub can omit it on a current comment and preserve it on an outdated one.
func TestGitHubFeedbackMarksOutdatedReviewComments(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/o/r/issues/12/comments", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[]`)
	})
	mux.HandleFunc("GET /repos/o/r/pulls/12/comments", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[
			{"body":"cap this","path":"retry.go","line":40,"original_line":38,"created_at":"2024-01-01T00:00:00Z","user":{"login":"carol"}},
			{"body":"name this","path":"retry.go","original_line":12,"position":1,"original_position":4,"created_at":"2024-01-02T00:00:00Z","user":{"login":"dave"}},
			{"body":"whole file","path":"retry.go","subject_type":"file","position":1,"created_at":"2024-01-03T00:00:00Z","user":{"login":"erin"}}
		]`)
	})
	mux.HandleFunc("GET /repos/o/r/pulls/12/reviews", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[]`)
	})
	c := newTestGitHub(t, mux)

	fb, err := c.ListFeedbackSince(context.Background(), "o", "r", 12, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(fb) != 3 {
		t.Fatalf("feedback = %+v, want all three review comments", fb)
	}
	if fb[0].Outdated || fb[0].Line != 40 {
		t.Fatalf("a comment with a current line should not be outdated: %+v", fb[0])
	}
	if !fb[1].Outdated || fb[1].Line != 12 {
		t.Fatalf("a comment without a current line should be outdated at its original line: %+v", fb[1])
	}
	if fb[2].Outdated || fb[2].Line != 0 {
		t.Fatalf("a file-level comment should not be outdated: %+v", fb[2])
	}
}

func TestGitHubIssueConversation(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/o/r/issues/7", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"number":7,"body":"details","state":"closed","user":{"login":"erin"}}`)
	})
	mux.HandleFunc("GET /repos/o/r/issues/7/comments", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"body":"cap at one minute","created_at":"2024-01-01T00:00:00Z","user":{"login":"frank"}}]`)
	})
	// A number that is really a pull request, and one that doesn't exist.
	mux.HandleFunc("GET /repos/o/r/issues/8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"number":8,"pull_request":{"url":"https://api.github.com/repos/o/r/pulls/8"}}`)
	})
	mux.HandleFunc("GET /repos/o/r/issues/9", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":"Not Found"}`)
	})
	c := newTestGitHub(t, mux)

	conv, ok, err := c.IssueConversation(context.Background(), "o", "r", 7)
	if err != nil || !ok {
		t.Fatalf("IssueConversation(7) = (%+v, %v, %v)", conv, ok, err)
	}
	if conv.Body != "details" || conv.Author != "erin" || conv.State != IssueClosed {
		t.Fatalf("issue not gathered: %+v", conv)
	}
	if len(conv.Comments) != 1 || conv.Comments[0].Body != "cap at one minute" {
		t.Fatalf("issue comments = %+v", conv.Comments)
	}
	if _, ok, err := c.IssueConversation(context.Background(), "o", "r", 8); ok || err != nil {
		t.Fatalf("a pull request must not resolve as an issue: (%v, %v)", ok, err)
	}
	if _, ok, err := c.IssueConversation(context.Background(), "o", "r", 9); ok || err != nil {
		t.Fatalf("a missing issue must be skipped, not an error: (%v, %v)", ok, err)
	}
}

// newTestGitHub returns a GitHub provider pointed at a stub API server.
func newTestGitHub(t *testing.T, mux *http.ServeMux) *GitHub {
	t.Helper()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := NewGitHub("test-token")
	base, err := url.Parse(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	c.gh.BaseURL = base
	return c
}

// TestParsePatchRightLinesSurvivesNoNewlineMarker: "\ No newline at end of
// file" can sit in the middle of a hunk (after the old file's last line, before
// the added lines that replace it). It is an annotation, not the end of the
// hunk, so the lines after it must still be commentable.
func TestParsePatchRightLinesSurvivesNoNewlineMarker(t *testing.T) {
	patch := "@@ -1,3 +1,3 @@\n a\n-b\n\\ No newline at end of file\n+b\n+c\n\\ No newline at end of file\n"
	lines := parsePatchRightLines(patch)
	for _, want := range []int{1, 2, 3} {
		if !lines[want] {
			t.Errorf("right line %d missing from %v", want, lines)
		}
	}
	if len(lines) != 3 {
		t.Errorf("got %d right lines, want 3: %v", len(lines), lines)
	}
}

func TestPostReviewAlwaysSubmitsComment(t *testing.T) {
	mux := http.NewServeMux()
	var event string
	mux.HandleFunc("POST /repos/o/r/pulls/1/reviews", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Event string `json:"event"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		event = req.Event
		fmt.Fprint(w, `{"id":1}`)
	})
	c := newTestGitHub(t, mux)
	if err := c.PostReview(context.Background(), "o", "r", 1, "head", session.Review{Body: "review"}); err != nil {
		t.Fatal(err)
	}
	if event != "COMMENT" {
		t.Fatalf("submitted event=%q", event)
	}
}
