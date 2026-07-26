package manager

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"
	"unicode"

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
	requestedAgent, description := m.issueAgentDirective(iss.Body)
	s := session.Session{
		ID: id,
		// Same lifecycle as prompt-driven sessions (implement → PR → watch).
		// CreateSession sets this; without it Mode is empty and only works
		// because resume/poll treat non-ModeReview as implement.
		Mode:              session.ModeImplement,
		RepoURL:           iss.Owner + "/" + iss.Repo,
		Provider:          prov.Name(),
		Agent:             m.pickAgent(requestedAgent),
		AgentAutoSelected: requestedAgent == "",
		Owner:             iss.Owner,
		Repo:              iss.Repo,
		Prompt:            issueTask(iss.Title, description),
		IssueNumber:       iss.Number,
		IssueURL:          iss.HTMLURL,
		Branch:            "codey/" + id,
		Workspace:         filepath.Join(m.cfg.WorkspaceDir, id),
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

// issueTask is what an issue-driven session is asked to do: the issue's title
// followed by its description. The title is where the request itself often
// lives ("Crash on empty config"), so a prompt built from the description alone
// can be missing the point of the issue entirely; it also gives the resulting
// commit and pull request a real title via titleFromPrompt, instead of the
// first line of the description.
func issueTask(title, description string) string {
	title, description = strings.TrimSpace(title), strings.TrimSpace(description)
	if title == "" {
		return description
	}
	if description == "" {
		return title
	}
	return title + "\n\n" + description
}

// issueAgentDirective recognizes a configured agent name as the first word of
// an issue description. The directive is removed before the title and
// remaining description become the agent prompt.
func (m *Manager) issueAgentDirective(body string) (agentName, remaining string) {
	trimmed := strings.TrimLeftFunc(body, unicode.IsSpace)
	if trimmed == "" {
		return "", body
	}
	word, rest := trimmed, ""
	if i := strings.IndexFunc(trimmed, unicode.IsSpace); i >= 0 {
		word, rest = trimmed[:i], trimmed[i:]
	}
	for _, name := range m.agents.Names() {
		if strings.EqualFold(word, name) {
			return name, strings.TrimLeftFunc(rest, unicode.IsSpace)
		}
	}
	return "", body
}

// handleIssueTurn runs one agent turn for an issue-driven session: clone,
// resume the agent, then either post clarifying questions on the issue (no
// code changes) or open a PR that closes the issue (code changes). handled is
// the issue comments this turn is responding to (nil on the initial pickup),
// used to advance the comment cursor. buildPrompt is called once the workspace
// exists, so the prompt can describe the checkout the agent will find - notably
// the base branch, which is only known after the clone resolves the
// repository's default branch.
func (m *Manager) handleIssueTurn(ctx context.Context, prov hosting.Provider, s session.Session, buildPrompt func(session.Session) string, handled []session.Feedback) (bool, error) {
	if err := freshWorkspace(prov, s, s.BaseBranch); err != nil {
		return false, err
	}
	if s.BaseBranch == "" {
		base, err := gitops.CurrentBranch(s.Workspace)
		if err != nil {
			return false, err
		}
		s.BaseBranch = base
		_, _ = m.updateUnlessTerminal(s.ID, func(x *session.Session) { x.BaseBranch = base })
	}
	if err := gitops.CreateBranch(s.Workspace, s.Branch); err != nil {
		return false, err
	}
	prompt := buildPrompt(s)
	lastCheckedAt := lastCheckedAfterFeedback(s.LastCheckedAt, handled)
	res, _, startupLimit, err := m.runCheckpointableAgentTurn(ctx, prov, s, "issue", prompt, s.AgentSessionID, session.PendingAgentRun{
		Kind:           session.PendingAgentIssue,
		OriginalPrompt: prompt,
		WatchDriven:    handled != nil,
		LastCheckedAt:  lastCheckedAt,
	})
	if err != nil {
		return startupLimit, err
	}
	return false, m.completeIssueTurn(ctx, prov, s, res, lastCheckedAt)
}

func (m *Manager) completeIssueTurn(ctx context.Context, prov hosting.Provider, s session.Session, res *agent.Result, lastCheckedAt time.Time) error {
	title := issueChangeTitle(s)
	ahead, err := commitIfDirty(s.Workspace, title, "origin/"+s.BaseBranch)
	if err != nil {
		return err
	}

	// No changes → the agent is asking for clarification. Post its message on
	// the issue and keep watching the issue for answers.
	if ahead == 0 {
		pending := session.PendingDelivery{
			Kind: session.PendingComment, Body: m.agentReplyBody(s, res.Result),
			LastCheckedAt: lastCheckedAt, Summary: "codey asked clarifying questions on the issue.",
		}
		if err := m.savePendingDelivery(s.ID, res.SessionID, pending); err != nil {
			return err
		}
		s.PendingDelivery = &pending
		return m.deliverPending(ctx, prov, s)
	}

	// Changes → open a PR that auto-closes the issue.
	pushedSHA, err := gitops.HeadSHA(s.Workspace)
	if err != nil {
		return err
	}
	// Closes #N must appear in the PR body for GitHub auto-linking; keep it
	// above the codey marker/footer so it stays a normal prose trailer.
	desc := res.Result + fmt.Sprintf("\n\nCloses #%d", s.IssueNumber)
	body := m.agentPRBody(s, desc, fmt.Sprintf("Opened by codey session `%s` for issue #%d", s.ID, s.IssueNumber))
	pending := session.PendingDelivery{
		Kind: session.PendingOpenPR, Title: title, Body: body,
		HeadSHA: pushedSHA, Push: true,
	}
	if err := m.savePendingDelivery(s.ID, res.SessionID, pending); err != nil {
		return err
	}
	s.PendingDelivery = &pending
	return m.deliverPending(ctx, prov, s)
}

func issueChangeTitle(s session.Session) string {
	if title := titleFromPrompt(s.Prompt); title != "" {
		return title
	}
	return fmt.Sprintf("Address issue #%d", s.IssueNumber)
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
	answers := withoutCodeyComments(all)
	if len(answers) == 0 {
		return nil
	}

	// Launch the answer turn in a goroutine through the agent gate, like a PR
	// work unit: a full slot or usage-limit pause makes this a no-op and the
	// same answers are rediscovered on a later poll (the comment cursor only
	// advances on success).
	m.launch(s.ID, true, isWatching, func(string) {
		m.runIssueTurnTask(ctx, prov, s, answers)
	})
	return nil
}

// runIssueTurnTask runs one asynchronous answer turn for a watched issue
// session. On failure the workspace is released and the session returns to
// watching so a later poll retries the same answers — unless the agent already
// succeeded and only the delivery is pending, which the next poll retries on
// its own.
func (m *Manager) runIssueTurnTask(ctx context.Context, prov hosting.Provider, s session.Session, answers []session.Feedback) {
	log.Printf("session %s: %d new answer(s) on issue %s/%s#%d on agent %q", s.ID, len(answers), s.Owner, s.Repo, s.IssueNumber, m.agentName(s))
	updated, err := m.updateIfStatus(s.ID, session.StatusWatching, func(x *session.Session) { x.Status = session.StatusWorking })
	if err != nil || !updated {
		m.finishWatchTask(s, "issue turn", err)
		return
	}
	_, err = m.handleIssueTurn(ctx, prov, s, func(s session.Session) string {
		return issueFeedbackPrompt(s, answers)
	}, answers)
	if err != nil {
		if cur, ok, _ := m.store.Get(s.ID); !ok || (cur.PendingDelivery == nil && cur.PendingAgentRun == nil) {
			// Leave the comment cursor unadvanced and return to watching so the
			// next tick retries the same answers. (With a pending delivery the
			// agent already succeeded; with a pending agent run it was interrupted:
			// leave either one working for its dedicated retry path.)
			m.releaseWorkspace(s)
			_, _ = m.updateIfStatus(s.ID, session.StatusWorking, func(x *session.Session) { x.Status = session.StatusWatching })
		}
	}
	m.finishWatchTask(s, "issue turn", err)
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
			if !ok {
				_, description := m.issueAgentDirective(iss.Body)
				if strings.TrimSpace(description) == "" {
					m.rejectIssueWithoutDescription(ctx, prov, iss)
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
				// Lost the claim race: another writer inserted first. Re-load
				// its session for the stale-label check below.
				existing, ok, err = m.store.GetByIssue(prov.Name(), iss.Owner, iss.Repo, iss.Number)
				if err != nil || !ok {
					log.Printf("get issue session after claim race for %s/%s#%d: found=%v err=%v", iss.Owner, iss.Repo, iss.Number, ok, err)
					continue
				}
			}
			// One session per issue — never create a second. If that session
			// has finished but the issue still carries the label, the earlier
			// label cleanup didn't take; strip it now (idempotent, so retrying
			// every tick until it sticks is safe).
			m.maybeStripStaleIssueLabel(ctx, prov, iss, existing)
		}
	}
}

// rejectIssueWithoutDescription explains why an issue cannot be acted on and
// removes the trigger label. A user can add a description and reapply the label
// to request another pickup.
func (m *Manager) rejectIssueWithoutDescription(ctx context.Context, prov hosting.Provider, iss session.Issue) {
	msg := fmt.Sprintf("codey didn't create a session because this issue has no description. Add a description with the requested work, then reapply the `%s` label.\n\n%s", m.cfg.IssueLabel, commentMarker)
	if err := prov.PostComment(ctx, iss.Owner, iss.Repo, iss.Number, msg); err != nil {
		log.Printf("issue %s/%s#%d: explain missing description: %v", iss.Owner, iss.Repo, iss.Number, err)
	}
	if err := prov.RemoveLabel(ctx, iss.Owner, iss.Repo, iss.Number, m.cfg.IssueLabel); err != nil {
		log.Printf("issue %s/%s#%d: remove label %q after missing description: %v", iss.Owner, iss.Repo, iss.Number, m.cfg.IssueLabel, err)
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
