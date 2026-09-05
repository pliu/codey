package gitops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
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
			name: "non-fast-forward: someone else pushed to the branch",
			err: errors.New("git push -u origin codey/abc: exit status 1: To https://github.com/o/r.git\n" +
				" ! [rejected]        codey/abc -> codey/abc (fetch first)\n" +
				"error: failed to push some refs to 'https://github.com/o/r.git'\n" +
				"hint: Updates were rejected because the remote contains work that you do not have locally."),
			want: PushErrorNonRetryable,
		},
		{
			name: "non-fast-forward spelled out",
			err:  errors.New("git push -u origin codey/abc: exit status 1: ! [rejected] codey/abc -> codey/abc (non-fast-forward)"),
			want: PushErrorNonRetryable,
		},
		{
			name: "a declined pre-receive hook is not specific enough to give up on",
			err: errors.New("git push -u origin codey/abc: exit status 1: remote: error: GH013: Repository rule violations found for refs/heads/codey/abc.\n" +
				" ! [remote rejected] codey/abc -> codey/abc (pre-receive hook declined)"),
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
	if _, err := run(context.Background(), "", "init", "--bare", origin); err != nil {
		t.Fatalf("init bare: %v", err)
	}
	if empty, err := RemoteIsEmpty(context.Background(), origin); err != nil || !empty {
		t.Fatalf("RemoteIsEmpty before initialization = %v, %v; want true, nil", empty, err)
	}

	// Clone the empty repo and initialize main (the new-repo bootstrap path).
	ws := filepath.Join(dir, "ws")
	if err := Clone(context.Background(), origin, ws, ""); err != nil {
		t.Fatalf("clone empty: %v", err)
	}
	if RefExists(context.Background(), ws, "origin/main") {
		t.Fatal("origin/main should not exist yet")
	}
	if err := CheckoutB(context.Background(), ws, "main"); err != nil {
		t.Fatalf("checkout -B main on unborn branch: %v", err)
	}
	if err := CommitEmpty(context.Background(), ws, "Initialize repository"); err != nil {
		t.Fatalf("empty commit: %v", err)
	}
	if err := Push(context.Background(), ws, "main"); err != nil {
		t.Fatalf("push main: %v", err)
	}
	if !RefExists(context.Background(), ws, "origin/main") {
		t.Fatal("origin/main should exist after push")
	}
	if empty, err := RemoteIsEmpty(context.Background(), origin); err != nil || empty {
		t.Fatalf("RemoteIsEmpty after initialization = %v, %v; want false, nil", empty, err)
	}

	// Feature branch with a real change (the implement path).
	if err := CreateBranch(context.Background(), ws, "codey/test"); err != nil {
		t.Fatalf("create branch: %v", err)
	}
	if changed, err := HasChanges(context.Background(), ws); err != nil || changed {
		t.Fatalf("HasChanges on clean tree = %v, %v", changed, err)
	}
	if err := os.WriteFile(filepath.Join(ws, "feature.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if changed, _ := HasChanges(context.Background(), ws); !changed {
		t.Fatal("HasChanges should detect the new file")
	}
	if err := CommitAll(context.Background(), ws, "Add feature"); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if changed, _ := HasChanges(context.Background(), ws); changed {
		t.Fatal("tree should be clean after commit")
	}
	ahead, err := AheadCount(context.Background(), ws, "origin/main")
	if err != nil || ahead != 1 {
		t.Fatalf("AheadCount = %d, %v, want 1", ahead, err)
	}
	sha, err := HeadSHA(context.Background(), ws)
	if err != nil || len(sha) != 40 {
		t.Fatalf("HeadSHA = %q, %v", sha, err)
	}
	if err := SetRemote(context.Background(), ws, origin); err != nil {
		t.Fatalf("set remote: %v", err)
	}
	if err := Push(context.Background(), ws, "codey/test"); err != nil {
		t.Fatalf("push branch: %v", err)
	}

	// Verify from a fresh clone of the branch (the work-unit reopen path).
	ws2 := filepath.Join(dir, "ws2")
	if err := Clone(context.Background(), origin, ws2, "codey/test"); err != nil {
		t.Fatalf("clone branch: %v", err)
	}
	if b, _ := CurrentBranch(context.Background(), ws2); b != "codey/test" {
		t.Fatalf("CurrentBranch = %q", b)
	}
	if sha2, _ := HeadSHA(context.Background(), ws2); sha2 != sha {
		t.Fatalf("pushed sha mismatch: %s != %s", sha2, sha)
	}
	if _, err := os.Stat(filepath.Join(ws2, "feature.txt")); err != nil {
		t.Fatalf("feature.txt missing in fresh clone: %v", err)
	}
	if err := Checkout(context.Background(), ws2, "main"); err != nil {
		t.Fatalf("checkout main: %v", err)
	}
}

// rebaseFixture builds a bare origin with a "feature" branch, a codey clone of
// it with one local commit changing file, and a competing commit pushed to
// origin behind codey's back that changes theirFile. It returns the codey
// workspace, which is now one commit ahead of and one behind origin/feature.
func rebaseFixture(t *testing.T, file, theirFile string) (ws string) {
	t.Helper()
	dir := t.TempDir()
	origin := filepath.Join(dir, "origin.git")
	if _, err := run(context.Background(), "", "init", "--bare", origin); err != nil {
		t.Fatal(err)
	}
	seed := filepath.Join(dir, "seed")
	if err := Clone(context.Background(), origin, seed, ""); err != nil {
		t.Fatal(err)
	}
	if err := CheckoutB(context.Background(), seed, "feature"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "shared.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CommitAll(context.Background(), seed, "seed"); err != nil {
		t.Fatal(err)
	}
	if err := Push(context.Background(), seed, "feature"); err != nil {
		t.Fatal(err)
	}

	ws = filepath.Join(dir, "ws")
	if err := Clone(context.Background(), origin, ws, "feature"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, file), []byte("codey\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CommitAll(context.Background(), ws, "codey change"); err != nil {
		t.Fatal(err)
	}

	// Someone else pushes to the branch meanwhile, from the seed clone.
	if err := os.WriteFile(filepath.Join(seed, theirFile), []byte("theirs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := run(context.Background(), seed, "add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := run(context.Background(), seed, "-c", "user.name=Bob", "-c", "user.email=bob@example.com", "commit", "-m", "their change"); err != nil {
		t.Fatal(err)
	}
	if err := Push(context.Background(), seed, "feature"); err != nil {
		t.Fatal(err)
	}
	return ws
}

func TestRebaseOntoMovedBranchCleanly(t *testing.T) {
	ws := rebaseFixture(t, "mine.txt", "theirs.txt")
	err := Push(context.Background(), ws, "feature")
	if !IsNonFastForward(err) || ClassifyPushError(err) != PushErrorNonRetryable {
		t.Fatalf("push onto a moved branch should be a non-fast-forward rejection, got %v", err)
	}
	if err := Fetch(context.Background(), ws); err != nil {
		t.Fatal(err)
	}
	conflicted, err := Rebase(context.Background(), ws, "origin/feature")
	if err != nil || conflicted {
		t.Fatalf("rebase = (conflicted=%v, %v), want clean", conflicted, err)
	}
	if RebaseInProgress(context.Background(), ws) {
		t.Fatal("a clean rebase must not leave the workspace mid-rebase")
	}
	if err := Push(context.Background(), ws, "feature"); err != nil {
		t.Fatalf("push after rebase: %v", err)
	}
	// The rebased commit is still codey's: it is filtered out of external
	// commits by committer name when it comes back off the PR.
	if out, _ := run(context.Background(), ws, "log", "-1", "--format=%cn"); out != CommitterName {
		t.Fatalf("rebased commit committer = %q, want %q", out, CommitterName)
	}
	if ahead, err := AheadCount(context.Background(), ws, "origin/feature"); err != nil || ahead != 0 {
		t.Fatalf("after push, ahead = %d, %v; want 0", ahead, err)
	}
}

func TestRebaseConflictResolveAndContinue(t *testing.T) {
	ws := rebaseFixture(t, "shared.txt", "shared.txt")
	if err := Fetch(context.Background(), ws); err != nil {
		t.Fatal(err)
	}
	conflicted, err := Rebase(context.Background(), ws, "origin/feature")
	if err != nil || !conflicted {
		t.Fatalf("rebase = (conflicted=%v, %v), want a conflict", conflicted, err)
	}
	if !RebaseInProgress(context.Background(), ws) {
		t.Fatal("a conflicted rebase must leave the workspace mid-rebase")
	}
	files, err := ConflictedFiles(context.Background(), ws)
	if err != nil || len(files) != 1 || files[0] != "shared.txt" {
		t.Fatalf("ConflictedFiles = %v, %v; want [shared.txt]", files, err)
	}
	// What the agent would do: replace the markers with the merged result.
	if err := os.WriteFile(filepath.Join(ws, "shared.txt"), []byte("theirs\ncodey\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	conflicted, err = ContinueRebase(context.Background(), ws)
	if err != nil || conflicted {
		t.Fatalf("ContinueRebase = (conflicted=%v, %v), want finished", conflicted, err)
	}
	if RebaseInProgress(context.Background(), ws) {
		t.Fatal("rebase should be finished")
	}
	if err := Push(context.Background(), ws, "feature"); err != nil {
		t.Fatalf("push after resolution: %v", err)
	}
	if out, _ := run(context.Background(), ws, "log", "-1", "--format=%cn %s"); out != CommitterName+" codey change" {
		t.Fatalf("rebased commit = %q", out)
	}
}

func TestRebaseConflictResolvedAsTheirsSkipsEmptyCommit(t *testing.T) {
	ws := rebaseFixture(t, "shared.txt", "shared.txt")
	if err := Fetch(context.Background(), ws); err != nil {
		t.Fatal(err)
	}
	if conflicted, err := Rebase(context.Background(), ws, "origin/feature"); err != nil || !conflicted {
		t.Fatalf("rebase = (conflicted=%v, %v), want a conflict", conflicted, err)
	}
	// Resolving in favor of the incoming change leaves codey's commit empty.
	if err := os.WriteFile(filepath.Join(ws, "shared.txt"), []byte("theirs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if conflicted, err := ContinueRebase(context.Background(), ws); err != nil || conflicted {
		t.Fatalf("ContinueRebase = (conflicted=%v, %v), want finished", conflicted, err)
	}
	if ahead, err := AheadCount(context.Background(), ws, "origin/feature"); err != nil || ahead != 0 {
		t.Fatalf("an emptied commit should be dropped: ahead = %d, %v", ahead, err)
	}
}

func TestAbortRebaseRestoresWorkspace(t *testing.T) {
	ws := rebaseFixture(t, "shared.txt", "shared.txt")
	before, _ := HeadSHA(context.Background(), ws)
	if err := Fetch(context.Background(), ws); err != nil {
		t.Fatal(err)
	}
	if conflicted, err := Rebase(context.Background(), ws, "origin/feature"); err != nil || !conflicted {
		t.Fatalf("rebase = (conflicted=%v, %v), want a conflict", conflicted, err)
	}
	if err := AbortRebase(context.Background(), ws); err != nil {
		t.Fatal(err)
	}
	if after, _ := HeadSHA(context.Background(), ws); after != before || RebaseInProgress(context.Background(), ws) {
		t.Fatalf("abort should restore HEAD %s, got %s (in progress: %v)", before, after, RebaseInProgress(context.Background(), ws))
	}
}

func TestGitCommandHonorsCancellation(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\nsleep 30\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := run(ctx, "", "fetch")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancellation=%v", err)
	}
	if time.Since(started) > 2*time.Second {
		t.Fatal("Git descendants kept the command running after cancellation")
	}
}
