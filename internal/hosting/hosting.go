// Package hosting abstracts the git hosting provider (GitHub, GitLab,
// Bitbucket, ...). A Registry holds the configured providers and resolves
// repo URLs to the provider that handles them, so sessions on different
// hosts can be watched side by side.
package hosting

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/pliu/codey/internal/session"
)

// ErrNotFound is returned (wrapped) by a Provider when the PR, issue, or
// repository it was asked about no longer exists. The poll loop treats this as
// terminal — there is nothing left to watch — whereas every other polling
// failure is assumed transient and retried. Providers wrap it with %w so
// callers can match it via errors.Is.
var ErrNotFound = errors.New("no longer exists")

// PR states returned by Provider.PRInfo.
const (
	PROpen   = "open"
	PRMerged = "merged"
	PRClosed = "closed"
)

// Provider is one git hosting service authenticated with one credential.
type Provider interface {
	// Name identifies the provider (e.g. "github"). It is persisted on
	// sessions so their PR operations are routed correctly after restarts.
	Name() string
	// Match reports whether this provider handles the given repo URL and
	// extracts owner and repo. Bare "owner/repo" (no host) is claimed by the
	// first registered provider — see Registry.Resolve.
	Match(repoURL string) (owner, repo string, ok bool)
	// CloneURL returns a clone/push URL with credentials embedded.
	CloneURL(owner, repo string) string
	// PlainCloneURL returns the same clone URL without credentials. Workspaces
	// are switched to it before an agent turn so the token never sits in
	// .git/config while the unsandboxed agent runs.
	PlainCloneURL(owner, repo string) string
	// SelfLogin returns the authenticated user's login. It decides whether a
	// new repository is created under the user or an organization
	// (EnsureRepo) and whose activity feed review triggers are read from
	// (ListRecentSelfPRComments). It is not how codey recognizes its own
	// comments: those carry a marker in the body, since humans post through
	// the same account.
	SelfLogin(ctx context.Context) (string, error)
	// EnsureRepo creates the repository if it doesn't exist yet (idempotent).
	EnsureRepo(ctx context.Context, owner, repo string, private bool) error
	// CreatePR opens a pull request. Idempotent: if an open PR for head already
	// exists (e.g. an earlier interrupted delivery created it), that PR is
	// returned instead of an error.
	CreatePR(ctx context.Context, owner, repo, title, body, head, base string) (number int, url string, err error)
	// PRInfo returns the PR's state (PROpen/PRMerged/PRClosed) and its
	// current head commit SHA.
	PRInfo(ctx context.Context, owner, repo string, number int) (state, headSHA string, err error)
	// DeleteBranch removes a repository branch. It is idempotent: a branch
	// that has already been removed is treated as success.
	DeleteBranch(ctx context.Context, owner, repo, branch string) error
	// ListRecentSelfPRComments returns top-level PR conversation comments
	// recently authored by the authenticated user across repositories visible
	// to this credential, oldest first. Backed by the provider's activity/event
	// feed rather than its search index, so results appear within seconds of
	// the comment but only cover the feed's retention window (GitHub: ~300
	// events / 90 days). Callers must deduplicate: the same comment is
	// returned on every call while it remains in the feed.
	ListRecentSelfPRComments(ctx context.Context) ([]session.PRComment, error)
	// PRDiffLines returns final-file line numbers that can receive inline
	// review comments, keyed by path.
	PRDiffLines(ctx context.Context, owner, repo string, number int) (map[string]map[int]bool, error)
	// PRConversation returns the pull request's description, author, and
	// complete comment history (conversation comments, review summaries, and
	// inline review comments), oldest first. Unlike ListFeedbackSince this is
	// the whole discussion, not the part a session hasn't seen yet.
	PRConversation(ctx context.Context, owner, repo string, number int) (session.PRConversation, error)
	// PostReview submits a pull request review.
	PostReview(ctx context.Context, owner, repo string, number int, headSHA string, review session.Review) error
	// ReviewWithMarkerExists reports whether a submitted review body already
	// carries marker.
	ReviewWithMarkerExists(ctx context.Context, owner, repo string, number int, marker string) (bool, error)
	// ListFeedbackSince returns comments and reviews on a PR created strictly
	// after since, oldest first.
	ListFeedbackSince(ctx context.Context, owner, repo string, number int, since time.Time) ([]session.Feedback, error)
	// CompareCommits returns the commits reachable from head but not from
	// base, oldest first.
	CompareCommits(ctx context.Context, owner, repo, base, head string) ([]session.Commit, error)
	// PostComment posts a comment on an issue or PR (same endpoint).
	PostComment(ctx context.Context, owner, repo string, number int, body string) error

	// SearchOpenIssuesByLabel returns open issues (not PRs) carrying the given
	// label across repositories the authenticated account owns or belongs to.
	SearchOpenIssuesByLabel(ctx context.Context, label string) ([]session.Issue, error)
	// IssueState returns "open" or "closed" for an issue.
	IssueState(ctx context.Context, owner, repo string, number int) (string, error)
	// ListIssueCommentsSince returns issue comments created strictly after
	// since, oldest first.
	ListIssueCommentsSince(ctx context.Context, owner, repo string, number int, since time.Time) ([]session.Feedback, error)
	// IssueConversation returns an issue's description and complete comment
	// history, oldest first. ok is false when the number refers to a pull
	// request rather than an issue, so callers resolving references found in
	// text can skip it without treating it as an error.
	IssueConversation(ctx context.Context, owner, repo string, number int) (conv session.IssueConversation, ok bool, err error)
	// RemoveLabel removes a label from an issue. Removing a label that isn't
	// present is not an error.
	RemoveLabel(ctx context.Context, owner, repo string, number int, label string) error
}

// Issue state values returned by IssueState.
const (
	IssueOpen   = "open"
	IssueClosed = "closed"
)

// Registry resolves repo URLs and provider names to configured providers.
type Registry struct {
	providers []Provider
}

func NewRegistry(providers ...Provider) *Registry {
	return &Registry{providers: providers}
}

// Resolve finds the provider that handles repoURL. Providers are tried in
// registration order, so the first one acts as the default for bare
// "owner/repo" inputs.
func (r *Registry) Resolve(repoURL string) (Provider, string, string, error) {
	for _, p := range r.providers {
		if owner, repo, ok := p.Match(repoURL); ok {
			return p, owner, repo, nil
		}
	}
	return nil, "", "", fmt.Errorf("no configured hosting provider recognizes %q", repoURL)
}

// All returns every configured provider (used to scan for labeled issues).
func (r *Registry) All() []Provider { return r.providers }

// Get returns the provider with the given name (as persisted on a session).
func (r *Registry) Get(name string) (Provider, error) {
	for _, p := range r.providers {
		if p.Name() == name {
			return p, nil
		}
	}
	return nil, fmt.Errorf("hosting provider %q not configured", name)
}
