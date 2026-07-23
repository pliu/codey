package gitops

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRedactToken(t *testing.T) {
	cases := []struct{ in, want string }{
		{
			"https://x-access-token:ghp_secret123@github.com/o/r.git",
			"https://***@github.com/o/r.git",
		},
		{
			"https://oauth2:glpat-secret@gitlab.com/o/r.git",
			"https://***@gitlab.com/o/r.git",
		},
		{
			"fatal: Authentication failed for 'https://user:pass@bitbucket.org/o/r.git/'",
			"fatal: Authentication failed for 'https://***@bitbucket.org/o/r.git/'",
		},
		{
			"https://github.com/o/r.git", // no credentials: unchanged
			"https://github.com/o/r.git",
		},
		{
			"git clone https://x-access-token:tok@github.com/o/r.git /tmp/ws: exit status 128",
			"git clone https://***@github.com/o/r.git /tmp/ws: exit status 128",
		},
	}
	for _, c := range cases {
		if got := RedactToken(c.in); got != c.want {
			t.Errorf("RedactToken(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestClassifyPushError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want PushErrorClass
	}{
		{
			name: "workflow scope authorization",
			err: errors.New("git push -u origin codey/abc: exit status 1: To https://github.com/o/r.git\n" +
				" ! [remote rejected] codey/abc -> codey/abc (refusing to allow a Personal Access Token to create or update workflow `.github/workflows/ci.yml` without `workflow` scope)"),
			want: PushErrorNonRetryable,
		},
		{
			name: "authentication failure remains retryable until explicitly classified",
			err:  errors.New("git push -u origin codey/abc: exit status 128: fatal: Authentication failed for 'https://github.com/o/r.git/'"),
			want: PushErrorRetryable,
		},
		{
			name: "write forbidden remains retryable until explicitly classified",
			err:  errors.New("git push -u origin codey/abc: exit status 128: fatal: unable to access 'https://github.com/o/r.git/': The requested URL returned error: 403"),
			want: PushErrorRetryable,
		},
		{
			name: "dns failure",
			err:  errors.New("git push -u origin codey/abc: exit status 128: fatal: unable to access 'https://github.com/o/r.git/': Could not resolve host: github.com"),
			want: PushErrorRetryable,
		},
		{
			name: "provider unavailable",
			err:  errors.New("git push -u origin codey/abc: exit status 128: fatal: unable to access 'https://github.com/o/r.git/': The requested URL returned error: 503"),
			want: PushErrorRetryable,
		},
		{
			name: "unknown preserves retry",
			err:  errors.New("git push -u origin codey/abc: exit status 1: unexpected remote failure"),
			want: PushErrorRetryable,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyPushError(tc.err); got != tc.want {
				t.Fatalf("ClassifyPushError() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestWorkflow exercises the full git surface against a local bare "origin":
// clone empty -> init base -> branch -> commit -> push -> verify from a
// second clone. This mirrors exactly how the manager drives gitops.
func TestWorkflow(t *testing.T) {
	dir := t.TempDir()
	origin := filepath.Join(dir, "origin.git")
	if _, err := run("", "init", "--bare", origin); err != nil {
		t.Fatalf("init bare: %v", err)
	}
	if empty, err := RemoteIsEmpty(origin); err != nil || !empty {
		t.Fatalf("RemoteIsEmpty before initialization = %v, %v; want true, nil", empty, err)
	}

	// Clone the empty repo and initialize main (the new-repo bootstrap path).
	ws := filepath.Join(dir, "ws")
	if err := Clone(origin, ws, ""); err != nil {
		t.Fatalf("clone empty: %v", err)
	}
	if RefExists(ws, "origin/main") {
		t.Fatal("origin/main should not exist yet")
	}
	if err := CheckoutB(ws, "main"); err != nil {
		t.Fatalf("checkout -B main on unborn branch: %v", err)
	}
	if err := CommitEmpty(ws, "Initialize repository"); err != nil {
		t.Fatalf("empty commit: %v", err)
	}
	if err := Push(ws, "main"); err != nil {
		t.Fatalf("push main: %v", err)
	}
	if !RefExists(ws, "origin/main") {
		t.Fatal("origin/main should exist after push")
	}
	if empty, err := RemoteIsEmpty(origin); err != nil || empty {
		t.Fatalf("RemoteIsEmpty after initialization = %v, %v; want false, nil", empty, err)
	}

	// Feature branch with a real change (the implement path).
	if err := CreateBranch(ws, "codey/test"); err != nil {
		t.Fatalf("create branch: %v", err)
	}
	if changed, err := HasChanges(ws); err != nil || changed {
		t.Fatalf("HasChanges on clean tree = %v, %v", changed, err)
	}
	if err := os.WriteFile(filepath.Join(ws, "feature.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if changed, _ := HasChanges(ws); !changed {
		t.Fatal("HasChanges should detect the new file")
	}
	if err := CommitAll(ws, "Add feature"); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if changed, _ := HasChanges(ws); changed {
		t.Fatal("tree should be clean after commit")
	}
	ahead, err := AheadCount(ws, "origin/main")
	if err != nil || ahead != 1 {
		t.Fatalf("AheadCount = %d, %v, want 1", ahead, err)
	}
	sha, err := HeadSHA(ws)
	if err != nil || len(sha) != 40 {
		t.Fatalf("HeadSHA = %q, %v", sha, err)
	}
	if err := SetRemote(ws, origin); err != nil {
		t.Fatalf("set remote: %v", err)
	}
	if err := Push(ws, "codey/test"); err != nil {
		t.Fatalf("push branch: %v", err)
	}

	// Verify from a fresh clone of the branch (the work-unit reopen path).
	ws2 := filepath.Join(dir, "ws2")
	if err := Clone(origin, ws2, "codey/test"); err != nil {
		t.Fatalf("clone branch: %v", err)
	}
	if b, _ := CurrentBranch(ws2); b != "codey/test" {
		t.Fatalf("CurrentBranch = %q", b)
	}
	if sha2, _ := HeadSHA(ws2); sha2 != sha {
		t.Fatalf("pushed sha mismatch: %s != %s", sha2, sha)
	}
	if _, err := os.Stat(filepath.Join(ws2, "feature.txt")); err != nil {
		t.Fatalf("feature.txt missing in fresh clone: %v", err)
	}
	if err := Checkout(ws2, "main"); err != nil {
		t.Fatalf("checkout main: %v", err)
	}
}
