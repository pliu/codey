package hosting

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/go-github/v68/github"

	"codey.pliu.github.com/internal/session"
)

// GitHub implements Provider against the GitHub REST API.
type GitHub struct {
	gh    *github.Client
	token string

	mu    sync.Mutex
	login string
}

var _ Provider = (*GitHub)(nil)

func NewGitHub(token string) *GitHub {
	return &GitHub{
		gh:    github.NewClient(nil).WithAuthToken(token),
		token: token,
	}
}

func (c *GitHub) Name() string { return "github" }

var githubURLPatterns = []*regexp.Regexp{
	regexp.MustCompile(`^([\w.-]+)/([\w.-]+?)(?:\.git)?$`),                        // bare owner/repo (default-provider claim)
	regexp.MustCompile(`^https?://github\.com/([\w.-]+)/([\w.-]+?)(?:\.git)?/?$`), // https URL
	regexp.MustCompile(`^git@github\.com:([\w.-]+)/([\w.-]+?)(?:\.git)?$`),        // ssh URL
}

func (c *GitHub) Match(repoURL string) (owner, repo string, ok bool) {
	for _, re := range githubURLPatterns {
		if m := re.FindStringSubmatch(repoURL); m != nil {
			return m[1], m[2], true
		}
	}
	return "", "", false
}

// CloneURL returns an HTTPS clone URL with the token embedded, so git
// clone/push work for private repos without extra credential setup.
func (c *GitHub) CloneURL(owner, repo string) string {
	return fmt.Sprintf("https://x-access-token:%s@github.com/%s/%s.git", c.token, owner, repo)
}

// SelfLogin returns (and caches) the login of the authenticated user.
func (c *GitHub) SelfLogin(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.login != "" {
		return c.login, nil
	}
	user, _, err := c.gh.Users.Get(ctx, "")
	if err != nil {
		return "", fmt.Errorf("get authenticated user: %w", err)
	}
	c.login = user.GetLogin()
	return c.login, nil
}

// EnsureRepo creates the repository on GitHub if it doesn't exist yet.
// Idempotent: if the repo already exists and is accessible (e.g. a previous
// attempt was interrupted), it succeeds without changes.
func (c *GitHub) EnsureRepo(ctx context.Context, owner, repo string, private bool) error {
	self, err := c.SelfLogin(ctx)
	if err != nil {
		return err
	}
	org := owner
	if owner == self {
		org = "" // personal repos are created with an empty org
	}
	_, _, err = c.gh.Repositories.Create(ctx, org, &github.Repository{
		Name:    github.Ptr(repo),
		Private: github.Ptr(private),
	})
	if err == nil {
		return nil
	}
	// Creation failed; if the repo already exists and we can reach it, treat
	// it as success so interrupted creations can be retried.
	if _, _, getErr := c.gh.Repositories.Get(ctx, owner, repo); getErr == nil {
		return nil
	}
	return fmt.Errorf("create repo %s/%s: %w", owner, repo, err)
}

func (c *GitHub) CreatePR(ctx context.Context, owner, repo, title, body, head, base string) (int, string, error) {
	pr, _, err := c.gh.PullRequests.Create(ctx, owner, repo, &github.NewPullRequest{
		Title: github.Ptr(title),
		Body:  github.Ptr(body),
		Head:  github.Ptr(head),
		Base:  github.Ptr(base),
	})
	if err != nil {
		return 0, "", fmt.Errorf("create PR: %w", err)
	}
	return pr.GetNumber(), pr.GetHTMLURL(), nil
}

func (c *GitHub) PRInfo(ctx context.Context, owner, repo string, number int) (state, headSHA string, err error) {
	pr, _, err := c.gh.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return "", "", fmt.Errorf("get PR #%d: %w", number, err)
	}
	headSHA = pr.GetHead().GetSHA()
	switch {
	case pr.GetMerged():
		return PRMerged, headSHA, nil
	case pr.GetState() == "closed":
		return PRClosed, headSHA, nil
	default:
		return PROpen, headSHA, nil
	}
}

// ListFeedbackSince gathers issue comments, inline review comments, and review
// bodies on a PR that were created strictly after `since`, sorted oldest first.
func (c *GitHub) ListFeedbackSince(ctx context.Context, owner, repo string, number int, since time.Time) ([]session.Feedback, error) {
	var out []session.Feedback

	// Top-level PR conversation comments (issue comments).
	icOpts := &github.IssueListCommentsOptions{
		Since:       github.Ptr(since),
		ListOptions: github.ListOptions{PerPage: 100},
	}
	for {
		comments, resp, err := c.gh.Issues.ListComments(ctx, owner, repo, number, icOpts)
		if err != nil {
			return nil, fmt.Errorf("list PR comments: %w", err)
		}
		for _, cm := range comments {
			if !cm.GetCreatedAt().Time.After(since) {
				continue
			}
			out = append(out, session.Feedback{
				Kind:      "comment",
				Author:    cm.GetUser().GetLogin(),
				Body:      cm.GetBody(),
				CreatedAt: cm.GetCreatedAt().Time,
			})
		}
		if resp.NextPage == 0 {
			break
		}
		icOpts.Page = resp.NextPage
	}

	// Inline review comments (attached to a diff location).
	rcOpts := &github.PullRequestListCommentsOptions{
		Since:       since,
		ListOptions: github.ListOptions{PerPage: 100},
	}
	for {
		comments, resp, err := c.gh.PullRequests.ListComments(ctx, owner, repo, number, rcOpts)
		if err != nil {
			return nil, fmt.Errorf("list review comments: %w", err)
		}
		for _, cm := range comments {
			if !cm.GetCreatedAt().Time.After(since) {
				continue
			}
			out = append(out, session.Feedback{
				Kind:      "review_comment",
				Author:    cm.GetUser().GetLogin(),
				Body:      cm.GetBody(),
				CreatedAt: cm.GetCreatedAt().Time,
				Path:      cm.GetPath(),
				Line:      cm.GetLine(),
			})
		}
		if resp.NextPage == 0 {
			break
		}
		rcOpts.Page = resp.NextPage
	}

	// Review summaries (the body typed when submitting a review).
	rvOpts := &github.ListOptions{PerPage: 100}
	for {
		reviews, resp, err := c.gh.PullRequests.ListReviews(ctx, owner, repo, number, rvOpts)
		if err != nil {
			return nil, fmt.Errorf("list reviews: %w", err)
		}
		for _, r := range reviews {
			if r.GetBody() == "" || !r.GetSubmittedAt().Time.After(since) {
				continue
			}
			out = append(out, session.Feedback{
				Kind:      "review",
				Author:    r.GetUser().GetLogin(),
				Body:      r.GetBody(),
				CreatedAt: r.GetSubmittedAt().Time,
				State:     r.GetState(),
			})
		}
		if resp.NextPage == 0 {
			break
		}
		rvOpts.Page = resp.NextPage
	}

	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (c *GitHub) CompareCommits(ctx context.Context, owner, repo, base, head string) ([]session.Commit, error) {
	var out []session.Commit
	opts := &github.ListOptions{PerPage: 100}
	for {
		cmp, resp, err := c.gh.Repositories.CompareCommits(ctx, owner, repo, base, head, opts)
		if err != nil {
			return nil, fmt.Errorf("compare %s..%s: %w", short(base), short(head), err)
		}
		for _, rc := range cmp.Commits {
			subject := rc.GetCommit().GetMessage()
			if i := strings.IndexByte(subject, '\n'); i >= 0 {
				subject = subject[:i]
			}
			out = append(out, session.Commit{
				SHA:       rc.GetSHA(),
				Author:    rc.GetCommit().GetAuthor().GetName(),
				Committer: rc.GetCommit().GetCommitter().GetName(),
				Subject:   subject,
			})
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return out, nil
}

func (c *GitHub) PostComment(ctx context.Context, owner, repo string, number int, body string) error {
	_, _, err := c.gh.Issues.CreateComment(ctx, owner, repo, number, &github.IssueComment{
		Body: github.Ptr(body),
	})
	if err != nil {
		return fmt.Errorf("post PR comment: %w", err)
	}
	return nil
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
