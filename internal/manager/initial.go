package manager

import (
	"context"
	"fmt"
	"log"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/gitops"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
	"github.com/pliu/codey/internal/textutil"
)

// This file is the first turn of a session: get a workspace, have the agent do
// the work, open the pull request. Everything after that is a resumed turn and
// belongs to poll.go (pull request activity), issues.go (issue answers), or
// review.go (one-shot reviews).

// startInitial launches the initial implement-and-open-PR task for a pending
// session (status working, no PR yet).
func (m *Manager) startInitial(id string) {
	m.launch(id, true, initialTaskReady, m.runInitialTask)
}

func initialTaskReady(s session.Session) bool {
	return s.Status == session.StatusWorking && nextSessionAction(s) == actionRunInitial
}

// runInitialTask clones the repo, has the coding agent implement the feature,
// commits, pushes, opens the PR, then releases the workspace and starts
// watching. An issue-driven session on an initialized repository takes a
// different first turn - it assesses the issue before writing anything - and
// hands off to handleIssueTurn.
func (m *Manager) runInitialTask(id string) {
	ctx := context.Background()
	fail := func(err error) { m.failTask(ctx, id, "initial task", "Session failed", err) }

	s, ok, err := m.store.Get(id)
	if err != nil {
		fail(err)
		return
	}
	// A previous task can finish after polling or launch read the session.
	// Recheck before replacing the workspace or invoking the agent.
	if !ok || !initialTaskReady(s) {
		return
	}
	prov, err := m.provider(s)
	if err != nil {
		fail(err)
		return
	}

	proceed, err := m.promoteEmptyRepoIssue(prov, &s)
	if err != nil {
		fail(err)
		return
	}
	if !proceed {
		return
	}

	// Issue-driven sessions on initialized repositories assess the issue first
	// (clarify or implement); they have their own turn handler.
	if s.IssueNumber != 0 && !s.NewRepo {
		log.Printf("session %s: picking up issue %s/%s#%d on agent %q", id, s.Owner, s.Repo, s.IssueNumber, m.agentName(s))
		startupLimit, err := m.handleIssueTurn(ctx, prov, s, issuePrompt, nil)
		if err != nil {
			if le := agent.AsLimit(err); le != nil {
				m.handleAgentLimit(le, s, startupLimit)
				return
			}
			fail(err)
		}
		return
	}

	log.Printf("session %s: implementing %q in %s/%s on agent %q", id, textutil.Truncate(s.Prompt, 80), s.Owner, s.Repo, m.agentName(s))

	if err := m.prepareInitialWorkspace(ctx, prov, &s); err != nil {
		fail(err)
		return
	}

	prompt := implementPrompt(s)
	if s.NewRepo {
		prompt = designPrompt(s.Prompt, s.Owner+"/"+s.Repo, s.Branch)
	}
	res, _, startupLimit, err := m.runCheckpointableAgentTurn(ctx, prov, s, "initial", prompt, "", session.PendingAgentRun{
		Kind: session.PendingAgentInitial, OriginalPrompt: prompt,
	})
	if err != nil {
		if le := agent.AsLimit(err); le != nil {
			m.handleAgentLimit(le, s, startupLimit)
			return
		}
		fail(err)
		return
	}
	if err := m.completeInitialTurn(ctx, prov, s, res); err != nil {
		fail(err)
	}
}

// promoteEmptyRepoIssue moves an issue-driven session onto the new-repo design
// flow when its repository turns out to have no commits: an issue on an empty
// repository is the issue-driven equivalent of the UI's "create new repo"
// request. The promotion is persisted before anything is bootstrapped, so
// retries and startup recovery stay on the design-first path once main exists.
// proceed is false when the session went terminal under us, which is the
// caller's cue to stop without failing anything.
func (m *Manager) promoteEmptyRepoIssue(prov hosting.Provider, s *session.Session) (proceed bool, err error) {
	if s.IssueNumber == 0 || s.NewRepo {
		return true, nil
	}
	empty, err := gitops.RemoteIsEmpty(prov.CloneURL(s.Owner, s.Repo))
	if err != nil || !empty {
		return err == nil, err
	}
	updated, err := m.updateUnlessTerminal(s.ID, func(x *session.Session) {
		x.NewRepo = true
		x.BaseBranch = "main"
	})
	if err != nil {
		return false, err
	}
	if !updated {
		return false, nil
	}
	s.NewRepo = true
	s.BaseBranch = "main"
	log.Printf("session %s: issue %s/%s#%d is on an empty repository; using the new-repo design flow",
		s.ID, s.Owner, s.Repo, s.IssueNumber)
	return true, nil
}

// prepareInitialWorkspace gives the agent a clean checkout to work in: a fresh
// clone (bootstrapping the repository first if this session is creating it) on
// the session's own branch.
func (m *Manager) prepareInitialWorkspace(ctx context.Context, prov hosting.Provider, s *session.Session) error {
	if err := clearWorkspace(*s); err != nil {
		return err
	}
	if s.NewRepo {
		if err := m.bootstrapNewRepo(ctx, prov, *s); err != nil {
			return err
		}
	} else if err := m.cloneForInitialTurn(prov, s); err != nil {
		return err
	}
	return gitops.CreateBranch(s.Workspace, s.Branch)
}

// bootstrapNewRepo creates the repository (idempotent), clones it (empty on the
// first attempt), and initializes the base branch with an empty commit so the
// pull request has something to target. The first content commit on the codey
// branch is the design doc.
func (m *Manager) bootstrapNewRepo(ctx context.Context, prov hosting.Provider, s session.Session) error {
	if err := prov.EnsureRepo(ctx, s.Owner, s.Repo, s.Private); err != nil {
		return err
	}
	if err := gitops.Clone(prov.CloneURL(s.Owner, s.Repo), s.Workspace, ""); err != nil {
		return err
	}
	if gitops.RefExists(s.Workspace, "origin/"+s.BaseBranch) {
		// A previous interrupted attempt already initialized the base.
		return gitops.Checkout(s.Workspace, s.BaseBranch)
	}
	if err := gitops.CheckoutB(s.Workspace, s.BaseBranch); err != nil {
		return err
	}
	if err := gitops.CommitEmpty(s.Workspace, "Initialize repository"); err != nil {
		return err
	}
	return gitops.Push(s.Workspace, s.BaseBranch)
}

// cloneForInitialTurn clones an existing repository, resolving and persisting
// the base branch when the caller didn't name one: the clone is what reveals
// the repository's default branch, and every later turn needs that recorded
// (it is what the work is diffed and merged against).
func (m *Manager) cloneForInitialTurn(prov hosting.Provider, s *session.Session) error {
	if err := gitops.Clone(prov.CloneURL(s.Owner, s.Repo), s.Workspace, s.BaseBranch); err != nil {
		return err
	}
	if s.BaseBranch != "" {
		return nil
	}
	base, err := gitops.CurrentBranch(s.Workspace)
	if err != nil {
		return err
	}
	s.BaseBranch = base
	m.updateBestEffort(s.ID, "record base branch", func(x *session.Session) { x.BaseBranch = base })
	return nil
}

// completeInitialTurn turns the agent's finished work into a pull request:
// commit whatever it left in the working tree, then hand the push and the PR
// creation to the durable delivery path.
func (m *Manager) completeInitialTurn(ctx context.Context, prov hosting.Provider, s session.Session, res *agent.Result) error {
	title := titleFromPrompt(s.Prompt)
	if s.NewRepo {
		title = "Design: " + title
	}
	// Agents are told not to use git, but count commits ahead of base in case
	// they committed anyway; zero commits and zero changes means nothing to PR.
	ahead, err := commitIfDirty(s.Workspace, title, "origin/"+s.BaseBranch)
	if err != nil {
		return err
	}
	if ahead == 0 {
		return fmt.Errorf("agent produced no changes; its report: %s", textutil.Truncate(res.Result, 500))
	}
	return m.openPullRequest(ctx, prov, s, res, title)
}

// openPullRequest turns a turn's committed work into a pull request: the
// agent's final message becomes the description, an issue-driven session's
// gets the Closes trailer GitHub links on, and the push and PR creation go
// through the durable delivery path. Shared by the initial implement turn and
// an issue turn that decided to implement.
func (m *Manager) openPullRequest(ctx context.Context, prov hosting.Provider, s session.Session, res *agent.Result, title string) error {
	pushedSHA, err := gitops.HeadSHA(s.Workspace)
	if err != nil {
		return err
	}
	desc := res.Result
	footer := "Opened by codey session `" + s.ID + "`"
	if s.IssueNumber != 0 {
		// Closes #N must appear in the PR body for GitHub auto-linking; it
		// stays above the codey marker/footer as a normal prose trailer.
		desc += fmt.Sprintf("\n\nCloses #%d", s.IssueNumber)
		footer += fmt.Sprintf(" for issue #%d", s.IssueNumber)
	}
	pending := session.PendingDelivery{
		Kind: session.PendingOpenPR, Title: title, Body: m.agentPRBody(s, desc, footer),
		HeadSHA: pushedSHA, Push: true,
	}
	if err := m.savePendingDelivery(s.ID, res.SessionID, pending); err != nil {
		return err
	}
	s.PendingDelivery = &pending
	return m.deliverPending(ctx, prov, s)
}
