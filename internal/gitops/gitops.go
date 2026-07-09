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
// automatically. Unknown errors stay retryable to preserve the existing
// behavior for transient provider/network failures.
type PushErrorClass string

const (
	PushErrorRetryable    PushErrorClass = "retryable"
	PushErrorNonRetryable PushErrorClass = "non_retryable"
)

// ClassifyPushError separates transient push failures from authorization or
// policy failures where retrying the same push cannot succeed without user
// action.
func ClassifyPushError(err error) PushErrorClass {
	if err == nil {
		return PushErrorRetryable
	}
	msg := strings.ToLower(err.Error())
	if looksRetryablePushError(msg) {
		return PushErrorRetryable
	}
	if looksNonRetryablePushError(msg) {
		return PushErrorNonRetryable
	}
	return PushErrorRetryable
}

func looksRetryablePushError(msg string) bool {
	for _, pattern := range []string{
		"could not resolve host",
		"failed to connect",
		"connection timed out",
		"operation timed out",
		"network is unreachable",
		"connection reset",
		"connection refused",
		"tls handshake timeout",
		"http 429",
		"http 502",
		"http 503",
		"http 504",
		"the requested url returned error: 429",
		"the requested url returned error: 502",
		"the requested url returned error: 503",
		"the requested url returned error: 504",
	} {
		if strings.Contains(msg, pattern) {
			return true
		}
	}
	return false
}

func looksNonRetryablePushError(msg string) bool {
	if strings.Contains(msg, "personal access token") &&
		strings.Contains(msg, "workflow") &&
		strings.Contains(msg, ".github/workflows") {
		return true
	}
	for _, pattern := range []string{
		"authentication failed",
		"could not read username",
		"permission denied (publickey)",
		"repository not found",
		"write access to repository not granted",
		"the requested url returned error: 401",
		"the requested url returned error: 403",
		"remote: permission to",
		"remote: write access to repository not granted",
	} {
		if strings.Contains(msg, pattern) {
			return true
		}
	}
	return false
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
