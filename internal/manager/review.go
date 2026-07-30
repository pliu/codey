package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/gitops"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
)

// startReview launches the one-shot review task for a pending review session.
func (m *Manager) startReview(id string) {
	m.launch(id, true, func(s session.Session) bool {
		return s.Mode == session.ModeReview && s.Status == session.StatusWorking
	}, m.runReviewTask)
}

func (m *Manager) runReviewTask(id string) {
	ctx := context.Background()
	fail := func(err error) { m.failTask(ctx, id, "PR review", "PR review failed", err) }

	s, ok, err := m.store.Get(id)
	if err != nil {
		fail(err)
		return
	}
	if !ok || s.Mode != session.ModeReview {
		return
	}
	prov, err := m.provider(s)
	if err != nil {
		fail(err)
		return
	}
	marker := reviewMarker(s)
	if exists, err := prov.ReviewWithMarkerExists(ctx, s.Owner, s.Repo, s.PRNumber, marker); err != nil {
		fail(err)
		return
	} else if exists {
		m.completeReviewSession(ctx, s, s.LastHeadSHA, "Recovered posted PR review")
		return
	}

	state, headSHA, err := prov.PRInfo(ctx, s.Owner, s.Repo, s.PRNumber)
	if err != nil {
		fail(err)
		return
	}
	if state != hosting.PROpen {
		m.finish(s, session.StatusClosed)
		return
	}

	if err := clearWorkspace(s); err != nil {
		fail(err)
		return
	}
	if err := gitops.ClonePullRequest(prov.CloneURL(s.Owner, s.Repo), s.Workspace, s.PRNumber); err != nil {
		fail(err)
		return
	}
	diffLines, err := prov.PRDiffLines(ctx, s.Owner, s.Repo, s.PRNumber)
	if err != nil {
		fail(err)
		return
	}
	conv, err := prov.PRConversation(ctx, s.Owner, s.Repo, s.PRNumber)
	if err != nil {
		fail(err)
		return
	}
	conv.Feedback = withoutReviewTriggers(conv.Feedback, m.cfg.PRReviewTrigger)
	prompt := reviewPrompt(s, conv, m.linkedIssues(ctx, prov, s, conv.Body))
	res, _, startupLimit, err := m.runCheckpointableAgentTurn(ctx, prov, s, "review", prompt, "", session.PendingAgentRun{
		Kind: session.PendingAgentReview, OriginalPrompt: prompt, HeadSHA: headSHA,
	})
	if err != nil {
		if le := agent.AsLimit(err); le != nil {
			m.handleAgentLimit(le, s, startupLimit)
			return
		}
		fail(err)
		return
	}
	if err := m.completeReviewTurn(ctx, prov, s, res, headSHA, diffLines); err != nil {
		fail(err)
	}
}

func (m *Manager) completeReviewTurn(ctx context.Context, prov hosting.Provider, s session.Session, res *agent.Result, headSHA string, diffLines map[string]map[int]bool) error {
	review, err := parseReviewResult(res.Result)
	if err != nil {
		return err
	}
	review = validateReview(review, diffLines)
	review.Body = m.agentReviewBody(s, review.Body)
	for i := range review.Comments {
		review.Comments[i].Body = m.agentReviewCommentBody(s, review.Comments[i].Body)
	}
	pending := session.PendingDelivery{
		Kind: session.PendingReview, HeadSHA: headSHA, Review: &review,
	}
	if err := m.savePendingDelivery(s.ID, res.SessionID, pending); err != nil {
		return err
	}
	s.PendingDelivery = &pending
	return m.deliverPending(ctx, prov, s)
}

func (m *Manager) completeReviewSession(ctx context.Context, s session.Session, headSHA, msg string) {
	updated, err := m.updateIfStatus(s.ID, session.StatusWorking, func(x *session.Session) {
		x.Status = session.StatusReviewed
		x.LastHeadSHA = headSHA
		x.LastCheckedAt = time.Now().UTC()
		x.ConsecutiveErrors = 0
		x.Error = ""
		x.PendingAgentRun = nil
		x.PendingDelivery = nil
	})
	if err != nil {
		log.Printf("session %s: complete PR review session: %v", s.ID, err)
		return
	}
	m.releaseWorkspace(s)
	if !updated {
		return
	}
	m.emit(ctx, s, session.EventReplied,
		fmt.Sprintf("Reviewed %s/%s #%d", s.Owner, s.Repo, s.PRNumber), msg)
	log.Printf("session %s: reviewed PR %s/%s#%d", s.ID, s.Owner, s.Repo, s.PRNumber)
}

// reviewLinkedIssueLimit caps how many issues referenced by a pull request
// description are pulled into a review prompt, so a description that lists
// many references costs a bounded number of API calls and prompt bytes. Kept
// low because each issue that is quoted is quoted in full (see
// issueQuoteLimits): a pull request whose intent takes more than three issues
// to explain is not one more quoted issue will settle.
const reviewLinkedIssueLimit = 3

// issueRefRe matches the ways a pull request description points at an issue:
// a full issue URL, a cross-repo "owner/repo#12", or a bare "#12". Submatches
// 1-3 are the owner, repo, and number of a URL reference; 5-7 are the
// optional owner and repo and the number of a "#" reference, where submatch 4
// is the preceding character that keeps "abc#12" from matching.
var issueRefRe = regexp.MustCompile(
	`https?://[^\s/]+/([\w.-]+)/([\w.-]+)/issues/(\d+)` +
		`|(^|[^\w/])(?:([\w.-]+)/([\w.-]+))?#(\d+)\b`)

// issueRef is one issue referenced by a pull request description.
type issueRef struct {
	owner, repo string
	number      int
}

// linkedIssueRefs extracts the issues a pull request description points at, in
// the order they appear. References without an explicit repository belong to
// the pull request's own repository; the pull request itself is skipped, as
// are duplicates and anything beyond reviewLinkedIssueLimit. References to
// pull requests are indistinguishable from issue references here and are
// filtered out later, when they are resolved.
func linkedIssueRefs(body string, self issueRef) []issueRef {
	var out []issueRef
	seen := make(map[issueRef]bool)
	for _, m := range issueRefRe.FindAllStringSubmatch(body, -1) {
		owner, repo, num := m[1], m[2], m[3]
		if num == "" {
			owner, repo, num = m[5], m[6], m[7]
		}
		n, err := strconv.Atoi(num)
		if err != nil || n <= 0 {
			continue
		}
		ref := issueRef{owner: owner, repo: repo, number: n}
		if ref.owner == "" || ref.repo == "" {
			ref.owner, ref.repo = self.owner, self.repo
		}
		if ref == self || seen[ref] {
			continue
		}
		seen[ref] = true
		out = append(out, ref)
		if len(out) == reviewLinkedIssueLimit {
			break
		}
	}
	return out
}

// linkedIssues resolves the issues referenced by a pull request description so
// the review can see what the change was meant to accomplish. This context is
// best-effort: a reference that turns out to be a pull request, no longer
// exists, or can't be fetched is skipped rather than failing the review.
func (m *Manager) linkedIssues(ctx context.Context, prov hosting.Provider, s session.Session, prBody string) []session.IssueConversation {
	var out []session.IssueConversation
	self := issueRef{owner: s.Owner, repo: s.Repo, number: s.PRNumber}
	for _, ref := range linkedIssueRefs(prBody, self) {
		conv, ok, err := prov.IssueConversation(ctx, ref.owner, ref.repo, ref.number)
		if err != nil {
			log.Printf("session %s: linked issue %s/%s#%d: %v", s.ID, ref.owner, ref.repo, ref.number, err)
			continue
		}
		if !ok {
			continue
		}
		out = append(out, conv)
	}
	return out
}

// pollReviewTriggers scans each provider's event feed for trigger comments by
// the authenticated user. The feed returns the same comments on every scan
// while they remain in its retention window, so there is no cursor: comments
// already claimed (unique index on the trigger comment ID) are skipped, and a
// comment whose event is delivered late is simply picked up on a later scan.
func (m *Manager) pollReviewTriggers(ctx context.Context) {
	trigger := strings.TrimSpace(m.cfg.PRReviewTrigger)
	if trigger == "" {
		return
	}
	claimed, err := m.claimedReviewTriggers()
	if err != nil {
		log.Printf("PR review trigger poll: list claimed triggers: %v", err)
		return
	}
	for _, prov := range m.registry.All() {
		prComments, err := prov.ListRecentSelfPRComments(ctx)
		if err != nil {
			log.Printf("PR review trigger discovery (%s): %v", prov.Name(), err)
			continue
		}
		for _, pc := range prComments {
			pr, cm := pc.PR, pc.Comment
			requestedAgent, matches := parseReviewTrigger(cm.Body, trigger)
			if !matches || claimed[triggerKey{prov.Name(), pr.Owner, pr.Repo, cm.ID}] {
				continue
			}
			if _, err := m.claimReviewTrigger(ctx, prov, pr, cm, requestedAgent); err != nil && !skippedTrigger(err) {
				log.Printf("create review session for %s/%s#%d comment %d: %v", pr.Owner, pr.Repo, pr.Number, cm.ID, err)
			}
		}
	}
}

// triggerKey identifies a claimed review trigger comment, mirroring the
// store's unique index on (provider, owner, repo, review_trigger_comment_id).
type triggerKey struct {
	provider, owner, repo string
	commentID             int64
}

// claimedReviewTriggers returns the trigger comments already claimed by a
// review session, so repeated feed scans skip them without touching the
// provider API. The store's unique index remains the authority: a concurrent
// claim still fails Put with a duplicate error.
func (m *Manager) claimedReviewTriggers() (map[triggerKey]bool, error) {
	sessions, err := m.store.List()
	if err != nil {
		return nil, err
	}
	out := make(map[triggerKey]bool)
	for _, s := range sessions {
		if s.ReviewTriggerCommentID != 0 {
			out[triggerKey{s.Provider, s.Owner, s.Repo, s.ReviewTriggerCommentID}] = true
		}
	}
	return out, nil
}

// parseReviewTrigger matches either the configured trigger by itself or the
// trigger followed by an agent name. Requiring whitespace before the optional
// name prevents a comment such as "/codey reviewer" from matching a
// "/codey review" trigger.
func parseReviewTrigger(body, trigger string) (requestedAgent string, matches bool) {
	body = strings.TrimSpace(body)
	trigger = strings.TrimSpace(trigger)
	if body == trigger {
		return "", true
	}
	rest, ok := strings.CutPrefix(body, trigger)
	if !ok {
		return "", false
	}
	withoutLeadingSpace := strings.TrimLeft(rest, " \t\r\n")
	if withoutLeadingSpace == rest {
		return "", false
	}
	return strings.TrimSpace(withoutLeadingSpace), true
}

// CreateReviewParams are the inputs for a one-shot PR review session.
type CreateReviewParams struct {
	RepoURL    string
	PRNumber   int
	WebhookURL string // optional: deliver this session's events here too
	Agent      string // coding agent name; empty uses the default
}

// CreateReviewSession starts a one-shot review of an open pull request that was
// asked for explicitly (HTTP API), rather than by a trigger comment. ctx bounds
// the provider call that checks the PR is open (typically the HTTP request
// context).
//
// Errors: validation/input problems are plain errors, including a pull request
// that isn't open; a missing PR wraps hosting.ErrNotFound; other provider
// failures wrap *UpstreamError.
func (m *Manager) CreateReviewSession(ctx context.Context, p CreateReviewParams) (session.Session, error) {
	prov, owner, repo, err := m.registry.Resolve(p.RepoURL)
	if err != nil {
		return session.Session{}, err
	}
	if p.PRNumber <= 0 {
		return session.Session{}, errors.New("pr_number is required")
	}
	if err := m.validateRequest(p.WebhookURL, p.Agent); err != nil {
		return session.Session{}, err
	}
	return m.createReview(ctx, reviewRequest{
		prov:       prov,
		repoURL:    p.RepoURL,
		owner:      owner,
		repo:       repo,
		prNumber:   p.PRNumber,
		agent:      p.Agent,
		webhookURL: p.WebhookURL,
	})
}

// claimReviewTrigger creates the review a trigger comment asked for. The
// request came through a PR comment rather than an API call, so there is nobody
// to report a bad agent name to: an unusable one is logged and the agent is
// selected automatically instead (triggerAgent). The comment is claimed on the
// session, which is what keeps repeated feed scans from reviewing twice.
func (m *Manager) claimReviewTrigger(ctx context.Context, prov hosting.Provider, pr session.PullRequest, cm session.Comment, requestedAgent string) (session.Session, error) {
	return m.createReview(ctx, reviewRequest{
		prov:             prov,
		repoURL:          pr.Owner + "/" + pr.Repo,
		owner:            pr.Owner,
		repo:             pr.Repo,
		prNumber:         pr.Number,
		prURL:            pr.HTMLURL,
		agent:            m.triggerAgent(requestedAgent, cm.ID),
		triggerCommentID: cm.ID,
	})
}

// reviewRequest is a request to review one pull request, from either entry
// point: the HTTP API or a trigger comment on the pull request itself. The
// fields below prNumber are the only things the two disagree about.
type reviewRequest struct {
	prov             hosting.Provider
	repoURL          string
	owner, repo      string
	prNumber         int
	prURL            string // browser URL when the provider reported one; derived otherwise
	agent            string // requested agent; "" selects one automatically
	webhookURL       string
	triggerCommentID int64 // 0 when the review wasn't triggered by a comment
}

// task is what the session was created to do: its stored prompt, which also
// records the comment that asked when there was one.
func (r reviewRequest) task() string {
	if r.triggerCommentID != 0 {
		return fmt.Sprintf("Review pull request %s/%s#%d after trigger comment %d.",
			r.owner, r.repo, r.prNumber, r.triggerCommentID)
	}
	return fmt.Sprintf("Review pull request %s/%s#%d.", r.owner, r.repo, r.prNumber)
}

// prNotOpenError reports a pull request that has already been merged or closed,
// so there is nothing to review. The API surfaces it as a bad request; trigger
// discovery skips such a pull request silently (see skippedTrigger).
type prNotOpenError struct {
	owner, repo string
	number      int
	state       string
}

func (e *prNotOpenError) Error() string {
	return fmt.Sprintf("pull request %s/%s#%d is %s, not open", e.owner, e.repo, e.number, e.state)
}

// errTriggerClaimed means another session already owns the trigger comment, per
// the store's unique index. Two scans racing on the same comment is expected,
// not a failure.
var errTriggerClaimed = errors.New("review trigger comment is already claimed")

// skippedTrigger reports the outcomes trigger discovery treats as "nothing to
// do here" rather than as an error worth logging.
func skippedTrigger(err error) bool {
	var notOpen *prNotOpenError
	return errors.As(err, &notOpen) || errors.Is(err, errTriggerClaimed)
}

// createReview is the one place a review session is built: it confirms the pull
// request is still open, records the session against the head it is reviewing,
// and launches the review task. Both entry points come through here, so what a
// review session looks like doesn't depend on how it was asked for.
func (m *Manager) createReview(ctx context.Context, req reviewRequest) (session.Session, error) {
	state, headSHA, err := req.prov.PRInfo(ctx, req.owner, req.repo, req.prNumber)
	if err != nil {
		if errors.Is(err, hosting.ErrNotFound) {
			return session.Session{}, err
		}
		return session.Session{}, &UpstreamError{Err: err}
	}
	if state != hosting.PROpen {
		return session.Session{}, &prNotOpenError{owner: req.owner, repo: req.repo, number: req.prNumber, state: state}
	}
	s := m.newSession(sessionSpec{
		mode:       session.ModeReview,
		prov:       req.prov,
		repoURL:    req.repoURL,
		owner:      req.owner,
		repo:       req.repo,
		agent:      req.agent,
		webhookURL: req.webhookURL,
	})
	s.Prompt = req.task()
	s.PRNumber = req.prNumber
	s.PRURL = req.prURL
	if s.PRURL == "" {
		s.PRURL = prURLFor(req.prov, req.owner, req.repo, req.prNumber)
	}
	s.ReviewTriggerCommentID = req.triggerCommentID
	s.LastHeadSHA = headSHA
	if err := m.store.Put(s); err != nil {
		if isDuplicateClaim(err) {
			return session.Session{}, errTriggerClaimed
		}
		return session.Session{}, err
	}
	if req.triggerCommentID != 0 {
		log.Printf("session %s: claimed PR review trigger %s/%s#%d comment %d",
			s.ID, req.owner, req.repo, req.prNumber, req.triggerCommentID)
	} else {
		log.Printf("session %s: created PR review for %s/%s#%d", s.ID, req.owner, req.repo, req.prNumber)
	}
	m.startReview(s.ID)
	return s, nil
}

// triggerAgent keeps the agent name a trigger comment asked for only when it
// names an agent that can actually run here. Anything else falls back to
// automatic selection: a comment is not a place to report a validation error,
// and refusing the review outright over a typo is worse than picking an agent.
func (m *Manager) triggerAgent(requested string, commentID int64) string {
	if requested == "" {
		return ""
	}
	if _, err := m.agents.Get(requested); err != nil {
		log.Printf("PR review trigger comment %d requested unknown agent %q; selecting an available agent", commentID, requested)
		return ""
	}
	if !m.agents.IsAvailable(requested) {
		log.Printf("PR review trigger comment %d requested agent %q, which is not installed on this host; selecting an available agent", commentID, requested)
		return ""
	}
	return requested
}

// prURLFor builds a browser URL for a PR from the provider's plain clone URL
// when that URL is HTTP(S). Local or other clone URLs leave PRURL empty.
func prURLFor(prov hosting.Provider, owner, repo string, number int) string {
	base := strings.TrimSuffix(prov.PlainCloneURL(owner, repo), ".git")
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		return ""
	}
	return fmt.Sprintf("%s/pull/%d", base, number)
}

type structuredReview struct {
	// Event is ignored: reviews are always submitted as COMMENT.
	Event    string                    `json:"event"`
	Summary  string                    `json:"summary"`
	Comments []structuredReviewComment `json:"comments"`
}

type structuredReviewComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side,omitempty"`
	Body string `json:"body"`
}

func parseReviewResult(raw string) (session.Review, error) {
	raw = strings.TrimSpace(raw)
	var sr structuredReview
	if err := json.Unmarshal([]byte(raw), &sr); err != nil {
		// Agents occasionally ignore the "JSON only" instruction and wrap the
		// object in a short explanation or a Markdown fence. Recover the review
		// object in that case, but do not accept an arbitrary JSON object that
		// happens to appear in prose.
		var ok bool
		if sr, ok = embeddedStructuredReview(raw); !ok {
			return session.Review{}, fmt.Errorf("review output was not valid JSON: %w", err)
		}
	}
	var r session.Review
	// Reviews are always comments — never approve or request changes.
	r.Event = "COMMENT"
	r.Body = strings.TrimSpace(sr.Summary)
	for _, c := range sr.Comments {
		r.Comments = append(r.Comments, session.ReviewComment{
			Path: strings.TrimSpace(c.Path),
			Line: c.Line,
			Side: strings.ToUpper(strings.TrimSpace(c.Side)),
			Body: strings.TrimSpace(c.Body),
		})
	}
	return r, nil
}

// embeddedStructuredReview finds a complete JSON object inside an otherwise
// non-JSON agent response. Every "{" is tried as the start of one, and the
// decoder reads exactly one value from there and ignores whatever follows, so
// braces inside strings and trailing prose take care of themselves. A recovered
// object must carry a field from the requested review schema, so a stray object
// in the surrounding explanation is not mistaken for a review.
func embeddedStructuredReview(raw string) (structuredReview, bool) {
	for start := 0; start < len(raw); start++ {
		next := strings.IndexByte(raw[start:], '{')
		if next < 0 {
			break
		}
		start += next

		var object json.RawMessage
		if json.NewDecoder(strings.NewReader(raw[start:])).Decode(&object) != nil {
			continue
		}
		var fields map[string]json.RawMessage
		var sr structuredReview
		if json.Unmarshal(object, &fields) == nil &&
			(fields["summary"] != nil || fields["comments"] != nil) &&
			json.Unmarshal(object, &sr) == nil {
			return sr, true
		}
	}
	return structuredReview{}, false
}

func validateReview(r session.Review, diffLines map[string]map[int]bool) session.Review {
	// Reviews are always comments — never approve or request changes.
	r.Event = "COMMENT"
	if strings.TrimSpace(r.Body) == "" {
		r.Body = "Codey reviewed this pull request."
	}
	var valid []session.ReviewComment
	var unplaced []session.ReviewComment
	for _, c := range r.Comments {
		c.Path = strings.TrimSpace(c.Path)
		c.Body = strings.TrimSpace(c.Body)
		if c.Side == "" {
			c.Side = "RIGHT"
		}
		if c.Path == "" || c.Line <= 0 || c.Body == "" || c.Side != "RIGHT" {
			unplaced = append(unplaced, c)
			continue
		}
		if lines := diffLines[c.Path]; lines == nil || !lines[c.Line] {
			unplaced = append(unplaced, c)
			continue
		}
		valid = append(valid, c)
	}
	r.Comments = valid
	if len(unplaced) > 0 {
		var b strings.Builder
		b.WriteString(strings.TrimSpace(r.Body))
		b.WriteString("\n\nUnplaced inline comments:\n")
		for _, c := range unplaced {
			fmt.Fprintf(&b, "- %s: %s\n", commentLocation(c.Path, c.Line), c.Body)
		}
		r.Body = strings.TrimSpace(b.String())
	}
	return r
}
