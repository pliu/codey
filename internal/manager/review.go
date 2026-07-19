package manager

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"path/filepath"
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
	if err := stripRemoteToken(prov, s); err != nil {
		fail(err)
		return
	}

	cctx, cancel := context.WithTimeout(ctx, m.cfg.AgentTimeout)
	defer cancel()
	res, err := m.runAgent(cctx, s, "review", s.Workspace, reviewPrompt(s, headSHA), "")
	if err != nil {
		if le := agent.AsLimit(err); le != nil {
			checkpointed, saveErr := m.checkpointAgentLimit(s, session.PendingAgentRun{
				Kind: session.PendingAgentReview, OriginalPrompt: reviewPrompt(s, headSHA), HeadSHA: headSHA,
			}, res, "")
			if saveErr != nil {
				fail(saveErr)
				return
			}
			if checkpointed {
				m.pauseForLimit(le, s.ID, m.agentName(s))
				return
			}
			m.handleInitialLimit(le, s)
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

func reviewMarker(s session.Session) string {
	return fmt.Sprintf("<!-- codey review session: %s trigger_comment: %d -->", s.ID, s.ReviewTriggerCommentID)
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
			s, ok, err := m.createReviewSession(ctx, prov, pr, cm, requestedAgent)
			if err != nil {
				log.Printf("create review session for %s/%s#%d comment %d: %v", pr.Owner, pr.Repo, pr.Number, cm.ID, err)
				continue
			}
			if ok {
				m.startReview(s.ID)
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

func (m *Manager) createReviewSession(ctx context.Context, prov hosting.Provider, pr session.PullRequest, cm session.Comment, requestedAgent string) (session.Session, bool, error) {
	state, headSHA, err := prov.PRInfo(ctx, pr.Owner, pr.Repo, pr.Number)
	if err != nil {
		return session.Session{}, false, err
	}
	if state != hosting.PROpen {
		return session.Session{}, false, nil
	}
	id := newID()
	now := time.Now().UTC()
	autoSelected := requestedAgent == ""
	if requestedAgent != "" {
		if _, err := m.agents.Get(requestedAgent); err != nil {
			log.Printf("PR review trigger comment %d requested unknown agent %q; selecting an available agent", cm.ID, requestedAgent)
			requestedAgent = ""
			autoSelected = true
		} else if !m.agents.IsAvailable(requestedAgent) {
			log.Printf("PR review trigger comment %d requested agent %q, which is not installed on this host; selecting an available agent", cm.ID, requestedAgent)
			requestedAgent = ""
			autoSelected = true
		}
	}
	s := session.Session{
		ID:                     id,
		Mode:                   session.ModeReview,
		RepoURL:                pr.Owner + "/" + pr.Repo,
		Provider:               prov.Name(),
		Agent:                  m.pickAgent(requestedAgent),
		AgentAutoSelected:      autoSelected,
		Owner:                  pr.Owner,
		Repo:                   pr.Repo,
		Prompt:                 fmt.Sprintf("Review pull request %s/%s#%d after trigger comment %d.", pr.Owner, pr.Repo, pr.Number, cm.ID),
		Workspace:              filepath.Join(m.cfg.DataDir, "workspaces", id),
		PRNumber:               pr.Number,
		PRURL:                  pr.HTMLURL,
		ReviewTriggerCommentID: cm.ID,
		ReviewTriggerAuthor:    cm.Author,
		Status:                 session.StatusWorking,
		LastCheckedAt:          now,
		LastHeadSHA:            headSHA,
		CreatedAt:              now,
		UpdatedAt:              now,
	}
	if err := m.store.Put(s); err != nil {
		if isDuplicateClaim(err) {
			return session.Session{}, false, nil
		}
		return session.Session{}, false, err
	}
	log.Printf("session %s: claimed PR review trigger %s/%s#%d comment %d", id, pr.Owner, pr.Repo, pr.Number, cm.ID)
	return s, true, nil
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
// non-JSON agent response. Braces inside JSON strings are ignored. Recovered
// objects must contain a field from the requested review schema, preventing a
// stray object in the surrounding explanation from being treated as a review.
func embeddedStructuredReview(raw string) (structuredReview, bool) {
	for start := 0; start < len(raw); start++ {
		if raw[start] != '{' {
			continue
		}
		depth := 0
		inString := false
		escaped := false
		for end := start; end < len(raw); end++ {
			ch := raw[end]
			if inString {
				if escaped {
					escaped = false
					continue
				}
				switch ch {
				case '\\':
					escaped = true
				case '"':
					inString = false
				}
				continue
			}
			switch ch {
			case '"':
				inString = true
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					candidate := []byte(raw[start : end+1])
					var fields map[string]json.RawMessage
					var sr structuredReview
					if json.Unmarshal(candidate, &fields) == nil &&
						(fields["summary"] != nil || fields["comments"] != nil) &&
						json.Unmarshal(candidate, &sr) == nil {
						return sr, true
					}
					end = len(raw)
				}
			}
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
			loc := c.Path
			if c.Line > 0 {
				loc = fmt.Sprintf("%s:%d", loc, c.Line)
			}
			if loc == "" {
				loc = "unknown location"
			}
			fmt.Fprintf(&b, "- %s: %s\n", loc, c.Body)
		}
		r.Body = strings.TrimSpace(b.String())
	}
	return r
}
