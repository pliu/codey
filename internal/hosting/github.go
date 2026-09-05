package hosting

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/go-github/v68/github"

	"github.com/pliu/codey/internal/session"
	"github.com/pliu/codey/internal/textutil"
)

// errStopPaginate can be returned by a paginate callback to stop before the
// last page; paginate reports it as success.
var errStopPaginate = errors.New("stop pagination")

// paginate fetches every page of a GitHub list endpoint. It calls fetch with
// the page to request (0 first, i.e. the API default) until the response
// reports no next page, fetch returns errStopPaginate (success), or fetch
// returns any other error (returned as-is).
func paginate(fetch func(page int) (*github.Response, error)) error {
	for page := 0; ; {
		resp, err := fetch(page)
		if errors.Is(err, errStopPaginate) {
			return nil
		}
		if err != nil {
			return err
		}
		if resp.NextPage == 0 {
			return nil
		}
		page = resp.NextPage
	}
}

// isNotFound reports whether err is a GitHub 404, i.e. the resource (PR, issue,
// or repo) doesn't exist or is no longer accessible to this token.
func isNotFound(err error) bool {
	var ge *github.ErrorResponse
	return errors.As(err, &ge) && ge.Response != nil && ge.Response.StatusCode == http.StatusNotFound
}

// GitHub implements Provider against the GitHub REST API.
type GitHub struct {
	gh    *github.Client
	token string

	mu    sync.Mutex
	login string
	scope string // cached `user:/org:` qualifier for issue search
}

var _ Provider = (*GitHub)(nil)

func NewGitHub(token string) *GitHub {
	return &GitHub{
		gh:    github.NewClient(&http.Client{Timeout: 30 * time.Second}).WithAuthToken(token),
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

// PlainCloneURL returns the HTTPS clone URL without the token, for workspaces
// while an agent turn runs (pushes re-embed the token via CloneURL).
func (c *GitHub) PlainCloneURL(owner, repo string) string {
	return fmt.Sprintf("https://github.com/%s/%s.git", owner, repo)
}

// SelfLogin returns (and caches) the login of the authenticated user. It
// decides whether a new repository is created under the user or an
// organization (EnsureRepo) and whose activity feed review triggers are read
// from (ListRecentSelfPRComments). It is not how codey recognizes its own
// comments — those carry a marker in the body, since humans post through the
// same account — which is why it is not part of the Provider interface.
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
	if err == nil {
		return pr.GetNumber(), pr.GetHTMLURL(), nil
	}
	// Creation failed; a previous interrupted attempt (e.g. a crash between
	// creating the PR and recording it) may have already opened a PR for this
	// head branch. Reuse it so the delivery is idempotent.
	existing, _, listErr := c.gh.PullRequests.List(ctx, owner, repo, &github.PullRequestListOptions{
		State:       "open",
		Head:        owner + ":" + head,
		ListOptions: github.ListOptions{PerPage: 1},
	})
	if listErr == nil && len(existing) > 0 {
		return existing[0].GetNumber(), existing[0].GetHTMLURL(), nil
	}
	return 0, "", fmt.Errorf("create PR: %w", err)
}

func (c *GitHub) PRInfo(ctx context.Context, owner, repo string, number int) (state, headSHA string, err error) {
	pr, _, err := c.gh.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		if isNotFound(err) {
			return "", "", fmt.Errorf("get PR #%d: %w: %v", number, ErrNotFound, err)
		}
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

func (c *GitHub) DeleteBranch(ctx context.Context, owner, repo, branch string) error {
	ref := "heads/" + strings.TrimPrefix(branch, "refs/heads/")
	// Check first so cleanup is idempotent. GitHub may report a missing ref as
	// 422 from DeleteRef rather than 404, which is indistinguishable there
	// from other validation failures.
	if _, _, err := c.gh.Git.GetRef(ctx, owner, repo, ref); err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("get branch %q: %w", branch, err)
	}
	if _, err := c.gh.Git.DeleteRef(ctx, owner, repo, ref); err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("delete branch %q: %w", branch, err)
	}
	return nil
}

// ListRecentSelfPRComments reads the authenticated user's activity feed
// (GET /users/{login}/events) instead of the search index: the feed reflects
// comments within seconds, whereas search indexing can lag by hours or drop
// items entirely. The feed includes private-repo events only for the
// authenticated user's own feed, and retains at most ~300 events over 90 days.
func (c *GitHub) ListRecentSelfPRComments(ctx context.Context) ([]session.PRComment, error) {
	self, err := c.SelfLogin(ctx)
	if err != nil {
		return nil, err
	}
	var out []session.PRComment
	opts := &github.ListOptions{PerPage: 100}
	err = paginate(func(page int) (*github.Response, error) {
		opts.Page = page
		events, resp, err := c.gh.Activity.ListEventsPerformedByUser(ctx, self, false, opts)
		if err != nil {
			return nil, fmt.Errorf("list events for %s: %w", self, err)
		}
		for _, ev := range events {
			if ev.GetType() != "IssueCommentEvent" {
				continue
			}
			payload, err := ev.ParsePayload()
			if err != nil {
				continue
			}
			ice, ok := payload.(*github.IssueCommentEvent)
			if !ok || ice.GetAction() != "created" {
				continue
			}
			iss := ice.GetIssue()
			if !iss.IsPullRequest() {
				continue
			}
			cm := ice.GetComment()
			owner, repo, ok := strings.Cut(ev.GetRepo().GetName(), "/")
			if !ok {
				continue
			}
			out = append(out, session.PRComment{
				PR: session.PullRequest{
					Owner:   owner,
					Repo:    repo,
					Number:  iss.GetNumber(),
					Title:   iss.GetTitle(),
					Body:    iss.GetBody(),
					HTMLURL: iss.GetHTMLURL(),
				},
				Comment: session.Comment{
					ID:        cm.GetID(),
					Author:    cm.GetUser().GetLogin(),
					Body:      cm.GetBody(),
					CreatedAt: cm.GetCreatedAt().Time,
				},
			})
		}
		return resp, nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Comment.CreatedAt.Before(out[j].Comment.CreatedAt) })
	return out, nil
}

func (c *GitHub) PRDiffLines(ctx context.Context, owner, repo string, number int) (map[string]map[int]bool, error) {
	out := map[string]map[int]bool{}
	opts := &github.ListOptions{PerPage: 100}
	err := paginate(func(page int) (*github.Response, error) {
		opts.Page = page
		files, resp, err := c.gh.PullRequests.ListFiles(ctx, owner, repo, number, opts)
		if err != nil {
			return nil, fmt.Errorf("list PR files: %w", err)
		}
		for _, f := range files {
			path := f.GetFilename()
			if path == "" {
				continue
			}
			lines := parsePatchRightLines(f.GetPatch())
			if len(lines) > 0 {
				out[path] = lines
			}
		}
		return resp, nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (c *GitHub) PostReview(ctx context.Context, owner, repo string, number int, headSHA string, review session.Review) error {
	// Always submit as COMMENT so codey never approves or requests changes.
	req := &github.PullRequestReviewRequest{
		CommitID: github.Ptr(headSHA),
		Body:     github.Ptr(review.Body),
		Event:    github.Ptr("COMMENT"),
	}
	for _, cm := range review.Comments {
		req.Comments = append(req.Comments, &github.DraftReviewComment{
			Path: github.Ptr(cm.Path),
			Line: github.Ptr(cm.Line),
			Side: github.Ptr(cm.Side),
			Body: github.Ptr(cm.Body),
		})
	}
	if _, _, err := c.gh.PullRequests.CreateReview(ctx, owner, repo, number, req); err != nil {
		return fmt.Errorf("post PR review: %w", err)
	}
	return nil
}

func (c *GitHub) ReviewWithMarkerExists(ctx context.Context, owner, repo string, number int, marker string) (bool, error) {
	found := false
	opts := &github.ListOptions{PerPage: 100}
	err := paginate(func(page int) (*github.Response, error) {
		opts.Page = page
		reviews, resp, err := c.gh.PullRequests.ListReviews(ctx, owner, repo, number, opts)
		if err != nil {
			return nil, fmt.Errorf("list PR reviews: %w", err)
		}
		for _, r := range reviews {
			if strings.Contains(r.GetBody(), marker) {
				found = true
				return nil, errStopPaginate
			}
		}
		return resp, nil
	})
	if err != nil {
		return false, err
	}
	return found, nil
}

// listIssueComments returns the top-level conversation (issue) comments on an
// issue or PR created strictly after since, in API order. Shared by PR
// feedback and issue-answer polling. A zero since asks for the full history
// and is left off the request rather than sent as year 1.
func (c *GitHub) listIssueComments(ctx context.Context, owner, repo string, number int, since time.Time) ([]session.Feedback, error) {
	var out []session.Feedback
	opts := &github.IssueListCommentsOptions{
		ListOptions: github.ListOptions{PerPage: 100},
	}
	if !since.IsZero() {
		opts.Since = github.Ptr(since)
	}
	err := paginate(func(page int) (*github.Response, error) {
		opts.Page = page
		comments, resp, err := c.gh.Issues.ListComments(ctx, owner, repo, number, opts)
		if err != nil {
			return nil, fmt.Errorf("list comments: %w", err)
		}
		for _, cm := range comments {
			if !cm.GetCreatedAt().Time.After(since) {
				continue
			}
			out = append(out, session.Feedback{
				Kind:      session.KindComment,
				Author:    cm.GetUser().GetLogin(),
				Body:      cm.GetBody(),
				CreatedAt: cm.GetCreatedAt().Time,
			})
		}
		return resp, nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListFeedbackSince gathers issue comments, inline review comments, and review
// bodies on a PR that were created strictly after `since`, sorted oldest first.
func (c *GitHub) ListFeedbackSince(ctx context.Context, owner, repo string, number int, since time.Time) ([]session.Feedback, error) {
	// Top-level PR conversation comments (issue comments).
	out, err := c.listIssueComments(ctx, owner, repo, number, since)
	if err != nil {
		return nil, err
	}

	// Inline review comments (attached to a diff location).
	rcOpts := &github.PullRequestListCommentsOptions{
		Since:       since,
		ListOptions: github.ListOptions{PerPage: 100},
	}
	err = paginate(func(page int) (*github.Response, error) {
		rcOpts.Page = page
		comments, resp, err := c.gh.PullRequests.ListComments(ctx, owner, repo, number, rcOpts)
		if err != nil {
			return nil, fmt.Errorf("list review comments: %w", err)
		}
		for _, cm := range comments {
			if !cm.GetCreatedAt().Time.After(since) {
				continue
			}
			// GitHub clears a review comment's current line once the hunk it
			// was anchored to is no longer part of the PR diff, i.e. the code
			// it was written about has changed since. The deprecated position
			// field is not a reliable signal: GitHub may preserve it even when
			// line is null. Fall back to the original line so an outdated
			// comment still says where it was aimed.
			line := cm.GetLine()
			if line == 0 {
				line = cm.GetOriginalLine()
			}
			out = append(out, session.Feedback{
				Kind:      session.KindReviewComment,
				Author:    cm.GetUser().GetLogin(),
				Body:      cm.GetBody(),
				CreatedAt: cm.GetCreatedAt().Time,
				Path:      cm.GetPath(),
				Line:      line,
				// A file-level comment has neither line, so require an
				// original line before calling a missing current line stale.
				Outdated: cm.Line == nil && cm.OriginalLine != nil,
			})
		}
		return resp, nil
	})
	if err != nil {
		return nil, err
	}

	// Review summaries (the body typed when submitting a review).
	rvOpts := &github.ListOptions{PerPage: 100}
	err = paginate(func(page int) (*github.Response, error) {
		rvOpts.Page = page
		reviews, resp, err := c.gh.PullRequests.ListReviews(ctx, owner, repo, number, rvOpts)
		if err != nil {
			return nil, fmt.Errorf("list reviews: %w", err)
		}
		for _, r := range reviews {
			if r.GetBody() == "" || !r.GetSubmittedAt().Time.After(since) {
				continue
			}
			out = append(out, session.Feedback{
				Kind:      session.KindReview,
				Author:    r.GetUser().GetLogin(),
				Body:      r.GetBody(),
				CreatedAt: r.GetSubmittedAt().Time,
				State:     r.GetState(),
			})
		}
		return resp, nil
	})
	if err != nil {
		return nil, err
	}

	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// PRConversation gathers the pull request's description and its whole comment
// history by asking ListFeedbackSince for everything (zero since).
func (c *GitHub) PRConversation(ctx context.Context, owner, repo string, number int) (session.PRConversation, error) {
	pr, _, err := c.gh.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		if isNotFound(err) {
			return session.PRConversation{}, fmt.Errorf("get PR #%d: %w: %v", number, ErrNotFound, err)
		}
		return session.PRConversation{}, fmt.Errorf("get PR #%d: %w", number, err)
	}
	feedback, err := c.ListFeedbackSince(ctx, owner, repo, number, time.Time{})
	if err != nil {
		return session.PRConversation{}, err
	}
	return session.PRConversation{
		Title:    pr.GetTitle(),
		Body:     pr.GetBody(),
		Author:   pr.GetUser().GetLogin(),
		BaseRef:  pr.GetBase().GetRef(),
		Feedback: feedback,
	}, nil
}

func (c *GitHub) CompareCommits(ctx context.Context, owner, repo, base, head string) ([]session.Commit, error) {
	var out []session.Commit
	opts := &github.ListOptions{PerPage: 100}
	err := paginate(func(page int) (*github.Response, error) {
		opts.Page = page
		cmp, resp, err := c.gh.Repositories.CompareCommits(ctx, owner, repo, base, head, opts)
		if err != nil {
			return nil, fmt.Errorf("compare %s..%s: %w", textutil.ShortSHA(base), textutil.ShortSHA(head), err)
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
		return resp, nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SearchOpenIssuesByLabel finds open issues (not PRs) labeled `label` in
// repositories the authenticated account owns or belongs to (scoped via
// `user:`/`org:` qualifiers so the search doesn't match unrelated repos).
func (c *GitHub) SearchOpenIssuesByLabel(ctx context.Context, label string) ([]session.Issue, error) {
	scope, err := c.searchScope(ctx)
	if err != nil {
		return nil, err
	}
	q := fmt.Sprintf(`is:issue is:open label:%q %s`, label, scope)

	var out []session.Issue
	opts := &github.SearchOptions{ListOptions: github.ListOptions{PerPage: 100}}
	err = paginate(func(page int) (*github.Response, error) {
		opts.Page = page
		res, resp, err := c.gh.Search.Issues(ctx, q, opts)
		if err != nil {
			return nil, fmt.Errorf("search issues: %w", err)
		}
		for _, iss := range res.Issues {
			if iss.IsPullRequest() {
				continue
			}
			owner, repo := ownerRepoFromURL(iss.GetRepositoryURL())
			if owner == "" {
				continue
			}
			out = append(out, session.Issue{
				Owner:   owner,
				Repo:    repo,
				Number:  iss.GetNumber(),
				Title:   iss.GetTitle(),
				Body:    iss.GetBody(),
				HTMLURL: iss.GetHTMLURL(),
			})
		}
		return resp, nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// searchScope builds (and caches) the `user:/org:` qualifier list limiting
// issue search to the authenticated account's own and organization repos.
func (c *GitHub) searchScope(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.scope != "" {
		return c.scope, nil
	}
	user, _, err := c.gh.Users.Get(ctx, "")
	if err != nil {
		return "", fmt.Errorf("get authenticated user: %w", err)
	}
	parts := []string{"user:" + user.GetLogin()}
	orgs, _, err := c.gh.Organizations.List(ctx, "", &github.ListOptions{PerPage: 100})
	if err == nil {
		for _, o := range orgs {
			parts = append(parts, "org:"+o.GetLogin())
		}
	}
	c.scope = strings.Join(parts, " ")
	return c.scope, nil
}

func ownerRepoFromURL(repoURL string) (owner, repo string) {
	// repoURL looks like https://api.github.com/repos/OWNER/REPO
	parts := strings.Split(strings.TrimRight(repoURL, "/"), "/")
	if len(parts) < 2 {
		return "", ""
	}
	return parts[len(parts)-2], parts[len(parts)-1]
}

var patchHunkRe = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,\d+)? @@`)

func parsePatchRightLines(patch string) map[int]bool {
	lines := map[int]bool{}
	rightLine := 0
	inHunk := false
	for line := range strings.SplitSeq(patch, "\n") {
		if m := patchHunkRe.FindStringSubmatch(line); m != nil {
			n, err := strconv.Atoi(m[1])
			if err != nil {
				inHunk = false
				continue
			}
			rightLine = n
			inHunk = true
			continue
		}
		if !inHunk || line == "" {
			continue
		}
		switch line[0] {
		case ' ', '+':
			lines[rightLine] = true
			rightLine++
		case '-':
			// Removed lines have no RIGHT-side line number.
		case '\\':
			// "\ No newline at end of file" annotates the line before it and
			// can sit mid-hunk (after the old file's last line, before the
			// added lines that replace it); it neither has a line number nor
			// ends the hunk.
		default:
			inHunk = false
		}
	}
	return lines
}

func (c *GitHub) IssueState(ctx context.Context, owner, repo string, number int) (string, error) {
	iss, _, err := c.gh.Issues.Get(ctx, owner, repo, number)
	if err != nil {
		if isNotFound(err) {
			return "", fmt.Errorf("get issue #%d: %w: %v", number, ErrNotFound, err)
		}
		return "", fmt.Errorf("get issue #%d: %w", number, err)
	}
	if iss.GetState() == "closed" {
		return IssueClosed, nil
	}
	return IssueOpen, nil
}

func (c *GitHub) ListIssueCommentsSince(ctx context.Context, owner, repo string, number int, since time.Time) ([]session.Feedback, error) {
	out, err := c.listIssueComments(ctx, owner, repo, number, since)
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// IssueConversation gathers an issue's description and full comment history.
// GitHub serves issues and pull requests from the same endpoint, so a number
// that turns out to be a pull request reports ok=false: callers resolve
// references written in free text, where either kind can appear. A reference
// to something that no longer exists (or isn't visible to this token) is not
// an error either — it is simply not available as context.
func (c *GitHub) IssueConversation(ctx context.Context, owner, repo string, number int) (session.IssueConversation, bool, error) {
	iss, _, err := c.gh.Issues.Get(ctx, owner, repo, number)
	if err != nil {
		if isNotFound(err) {
			return session.IssueConversation{}, false, nil
		}
		return session.IssueConversation{}, false, fmt.Errorf("get issue #%d: %w", number, err)
	}
	if iss.IsPullRequest() {
		return session.IssueConversation{}, false, nil
	}
	comments, err := c.ListIssueCommentsSince(ctx, owner, repo, number, time.Time{})
	if err != nil {
		return session.IssueConversation{}, false, err
	}
	state := IssueOpen
	if iss.GetState() == "closed" {
		state = IssueClosed
	}
	return session.IssueConversation{
		Owner:    owner,
		Repo:     repo,
		Number:   number,
		Body:     iss.GetBody(),
		Author:   iss.GetUser().GetLogin(),
		State:    state,
		Comments: comments,
	}, true, nil
}

func (c *GitHub) RemoveLabel(ctx context.Context, owner, repo string, number int, label string) error {
	resp, err := c.gh.Issues.RemoveLabelForIssue(ctx, owner, repo, number, label)
	if err != nil {
		// The label may already be gone; treat 404 as success.
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return nil
		}
		return fmt.Errorf("remove label %q from issue #%d: %w", label, number, err)
	}
	return nil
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
