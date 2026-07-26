// Package gitops shells out to git for workspace clone/branch/commit/push
// operations, with the GitHub token redacted from all error output.
package gitops

import (
	"bytes"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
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

// ClassifyPushError identifies known non-retryable provider rejections. For
// now, only errors containing "refusing to allow" are treated as
// non-retryable; everything else keeps the existing retry behavior.
func ClassifyPushError(err error) PushErrorClass {
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "refusing to allow") {
		return PushErrorNonRetryable
	}
	return PushErrorRetryable
}

func run(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		// Redact the args too: clone/remote URLs embed the token.
		return "", fmt.Errorf("git %s: %v: %s",
			RedactToken(strings.Join(args, " ")), err, RedactToken(strings.TrimSpace(stderr.String())))
	}
	return strings.TrimSpace(stdout.String()), nil
}

func Clone(url, dir, branch string) error {
	args := []string{"clone"}
	if branch != "" {
		args = append(args, "--branch", branch)
	}
	args = append(args, url, dir)
	_, err := run("", args...)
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
func ClonePullRequest(url, dir string, number int) error {
	if err := Clone(url, dir, ""); err != nil {
		return err
	}
	branch := PullRequestBranch(number)
	ref := fmt.Sprintf("pull/%d/head:%s", number, branch)
	if _, err := run(dir, "fetch", "origin", ref); err != nil {
		return err
	}
	return Checkout(dir, branch)
}

// RemoteIsEmpty reports whether a remote has no refs and therefore no
// commits. It is used to recognize an issue filed on a repository that exists
// on the hosting provider but has never been initialized.
func RemoteIsEmpty(url string) (bool, error) {
	out, err := run("", "ls-remote", url)
	if err != nil {
		return false, err
	}
	return out == "", nil
}

func CurrentBranch(dir string) (string, error) {
	return run(dir, "rev-parse", "--abbrev-ref", "HEAD")
}

// RefExists reports whether a ref (e.g. "origin/main") resolves to a commit.
func RefExists(dir, ref string) bool {
	_, err := run(dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	return err == nil
}

// Checkout switches to an existing branch.
func Checkout(dir, branch string) error {
	_, err := run(dir, "checkout", branch)
	return err
}

// CheckoutB creates-or-resets a branch (git checkout -B); also works on the
// unborn branch of a freshly cloned empty repository.
func CheckoutB(dir, branch string) error {
	_, err := run(dir, "checkout", "-B", branch)
	return err
}

// CommitEmpty creates a commit with no files, used to initialize the base
// branch of a brand-new repository so a PR can target it.
func CommitEmpty(dir, message string) error {
	_, err := run(dir,
		"-c", "user.name="+CommitterName,
		"-c", "user.email=codey@users.noreply.github.com",
		"commit", "--allow-empty", "-m", message)
	return err
}

func CreateBranch(dir, name string) error {
	_, err := run(dir, "checkout", "-b", name)
	return err
}

func HasChanges(dir string) (bool, error) {
	out, err := run(dir, "status", "--porcelain")
	if err != nil {
		return false, err
	}
	return out != "", nil
}

func CommitAll(dir, message string) error {
	if _, err := run(dir, "add", "-A"); err != nil {
		return err
	}
	_, err := run(dir,
		"-c", "user.name="+CommitterName,
		"-c", "user.email=codey@users.noreply.github.com",
		"commit", "-m", message)
	return err
}

func HeadSHA(dir string) (string, error) {
	return run(dir, "rev-parse", "HEAD")
}

// AheadCount returns the number of commits HEAD is ahead of the given ref.
func AheadCount(dir, ref string) (int, error) {
	out, err := run(dir, "rev-list", "--count", ref+"..HEAD")
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(out)
}

// SetRemote refreshes the origin URL; called before every push so workspaces
// keep working if GITHUB_TOKEN is rotated between restarts.
func SetRemote(dir, url string) error {
	_, err := run(dir, "remote", "set-url", "origin", url)
	return err
}

func Push(dir, branch string) error {
	_, err := run(dir, "push", "-u", "origin", branch)
	return err
}
