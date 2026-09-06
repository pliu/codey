// Package gitops shells out to git for workspace clone/branch/commit/push
// operations, with the GitHub token redacted from all error output.
package gitops

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/pliu/codey/internal/process"
)

// CommitterName is the identity codey commits under; it is also used to
// recognize codey's own commits when new commits appear on a PR branch.
const CommitterName = "Codey"

// tokenRe matches credentials in URL userinfo (https://user:token@host/...),
// covering every hosting provider's token-embedded clone URL format.
var tokenRe = regexp.MustCompile(`(https?://)[^@/\s]+@`)

// RedactToken scrubs embedded credentials from output before it reaches logs
// or API responses (git errors echo the remote URL, which embeds the token).
func RedactToken(s string) string {
	return tokenRe.ReplaceAllString(s, "${1}***@")
}

// PushErrorClass describes whether a failed git push should be retried
// automatically. Anything not explicitly classified as non-retryable stays
// retryable to preserve the existing behavior for transient provider/network
// failures.
type PushErrorClass string

const (
	PushErrorRetryable    PushErrorClass = "retryable"
	PushErrorNonRetryable PushErrorClass = "non_retryable"
)

// nonFastForwardPhrases are how git reports a push the remote refused because
// the branch moved under it — someone else pushed to it — so this history no
// longer applies on top of what is there. Repeating the push cannot get past
// that; rebasing onto the updated branch can (see IsNonFastForward).
var nonFastForwardPhrases = []string{
	"non-fast-forward",
	"fetch first",
	"stale info",
}

// nonRetryablePushPhrases mark rejections that repeating the same push cannot
// get past, because the remote decided on the content of the push rather than
// on the state of the network: "refusing to allow" is a token that lacks the
// scope for what the push touches (e.g. workflow files), and the
// non-fast-forward family is the branch having moved.
//
// "pre-receive hook declined" is deliberately absent: GitHub says it for branch
// protection rules and push rulesets, but so does every self-hosted hook for
// whatever reason it has, including a transient one, so it is not a confirmed
// deterministic rejection.
var nonRetryablePushPhrases = append([]string{"refusing to allow"}, nonFastForwardPhrases...)

// ClassifyPushError identifies known non-retryable provider rejections (see
// nonRetryablePushPhrases); everything else keeps the retry behavior, since an
// unrecognized failure is more likely a network or provider blip than a
// deterministic rejection.
func ClassifyPushError(err error) PushErrorClass {
	if containsAny(err, nonRetryablePushPhrases) {
		return PushErrorNonRetryable
	}
	return PushErrorRetryable
}

// IsNonFastForward reports whether a push failed because the remote branch has
// commits the local one lacks. It is the one non-retryable rejection with a
// remedy short of giving up: rebase onto the updated branch and push again.
func IsNonFastForward(err error) bool {
	return containsAny(err, nonFastForwardPhrases)
}

func containsAny(err error, phrases []string) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, p := range phrases {
		if strings.Contains(msg, p) {
			return true
		}
	}
	return false
}

func run(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	process.SetGroup(cmd)
	cmd.Cancel = func() error { process.Kill(cmd); return nil }
	cmd.WaitDelay = 5 * time.Second
	defer process.Kill(cmd)
	if dir != "" {
		cmd.Dir = dir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("git %s: %w", RedactToken(strings.Join(args, " ")), ctx.Err())
		}
		// Redact the args too: clone/remote URLs embed the token.
		return "", fmt.Errorf("git %s: %v: %s",
			RedactToken(strings.Join(args, " ")), err, RedactToken(strings.TrimSpace(stderr.String())))
	}
	return strings.TrimSpace(stdout.String()), nil
}

func Clone(ctx context.Context, url, dir, branch string) error {
	args := []string{"clone"}
	if branch != "" {
		args = append(args, "--branch", branch)
	}
	args = append(args, url, dir)
	_, err := run(ctx, "", args...)
	return err
}

// PullRequestBranch is the local branch ClonePullRequest checks a pull request
// out as. Prompts name it so a review agent can locate the change instead of
// guessing which ref holds it.
func PullRequestBranch(number int) string {
	return fmt.Sprintf("codey-review-pr-%d", number)
}

// ClonePullRequest clones the repository (all branches, so the pull request's
// base is available as origin/<base> for diffing) and checks the pull request
// head out as PullRequestBranch(number).
func ClonePullRequest(ctx context.Context, url, dir string, number int) error {
	if err := Clone(ctx, url, dir, ""); err != nil {
		return err
	}
	branch := PullRequestBranch(number)
	ref := fmt.Sprintf("pull/%d/head:%s", number, branch)
	if _, err := run(ctx, dir, "fetch", "origin", ref); err != nil {
		return err
	}
	return Checkout(ctx, dir, branch)
}

// RemoteIsEmpty reports whether a remote has no refs and therefore no
// commits. It is used to recognize an issue filed on a repository that exists
// on the hosting provider but has never been initialized.
func RemoteIsEmpty(ctx context.Context, url string) (bool, error) {
	out, err := run(ctx, "", "ls-remote", url)
	if err != nil {
		return false, err
	}
	return out == "", nil
}

func CurrentBranch(ctx context.Context, dir string) (string, error) {
	return run(ctx, dir, "rev-parse", "--abbrev-ref", "HEAD")
}

// RefExists reports whether a ref (e.g. "origin/main") resolves to a commit.
func RefExists(ctx context.Context, dir, ref string) bool {
	_, err := run(ctx, dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	return err == nil
}

// Checkout switches to an existing branch.
func Checkout(ctx context.Context, dir, branch string) error {
	_, err := run(ctx, dir, "checkout", branch)
	return err
}

// CheckoutB creates-or-resets a branch (git checkout -B); also works on the
// unborn branch of a freshly cloned empty repository.
func CheckoutB(ctx context.Context, dir, branch string) error {
	_, err := run(ctx, dir, "checkout", "-B", branch)
	return err
}

// identityArgs prefix a git command with codey's committer identity, so every
// commit codey creates — including one it re-creates by rebasing — carries
// CommitterName and is recognized as its own when it comes back off the PR.
func identityArgs(args ...string) []string {
	return append([]string{
		"-c", "user.name=" + CommitterName,
		"-c", "user.email=codey@users.noreply.github.com",
	}, args...)
}

// CommitEmpty creates a commit with no files, used to initialize the base
// branch of a brand-new repository so a PR can target it.
func CommitEmpty(ctx context.Context, dir, message string) error {
	_, err := run(ctx, dir, identityArgs("commit", "--allow-empty", "-m", message)...)
	return err
}

func CreateBranch(ctx context.Context, dir, name string) error {
	_, err := run(ctx, dir, "checkout", "-b", name)
	return err
}

func HasChanges(ctx context.Context, dir string) (bool, error) {
	out, err := run(ctx, dir, "status", "--porcelain")
	if err != nil {
		return false, err
	}
	return out != "", nil
}

func CommitAll(ctx context.Context, dir, message string) error {
	if _, err := run(ctx, dir, "add", "-A"); err != nil {
		return err
	}
	_, err := run(ctx, dir, identityArgs("commit", "-m", message)...)
	return err
}

// Fetch updates the workspace's view of origin.
func Fetch(ctx context.Context, dir string) error {
	_, err := run(ctx, dir, "fetch", "--prune", "origin")
	return err
}

// Rebase replays the current branch's commits onto ref. conflicted reports a
// rebase that stopped on a conflict, leaving the workspace mid-rebase with
// conflict markers in the files ConflictedFiles names; the caller resolves
// them and calls ContinueRebase, or calls AbortRebase. err is any other
// failure, after which the workspace is not mid-rebase.
func Rebase(ctx context.Context, dir, ref string) (conflicted bool, err error) {
	_, err = run(ctx, dir, identityArgs("rebase", ref)...)
	if err != nil && RebaseInProgress(ctx, dir) {
		return true, nil
	}
	return false, err
}

// RebaseInProgress reports whether the workspace is stopped in the middle of a
// rebase.
func RebaseInProgress(ctx context.Context, dir string) bool {
	for _, state := range []string{"rebase-merge", "rebase-apply"} {
		path, err := run(ctx, dir, "rev-parse", "--git-path", state)
		if err != nil {
			continue
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		if _, err := os.Stat(path); err == nil {
			return true
		}
	}
	return false
}

// ConflictedFiles lists the paths a stopped rebase left unmerged.
func ConflictedFiles(ctx context.Context, dir string) ([]string, error) {
	out, err := run(ctx, dir, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	return strings.Split(out, "\n"), nil
}

// FilesWithConflictMarkers returns which of files still contain conflict
// markers, i.e. were not actually resolved. git itself would happily commit
// them: rebase --continue checks that the paths were staged, not that the
// markers are gone.
func FilesWithConflictMarkers(dir string, files []string) ([]string, error) {
	var out []string
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			if os.IsNotExist(err) {
				continue // resolved by deletion
			}
			return nil, err
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			if strings.HasPrefix(line, "<<<<<<< ") || strings.HasPrefix(line, ">>>>>>> ") {
				out = append(out, f)
				break
			}
		}
	}
	return out, nil
}

// ContinueRebase stages the working tree as the resolution of the conflict a
// rebase stopped on and resumes it. A commit the resolution left with nothing
// to add — the incoming commits already made the same change — is skipped
// rather than failed. conflicted reports that the rebase stopped again on a
// later commit; err is any other failure, after which the rebase is still in
// progress and should be aborted.
func ContinueRebase(ctx context.Context, dir string) (conflicted bool, err error) {
	if _, err := run(ctx, dir, "add", "-A"); err != nil {
		return false, err
	}
	// diff --cached --quiet exits 0 when the index matches HEAD, i.e. the
	// resolution produced an empty commit.
	if _, stagedErr := run(ctx, dir, "diff", "--cached", "--quiet"); stagedErr == nil {
		_, err = run(ctx, dir, identityArgs("rebase", "--skip")...)
	} else {
		// core.editor=true keeps git from opening an editor for the message.
		_, err = run(ctx, dir, identityArgs("-c", "core.editor=true", "rebase", "--continue")...)
	}
	if err != nil && RebaseInProgress(ctx, dir) {
		return true, nil
	}
	return false, err
}

// AbortRebase returns the workspace to the state before a stopped rebase.
func AbortRebase(ctx context.Context, dir string) error {
	_, err := run(ctx, dir, "rebase", "--abort")
	return err
}

func HeadSHA(ctx context.Context, dir string) (string, error) {
	return run(ctx, dir, "rev-parse", "HEAD")
}

func RefSHA(ctx context.Context, dir, ref string) (string, error) {
	return run(ctx, dir, "rev-parse", "--verify", ref+"^{commit}")
}

// DefaultBranch reads the default advertised by origin when freshly cloned.
func DefaultBranch(ctx context.Context, dir string) (string, error) {
	ref, err := run(ctx, dir, "symbolic-ref", "refs/remotes/origin/HEAD")
	return strings.TrimPrefix(ref, "refs/remotes/origin/"), err
}

func IsAncestor(ctx context.Context, dir, ancestor, descendant string) (bool, error) {
	base, err := run(ctx, dir, "merge-base", ancestor, descendant)
	if err != nil {
		return false, err
	}
	sha, err := RefSHA(ctx, dir, ancestor)
	return base == sha, err
}

// Merge preserves the ancestry of concurrent commits when the local branch
// has already been rebased onto the default branch.
func Merge(ctx context.Context, dir, ref string) (bool, error) {
	_, err := run(ctx, dir, identityArgs("merge", "--no-edit", ref)...)
	if err != nil && MergeInProgress(ctx, dir) {
		return true, nil
	}
	return false, err
}

// ConnectRebasedHistory records that the old, leased PR head has already been
// incorporated by the rebase. Its old tree must not be merged back over the
// rewritten tree. This gives the subsequent merge of new remote commits the
// correct base and avoids spurious add/add conflicts for rebased files.
func ConnectRebasedHistory(ctx context.Context, dir, oldHead string) error {
	_, err := run(ctx, dir, identityArgs("merge", "-s", "ours", "--no-edit", oldHead)...)
	return err
}

func MergeInProgress(ctx context.Context, dir string) bool {
	return RefExists(ctx, dir, "MERGE_HEAD")
}

func ContinueMerge(ctx context.Context, dir string) error {
	if _, err := run(ctx, dir, "add", "-A"); err != nil {
		return err
	}
	_, err := run(ctx, dir, identityArgs("commit", "--no-edit")...)
	return err
}

func AbortMerge(ctx context.Context, dir string) error {
	_, err := run(ctx, dir, "merge", "--abort")
	return err
}

// AheadCount returns the number of commits HEAD is ahead of the given ref.
func AheadCount(ctx context.Context, dir, ref string) (int, error) {
	out, err := run(ctx, dir, "rev-list", "--count", ref+"..HEAD")
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(out)
}

// SetRemote refreshes the origin URL; called before every push so workspaces
// keep working if GITHUB_TOKEN is rotated between restarts.
func SetRemote(ctx context.Context, dir, url string) error {
	_, err := run(ctx, dir, "remote", "set-url", "origin", url)
	return err
}

func Push(ctx context.Context, dir, branch string) error {
	_, err := run(ctx, dir, "push", "-u", "origin", branch)
	return err
}

// PushWithLease never derives its expectation from mutable remote-tracking
// refs: even an agent's fetch must not authorize overwriting another push.
func PushWithLease(ctx context.Context, dir, branch, expected string) error {
	_, err := run(ctx, dir, "push", "-u", "--force-with-lease=refs/heads/"+branch+":"+expected,
		"origin", "HEAD:refs/heads/"+branch)
	return err
}
