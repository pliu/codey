package hosting

import "testing"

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
