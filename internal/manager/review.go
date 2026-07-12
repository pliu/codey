package manager

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/gitops"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
)

const (
	prReviewCursorKey = "pr_review_trigger_cursor"
	prReviewLag       = 5 * time.Minute
)

// prReviewBackfillSince is used when no discovery cursor exists yet: scan
// essentially all history, claim matching trigger comments, then lock the
// cursor to "now". GitHub rejects year-0001 timestamps, so pick a date before
// public GitHub issues existed. A var so tests can shrink the window if needed.
var prReviewBackfillSince = time.Date(2008, 1, 1, 0, 0, 0, 0, time.UTC)

func (m *Manager) startReview(id string) {
	s, ok, err := m.store.Get(id)
	if err != nil || !ok {
		return
	}
	if s.Mode != session.ModeReview || s.Status != session.StatusWorking {
		return
	}
	g := m.gateFor(m.agentName(s))
	m.initialMu.Lock()
	if m.initialInflight[id] {
		m.initialMu.Unlock()
		return
	}
	if !g.acquire() {
		m.initialMu.Unlock()
		return
	}
	m.initialInflight[id] = true
	m.initialMu.Unlock()
	go func() {
		defer func() {
			g.release()
			m.initialMu.Lock()
			delete(m.initialInflight, id)
			m.initialMu.Unlock()
		}()
		m.runReviewTask(id)
	}()
}

func (m *Manager) runReviewTask(id string) {
	ctx := context.Background()
	fail := func(err error) {
		gaveUp := false
		updated, _ := m.updateUnlessTerminal(id, func(s *session.Session) {
			s.ConsecutiveErrors++
			if s.ConsecutiveErrors >= m.cfg.MaxConsecutiveErrors {
				s.Status = session.StatusError
				s.Error = gitops.RedactToken(err.Error())
				gaveUp = true
			}
		})
		if !updated {
			return
		}
		if !gaveUp {
			log.Printf("session %s: PR review failed, will retry: %v", id, err)
			return
		}
		log.Printf("session %s: PR review failed, giving up after %d attempts: %v", id, m.cfg.MaxConsecutiveErrors, err)
		if cur, ok, _ := m.store.Get(id); ok {
			m.emit(ctx, cur, session.EventError, "PR review failed", gitops.RedactToken(err.Error()))
		}
	}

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

	if err := os.RemoveAll(s.Workspace); err != nil {
		fail(err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(s.Workspace), 0o755); err != nil {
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
	started := time.Now().UTC()
	res, err := m.runAgent(cctx, s, s.Workspace, reviewPrompt(s, headSHA), "")
	completed := time.Now().UTC()
	if err != nil {
		if le := agent.AsLimit(err); le != nil {
			m.handleInitialLimit(le, s)
			return
		}
		fail(err)
		return
	}
	review, err := parseReviewResult(res.Result)
	if err != nil {
		fail(err)
		return
	}
	review = validateReview(review, diffLines)
	review.Body = m.agentReviewBody(s, review.Body)
	_, _ = m.updateUnlessTerminal(id, func(x *session.Session) {
		x.AgentSessionID = res.SessionID
		recordInteraction(x, "review", started, completed, res)
	})

	if exists, err := prov.ReviewWithMarkerExists(ctx, s.Owner, s.Repo, s.PRNumber, marker); err != nil {
		fail(err)
		return
	} else if exists {
		m.completeReviewSession(ctx, s, headSHA, "Recovered posted PR review")
		return
	}
	if err := prov.PostReview(ctx, s.Owner, s.Repo, s.PRNumber, headSHA, review); err != nil {
		fail(err)
		return
	}
	m.completeReviewSession(ctx, s, headSHA, "Posted PR review")
}

func (m *Manager) completeReviewSession(ctx context.Context, s session.Session, headSHA, msg string) {
	updated, err := m.updateIfStatus(s.ID, session.StatusWorking, func(x *session.Session) {
		x.Status = session.StatusReviewed
		x.LastHeadSHA = headSHA
		x.LastCheckedAt = time.Now().UTC()
		x.ConsecutiveErrors = 0
		x.Error = ""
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

func (m *Manager) pollReviewTriggers(ctx context.Context) {
	trigger := strings.TrimSpace(m.cfg.PRReviewTrigger)
	if trigger == "" {
		return
	}
	now := time.Now().UTC()
	since, _, err := m.reviewTriggerSince()
	if err != nil {
		log.Printf("PR review trigger poll: get cursor: %v", err)
		return
	}

	allOK := true
	for _, prov := range m.registry.All() {
		author := strings.TrimPrefix(strings.TrimSpace(m.cfg.PRReviewAuthor), "@")
		if author == "" {
			self, err := prov.SelfLogin(ctx)
			if err != nil {
				log.Printf("PR review trigger poll (%s): self login: %v", prov.Name(), err)
				allOK = false
				continue
			}
			author = self
		}
		prs, err := prov.SearchOpenPRsByComment(ctx, trigger, author, since)
		if err != nil {
			log.Printf("PR review trigger search (%s): %v", prov.Name(), err)
			allOK = false
			continue
		}
		for _, pr := range prs {
			comments, err := prov.ListPRConversationCommentsSince(ctx, pr.Owner, pr.Repo, pr.Number, since)
			if err != nil {
				log.Printf("list PR trigger comments %s/%s#%d: %v", pr.Owner, pr.Repo, pr.Number, err)
				allOK = false
				continue
			}
			for _, cm := range comments {
				requestedAgent, matches := parseReviewTrigger(cm.Body, trigger)
				if cm.Author != author || !matches {
					continue
				}
				s, claimed, err := m.createReviewSession(ctx, prov, pr, cm, requestedAgent)
				if err != nil {
					log.Printf("create review session for %s/%s#%d comment %d: %v", pr.Owner, pr.Repo, pr.Number, cm.ID, err)
					continue
				}
				if claimed {
					m.startReview(s.ID)
				}
			}
		}
	}
	if allOK {
		// Lock the watermark only after a complete successful scan (including
		// the first full backfill). Failures leave meta unset/unchanged so the
		// next tick retries the same window.
		if err := m.store.PutMeta(prReviewCursorKey, now.Format(time.RFC3339Nano)); err != nil {
			log.Printf("PR review trigger poll: advance cursor: %v", err)
		}
	}
}

// reviewTriggerSince returns the lower bound for PR/comment discovery.
// No stored cursor → full backfill from prReviewBackfillSince ("start empty").
// Stored cursor → cursor minus prReviewLag (overlap for search lag).
func (m *Manager) reviewTriggerSince() (since time.Time, mode string, err error) {
	raw, ok, err := m.store.GetMeta(prReviewCursorKey)
	if err != nil {
		return time.Time{}, "", err
	}
	if !ok {
		return prReviewBackfillSince, "backfill", nil
	}
	cursor, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		log.Printf("PR review trigger poll: bad cursor %q: %v; falling back to full backfill", raw, err)
		return prReviewBackfillSince, "backfill", nil
	}
	return cursor.Add(-prReviewLag), "incremental", nil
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
		return session.Review{}, fmt.Errorf("review output was not valid JSON: %w", err)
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
