package manager

import (
	"context"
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

// createIssueSession atomically claims a labeled issue. claimed is false when
// another session already owns the issue.
func (m *Manager) createIssueSession(prov hosting.Provider, iss session.Issue) (session.Session, bool, error) {
	id := newID()
	now := time.Now().UTC()
	body := iss.Title
	if iss.Body != "" {
		body += "\n\n" + iss.Body
	}
	s := session.Session{
		ID:                id,
		RepoURL:           iss.Owner + "/" + iss.Repo,
		Provider:          prov.Name(),
		Agent:             m.pickAgent(""),
		AgentAutoSelected: true, // issue sessions never let the user pin an agent
		Owner:             iss.Owner,
		Repo:              iss.Repo,
		Prompt:            body,
		IssueNumber:       iss.Number,
		IssueURL:          iss.HTMLURL,
		Branch:            "codey/" + id,
		Workspace:         filepath.Join(m.cfg.DataDir, "workspaces", id),
		Status:            session.StatusWorking,
		LastCheckedAt:     now,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := m.store.Put(s); err != nil {
		if isDuplicateClaim(err) {
			return session.Session{}, false, nil
		}
		return session.Session{}, false, err
	}
	log.Printf("session %s: created for issue %s/%s#%d", id, iss.Owner, iss.Repo, iss.Number)
	return s, true, nil
}

// handleIssueTurn runs one agent turn for an issue-driven session: clone,
// resume the agent, then either post clarifying questions on the issue (no
// code changes) or open a PR that closes the issue (code changes). handled is
// the issue comments this turn is responding to (nil on the initial pickup),
// used to advance the comment cursor.
func (m *Manager) handleIssueTurn(ctx context.Context, prov hosting.Provider, s session.Session, prompt string, handled []session.Feedback) error {
	if err := os.RemoveAll(s.Workspace); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.Workspace), 0o755); err != nil {
		return err
	}
	if err := gitops.Clone(prov.CloneURL(s.Owner, s.Repo), s.Workspace, s.BaseBranch); err != nil {
		return err
	}
	if s.BaseBranch == "" {
		base, err := gitops.CurrentBranch(s.Workspace)
		if err != nil {
			return err
		}
		s.BaseBranch = base
		_, _ = m.updateUnlessTerminal(s.ID, func(x *session.Session) { x.BaseBranch = base })
	}
	if err := gitops.CreateBranch(s.Workspace, s.Branch); err != nil {
		return err
	}
	if err := stripRemoteToken(prov, s); err != nil {
		return err
	}

	cctx, cancel := context.WithTimeout(ctx, m.cfg.AgentTimeout)
	defer cancel()
	started := time.Now().UTC()
	res, err := m.runAgent(cctx, s, s.Workspace, prompt, s.AgentSessionID)
	completed := time.Now().UTC()
	if err != nil {
		return err
	}
	_, _ = m.updateUnlessTerminal(s.ID, func(x *session.Session) {
		x.AgentSessionID = res.SessionID
		recordInteraction(x, "issue", started, completed, res)
	})

	changed, err := gitops.HasChanges(s.Workspace)
	if err != nil {
		return err
	}
	if changed {
		if err := gitops.CommitAll(s.Workspace, titleFromPrompt(s.Prompt)); err != nil {
			return err
		}
	}
	ahead, err := gitops.AheadCount(s.Workspace, "origin/"+s.BaseBranch)
	if err != nil {
		return err
	}

	// No changes → the agent is asking for clarification. Post its message on
	// the issue and keep watching the issue for answers.
	if ahead == 0 {
		if err := prov.PostComment(ctx, s.Owner, s.Repo, s.IssueNumber, m.agentReplyBody(s, res.Result)); err != nil {
			return err
		}
		cursor := time.Now().UTC()
		if len(handled) > 0 {
			cursor = handled[len(handled)-1].CreatedAt.Add(time.Second)
		}
		updated, err := m.updateIfStatus(s.ID, session.StatusWorking, func(x *session.Session) {
			x.Status = session.StatusWatching
			x.LastCheckedAt = cursor
			x.ConsecutiveErrors = 0
		})
		if err != nil {
			return err
		}
		m.releaseWorkspace(s)
		if !updated {
			return nil
		}
		m.emit(ctx, s, session.EventReplied,
			fmt.Sprintf("Clarification needed on %s/%s#%d", s.Owner, s.Repo, s.IssueNumber),
			"codey asked clarifying questions on the issue.")
		log.Printf("session %s: asked clarifying questions on issue %s/%s#%d", s.ID, s.Owner, s.Repo, s.IssueNumber)
		return nil
	}

	// Changes → open a PR that auto-closes the issue.
	if err := m.push(prov, s); err != nil {
		return err
	}
	pushedSHA, err := gitops.HeadSHA(s.Workspace)
	if err != nil {
		return err
	}
	// Closes #N must appear in the PR body for GitHub auto-linking; keep it
	// above the codey marker/footer so it stays a normal prose trailer.
	desc := res.Result + fmt.Sprintf("\n\nCloses #%d", s.IssueNumber)
	body := m.agentPRBody(s, desc, fmt.Sprintf("Opened by codey session `%s` for issue #%d", s.ID, s.IssueNumber))
	num, url, err := prov.CreatePR(ctx, s.Owner, s.Repo, titleFromPrompt(s.Prompt), body, s.Branch, s.BaseBranch)
	if err != nil {
		return err
	}
	updated, err := m.updateIfStatus(s.ID, session.StatusWorking, func(x *session.Session) {
		x.PRNumber = num
		x.PRURL = url
		x.Status = session.StatusWatching
		x.LastHeadSHA = pushedSHA
		x.LastCheckedAt = time.Now().UTC()
		x.ConsecutiveErrors = 0
	})
	if err != nil {
		return err
	}
	m.releaseWorkspace(s)
	if !updated {
		return nil
	}
	s.PRURL = url
	s.PRNumber = num
	m.emit(ctx, s, session.EventPROpened,
		fmt.Sprintf("Pull request opened for issue #%d: %s/%s #%d", s.IssueNumber, s.Owner, s.Repo, num),
		titleFromPrompt(s.Prompt))
	log.Printf("session %s: opened PR %s/%s#%d for issue %s/%s#%d", s.ID, s.Owner, s.Repo, num, s.Owner, s.Repo, s.IssueNumber)
	return nil
}

// releaseIssue detaches an issue-driven session from its issue: it posts the
// given reason on the issue and removes the trigger label so the issue no
// longer shows up as codey's to act on. Called both when the PR is closed
// without merging and when the session is closed manually. Best-effort —
// failures are logged, not retried, so they don't block the session from
// closing.
func (m *Manager) releaseIssue(ctx context.Context, prov hosting.Provider, s session.Session, reason string) {
	msg := reason + "\n\n" + commentMarker
	if err := prov.PostComment(ctx, s.Owner, s.Repo, s.IssueNumber, msg); err != nil {
		log.Printf("session %s: post issue release comment: %v", s.ID, err)
	}
	if m.cfg.IssueLabel != "" {
		if err := prov.RemoveLabel(ctx, s.Owner, s.Repo, s.IssueNumber, m.cfg.IssueLabel); err != nil {
			log.Printf("session %s: remove label %q from issue %s/%s#%d: %v", s.ID, m.cfg.IssueLabel, s.Owner, s.Repo, s.IssueNumber, err)
		}
	}
}

// checkIssue runs for an issue-driven session that hasn't opened a PR yet: it
// watches the issue for closure and for new answers to codey's questions.
func (m *Manager) checkIssue(ctx context.Context, s session.Session) error {
	prov, err := m.provider(s)
	if err != nil {
		return err
	}
	state, err := prov.IssueState(ctx, s.Owner, s.Repo, s.IssueNumber)
	if err != nil {
		return err
	}
	if state == hosting.IssueClosed {
		log.Printf("session %s: issue %s/%s#%d closed without a PR, session done", s.ID, s.Owner, s.Repo, s.IssueNumber)
		m.finish(s, session.StatusClosed)
		return nil
	}

	all, err := prov.ListIssueCommentsSince(ctx, s.Owner, s.Repo, s.IssueNumber, s.LastCheckedAt)
	if err != nil {
		return err
	}
	var answers []session.Feedback
	for _, f := range all {
		if strings.Contains(f.Body, commentMarker) {
			continue
		}
		answers = append(answers, f)
	}
	if len(answers) == 0 {
		return nil
	}

	// Gate the turn like a PR work unit: skip (and retry on a later poll, since
	// the comment cursor only advances on success) when no concurrency slot is
	// free or the agent is paused for a usage limit.
	agentName := m.agentName(s)
	g := m.gateFor(agentName)
	if !g.acquire() {
		return nil
	}
	defer g.release()

	log.Printf("session %s: %d new answer(s) on issue %s/%s#%d on agent %q", s.ID, len(answers), s.Owner, s.Repo, s.IssueNumber, agentName)
	updated, err := m.updateIfStatus(s.ID, session.StatusWatching, func(x *session.Session) { x.Status = session.StatusWorking })
	if err != nil || !updated {
		return err
	}
	if err := m.handleIssueTurn(ctx, prov, s, issueFeedbackPrompt(answers), answers); err != nil {
		// Leave the comment cursor unadvanced and return to watching so the
		// next tick retries the same answers.
		m.releaseWorkspace(s)
		_, _ = m.updateIfStatus(s.ID, session.StatusWorking, func(x *session.Session) { x.Status = session.StatusWatching })
		if le := agent.AsLimit(err); le != nil {
			// Not a real failure: hold this agent and retry once it refreshes.
			m.pauseForLimit(le, s.ID, agentName)
			return nil
		}
		return err
	}
	return nil
}

// pollIssues scans every provider for open issues carrying the configured
// label and starts an issue-driven session for any that don't have one yet.
// Lookup is read-first so already-claimed issues don't pay a failed INSERT
// every tick; the unique issue index still makes createIssueSession race-safe
// when two pollers try to claim the same issue at once.
func (m *Manager) pollIssues(ctx context.Context) {
	if m.cfg.IssueLabel == "" {
		return
	}
	for _, prov := range m.registry.All() {
		issues, err := prov.SearchOpenIssuesByLabel(ctx, m.cfg.IssueLabel)
		if err != nil {
			log.Printf("issue search (%s): %v", prov.Name(), err)
			continue
		}
		for _, iss := range issues {
			existing, ok, err := m.store.GetByIssue(prov.Name(), iss.Owner, iss.Repo, iss.Number)
			if err != nil {
				log.Printf("get issue session for %s/%s#%d: %v", iss.Owner, iss.Repo, iss.Number, err)
				continue
			}
			if ok {
				// One session per issue — never create a second. If that
				// session has finished but the issue still carries the label,
				// the earlier label cleanup didn't take; strip it now
				// (idempotent, so retrying every tick until it sticks is safe).
				m.maybeStripStaleIssueLabel(ctx, prov, iss, existing)
				continue
			}

			s, claimed, err := m.createIssueSession(prov, iss)
			if err != nil {
				log.Printf("create issue session for %s/%s#%d: %v", iss.Owner, iss.Repo, iss.Number, err)
				continue
			}
			if claimed {
				m.startInitial(s.ID)
				continue
			}
			// Lost the claim race: another writer inserted first. Re-load for
			// stale-label cleanup (same as the ok path above).
			existing, ok, err = m.store.GetByIssue(prov.Name(), iss.Owner, iss.Repo, iss.Number)
			if err != nil {
				log.Printf("get issue session after claim race for %s/%s#%d: %v", iss.Owner, iss.Repo, iss.Number, err)
				continue
			}
			if !ok {
				log.Printf("issue %s/%s#%d: unique claim failed but no session found", iss.Owner, iss.Repo, iss.Number)
				continue
			}
			m.maybeStripStaleIssueLabel(ctx, prov, iss, existing)
		}
	}
}

// maybeStripStaleIssueLabel removes the trigger label when a finished session
// still owns the issue. Idempotent — safe to call every poll until it sticks.
func (m *Manager) maybeStripStaleIssueLabel(ctx context.Context, prov hosting.Provider, iss session.Issue, existing session.Session) {
	if existing.Status != session.StatusClosed && existing.Status != session.StatusMerged {
		return
	}
	if err := prov.RemoveLabel(ctx, iss.Owner, iss.Repo, iss.Number, m.cfg.IssueLabel); err != nil {
		log.Printf("remove stale label from %s/%s#%d: %v", iss.Owner, iss.Repo, iss.Number, err)
	}
}
