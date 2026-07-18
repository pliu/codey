package hosting

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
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
