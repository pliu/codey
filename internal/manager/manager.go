// Package manager orchestrates the session lifecycle. A session is stored
// state plus a watcher: workspaces are ephemeral, created per work unit
// (initial implementation, addressing comments, reviewing external commits)
// and deleted afterwards. The underlying Claude Code conversation persists on
// disk (keyed to the workspace path) and is resumed by session ID, so context
// carries across work units and server restarts.
package manager

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"codey.pliu.github.com/internal/agent"
	"codey.pliu.github.com/internal/gitops"
	"codey.pliu.github.com/internal/hosting"
	"codey.pliu.github.com/internal/notify"
	"codey.pliu.github.com/internal/session"
	"codey.pliu.github.com/internal/store"
)

// commentMarker tags every comment/PR body codey posts, so the poller can
// ignore its own output even if author matching fails.
const commentMarker = "<!-- codey -->"

type Config struct {
	Port                 string
	GitHubToken          string
	DataDir              string
	PollInterval         time.Duration
	AgentTimeout         time.Duration
	MaxConsecutiveErrors int
	NotifyAllEvents      bool // deliver all events, not just "needs review"
}

type Manager struct {
	store    store.Store
	registry *hosting.Registry
	agents   *agent.Registry
	notifier notify.Notifier
	cfg      Config
	polling  atomic.Bool
	// runAgentOverride, when non-nil, replaces real agent dispatch — a test
	// seam so tests can stub the coding agent without spawning a CLI.
	runAgentOverride func(ctx context.Context, workdir, prompt, resumeID string) (*agent.Result, error)
}

func New(st store.Store, registry *hosting.Registry, agents *agent.Registry, notifier notify.Notifier, cfg Config) *Manager {
	if notifier == nil {
		notifier = notify.Nop{}
	}
	return &Manager{
		store:    st,
		registry: registry,
		agents:   agents,
		notifier: notifier,
		cfg:      cfg,
	}
}

// runAgent runs one turn of the session's coding agent (or the test override).
func (m *Manager) runAgent(ctx context.Context, s session.Session, workdir, prompt, resumeID string) (*agent.Result, error) {
	if m.runAgentOverride != nil {
		return m.runAgentOverride(ctx, workdir, prompt, resumeID)
	}
	ag, err := m.agents.Get(s.Agent)
	if err != nil {
		return nil, err
	}
	return ag.Run(ctx, workdir, prompt, resumeID)
}

// AgentNames returns the configured agent names. DefaultAgentName returns the
// default. Both back the GET /api/agents endpoint.
func (m *Manager) AgentNames() []string     { return m.agents.Names() }
func (m *Manager) DefaultAgentName() string { return m.agents.Default() }

// emit delivers an event to the global notifier and, if the session has its
// own webhook, to that too. The same "needs review only" policy (unless
// NotifyAllEvents) applies to both.
func (m *Manager) emit(ctx context.Context, s session.Session, typ session.EventType, title, message string) {
	e := session.Event{
		ID:        "ev_" + newID(),
		SessionID: s.ID,
		Type:      typ,
		Title:     title,
		Message:   message,
		PRURL:     s.PRURL,
		CreatedAt: time.Now().UTC(),
	}
	m.notifier.Notify(ctx, e)
	if s.WebhookURL != "" && (m.cfg.NotifyAllEvents || typ.NeedsReview()) {
		notify.NewWebhook(s.WebhookURL).Notify(ctx, e)
	}
}

// provider returns the hosting provider a session was created on.
func (m *Manager) provider(s session.Session) (hosting.Provider, error) {
	name := s.Provider
	if name == "" {
		name = "github" // sessions from before the provider field existed
	}
	return m.registry.Get(name)
}

// CreateParams are the inputs for a new session.
type CreateParams struct {
	RepoURL    string
	Prompt     string
	BaseBranch string
	NewRepo    bool   // create the repository (locally and on GitHub) first
	Private    bool   // visibility when NewRepo is set
	WebhookURL string // optional: deliver this session's events here too
	Agent      string // coding agent name; empty uses the default
}

func (m *Manager) CreateSession(p CreateParams) (session.Session, error) {
	prov, owner, repo, err := m.registry.Resolve(p.RepoURL)
	if err != nil {
		return session.Session{}, err
	}
	if strings.TrimSpace(p.Prompt) == "" {
		return session.Session{}, errors.New("prompt is required")
	}
	if p.WebhookURL != "" && !notify.ValidWebhookURL(p.WebhookURL) {
		return session.Session{}, errors.New("webhook_url must be an http(s) URL")
	}
	ag, err := m.agents.Get(p.Agent)
	if err != nil {
		return session.Session{}, err
	}
	baseBranch := p.BaseBranch
	if p.NewRepo && baseBranch == "" {
		baseBranch = "main"
	}
	id := newID()
	now := time.Now().UTC()
	s := session.Session{
		ID:            id,
		RepoURL:       p.RepoURL,
		Provider:      prov.Name(),
		Agent:         ag.Name(),
		Owner:         owner,
		Repo:          repo,
		NewRepo:       p.NewRepo,
		Private:       p.Private,
		WebhookURL:    p.WebhookURL,
		Prompt:        p.Prompt,
		BaseBranch:    baseBranch,
		Branch:        "codey/" + id,
		Workspace:     filepath.Join(m.cfg.DataDir, "workspaces", id),
		Status:        session.StatusWorking,
		LastCheckedAt: now,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := m.store.Put(s); err != nil {
		return session.Session{}, err
	}
	go m.runInitialTask(id)
	return s, nil
}

// runInitialTask clones the repo, has Claude implement the feature, commits,
// pushes, opens the PR, then releases the workspace and starts watching.
func (m *Manager) runInitialTask(id string) {
	ctx := context.Background()
	fail := func(err error) {
		log.Printf("session %s: initial task failed: %v", id, err)
		_ = m.store.Update(id, func(s *session.Session) {
			s.Status = session.StatusError
			s.Error = gitops.RedactToken(err.Error())
		})
		if cur, ok, _ := m.store.Get(id); ok {
			m.emit(ctx, cur, session.EventError, "Session failed", gitops.RedactToken(err.Error()))
		}
	}

	s, ok, err := m.store.Get(id)
	if err != nil {
		fail(err)
		return
	}
	if !ok {
		return
	}
	prov, err := m.provider(s)
	if err != nil {
		fail(err)
		return
	}
	log.Printf("session %s: implementing %q in %s/%s", id, truncate(s.Prompt, 80), s.Owner, s.Repo)

	// Fresh workspace (also makes restart recovery idempotent).
	if err := os.RemoveAll(s.Workspace); err != nil {
		fail(err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(s.Workspace), 0o755); err != nil {
		fail(err)
		return
	}

	if s.NewRepo {
		// Create the GitHub repo (idempotent), clone it (empty on the first
		// attempt), and initialize the base branch with an empty commit so
		// the PR has something to target. The first content commit on the
		// codey branch is the design doc.
		if err := prov.EnsureRepo(ctx, s.Owner, s.Repo, s.Private); err != nil {
			fail(err)
			return
		}
		if err := gitops.Clone(prov.CloneURL(s.Owner, s.Repo), s.Workspace, ""); err != nil {
			fail(err)
			return
		}
		if gitops.RefExists(s.Workspace, "origin/"+s.BaseBranch) {
			// A previous interrupted attempt already initialized the base.
			if err := gitops.Checkout(s.Workspace, s.BaseBranch); err != nil {
				fail(err)
				return
			}
		} else {
			if err := gitops.CheckoutB(s.Workspace, s.BaseBranch); err != nil {
				fail(err)
				return
			}
			if err := gitops.CommitEmpty(s.Workspace, "Initialize repository"); err != nil {
				fail(err)
				return
			}
			if err := gitops.Push(s.Workspace, s.BaseBranch); err != nil {
				fail(err)
				return
			}
		}
	} else {
		if err := gitops.Clone(prov.CloneURL(s.Owner, s.Repo), s.Workspace, s.BaseBranch); err != nil {
			fail(err)
			return
		}
		if s.BaseBranch == "" {
			base, err := gitops.CurrentBranch(s.Workspace)
			if err != nil {
				fail(err)
				return
			}
			s.BaseBranch = base
			_ = m.store.Update(id, func(x *session.Session) { x.BaseBranch = base })
		}
	}
	if err := gitops.CreateBranch(s.Workspace, s.Branch); err != nil {
		fail(err)
		return
	}

	prompt := implementPrompt(s.Prompt, s.Branch)
	if s.NewRepo {
		prompt = designPrompt(s.Prompt, s.Owner+"/"+s.Repo, s.Branch)
	}
	cctx, cancel := context.WithTimeout(ctx, m.cfg.AgentTimeout)
	defer cancel()
	res, err := m.runAgent(cctx, s, s.Workspace, prompt, "")
	if err != nil {
		fail(err)
		return
	}
	_ = m.store.Update(id, func(x *session.Session) {
		x.AgentSessionID = res.SessionID
		x.TotalCostUSD += res.CostUSD
	})

	title := titleFromPrompt(s.Prompt)
	if s.NewRepo {
		title = "Design: " + title
	}
	changed, err := gitops.HasChanges(s.Workspace)
	if err != nil {
		fail(err)
		return
	}
	if changed {
		if err := gitops.CommitAll(s.Workspace, title); err != nil {
			fail(err)
			return
		}
	}
	// Claude was told not to use git, but count commits ahead of base in case
	// it committed anyway; zero commits and zero changes means nothing to PR.
	ahead, err := gitops.AheadCount(s.Workspace, "origin/"+s.BaseBranch)
	if err != nil {
		fail(err)
		return
	}
	if ahead == 0 {
		fail(fmt.Errorf("claude produced no changes; its report: %s", truncate(res.Result, 500)))
		return
	}
	if err := m.push(prov, s); err != nil {
		fail(err)
		return
	}
	pushedSHA, err := gitops.HeadSHA(s.Workspace)
	if err != nil {
		fail(err)
		return
	}

	body := res.Result + "\n\n" + commentMarker + "\n_Opened by codey session `" + id + "`._"
	num, url, err := prov.CreatePR(ctx, s.Owner, s.Repo, title, body, s.Branch, s.BaseBranch)
	if err != nil {
		fail(err)
		return
	}
	_ = m.store.Update(id, func(x *session.Session) {
		x.PRNumber = num
		x.PRURL = url
		x.Status = session.StatusWatching
		x.LastHeadSHA = pushedSHA
		x.LastCheckedAt = time.Now().UTC()
	})
	m.releaseWorkspace(s)
	s.PRURL = url
	s.PRNumber = num
	kind := "Pull request opened"
	if s.NewRepo {
		kind = "Design proposal opened"
	}
	m.emit(ctx, s, session.EventPROpened,
		fmt.Sprintf("%s: %s/%s #%d", kind, s.Owner, s.Repo, num), title)
	log.Printf("session %s: opened PR #%d %s", id, num, url)
}

// push refreshes the remote URL (in case the provider token rotated) and pushes.
func (m *Manager) push(prov hosting.Provider, s session.Session) error {
	if err := gitops.SetRemote(s.Workspace, prov.CloneURL(s.Owner, s.Repo)); err != nil {
		return err
	}
	return gitops.Push(s.Workspace, s.Branch)
}

// releaseWorkspace deletes the clone; it is recreated on demand for the next
// work unit. Claude Code conversation storage is keyed to the workspace path
// (not its contents), so resuming still works after re-cloning.
func (m *Manager) releaseWorkspace(s session.Session) {
	if err := os.RemoveAll(s.Workspace); err != nil {
		log.Printf("session %s: failed to remove workspace: %v", s.ID, err)
	}
}

// PollOnce checks every watched session for merge/close, new comments, and
// new commits. Overlapping ticks are skipped.
func (m *Manager) PollOnce() {
	if !m.polling.CompareAndSwap(false, true) {
		return
	}
	defer m.polling.Store(false)

	ctx := context.Background()
	sessions, err := m.store.List()
	if err != nil {
		log.Printf("poll: list sessions: %v", err)
		return
	}
	for _, s := range sessions {
		if s.Status != session.StatusWatching || s.PRNumber == 0 {
			continue
		}
		if err := m.checkSession(ctx, s); err != nil {
			log.Printf("session %s: poll error: %v", s.ID, err)
			gaveUp := false
			_ = m.store.Update(s.ID, func(x *session.Session) {
				x.ConsecutiveErrors++
				if x.ConsecutiveErrors >= m.cfg.MaxConsecutiveErrors {
					x.Status = session.StatusError
					x.Error = gitops.RedactToken(err.Error())
					gaveUp = true
				}
			})
			if gaveUp {
				m.emit(ctx, s, session.EventError,
					fmt.Sprintf("Session failed: %s/%s #%d", s.Owner, s.Repo, s.PRNumber),
					gitops.RedactToken(err.Error()))
			}
		} else {
			_ = m.store.Update(s.ID, func(x *session.Session) { x.ConsecutiveErrors = 0 })
		}
	}
}

func (m *Manager) checkSession(ctx context.Context, s session.Session) error {
	prov, err := m.provider(s)
	if err != nil {
		return err
	}
	state, headSHA, err := prov.PRInfo(ctx, s.Owner, s.Repo, s.PRNumber)
	if err != nil {
		return err
	}
	switch state {
	case hosting.PRMerged:
		log.Printf("session %s: PR #%d merged, session done", s.ID, s.PRNumber)
		m.finish(s, session.StatusMerged)
		return nil
	case hosting.PRClosed:
		log.Printf("session %s: PR #%d closed without merge, session done", s.ID, s.PRNumber)
		m.finish(s, session.StatusClosed)
		return nil
	}

	// New comments since the cursor, excluding codey's own. We identify our
	// own comments solely by the marker we stamp into every comment we post
	// (not by author), so a user running codey under their own account still
	// has their comments picked up.
	all, err := prov.ListFeedbackSince(ctx, s.Owner, s.Repo, s.PRNumber, s.LastCheckedAt)
	if err != nil {
		return err
	}
	var feedback []session.Feedback
	for _, f := range all {
		if strings.Contains(f.Body, commentMarker) {
			continue
		}
		feedback = append(feedback, f)
	}

	// New commits since the SHA cursor, excluding our own (self-trigger
	// guard: our pushes also move the head).
	var newCommits []session.Commit
	if headSHA != s.LastHeadSHA && s.LastHeadSHA != "" {
		commits, err := prov.CompareCommits(ctx, s.Owner, s.Repo, s.LastHeadSHA, headSHA)
		if err != nil {
			return err
		}
		for _, c := range commits {
			if c.Committer == gitops.CommitterName {
				continue
			}
			newCommits = append(newCommits, c)
		}
		if len(newCommits) == 0 {
			// Only our own commits (e.g. cursor update lost in a crash after
			// a push); silently advance the cursor.
			_ = m.store.Update(s.ID, func(x *session.Session) { x.LastHeadSHA = headSHA })
			s.LastHeadSHA = headSHA
		}
	}

	if len(feedback) == 0 && len(newCommits) == 0 {
		return nil
	}
	return m.runWorkUnit(ctx, prov, s, feedback, newCommits, headSHA)
}

// runWorkUnit reopens the session for new activity: re-clone the PR branch,
// resume the Claude Code conversation with the new comments and/or commits,
// push any resulting changes, and post Claude's reply on the PR.
func (m *Manager) runWorkUnit(ctx context.Context, prov hosting.Provider, s session.Session, feedback []session.Feedback, newCommits []session.Commit, headSHA string) error {
	log.Printf("session %s: reopening for PR #%d (%d comment(s), %d external commit(s))",
		s.ID, s.PRNumber, len(feedback), len(newCommits))
	_ = m.store.Update(s.ID, func(x *session.Session) { x.Status = session.StatusWorking })
	// On failure, release the workspace and go back to watching; cursors only
	// advance on success, so the next poll retries the same activity.
	revert := func() {
		m.releaseWorkspace(s)
		_ = m.store.Update(s.ID, func(x *session.Session) { x.Status = session.StatusWatching })
	}

	if err := os.RemoveAll(s.Workspace); err != nil {
		revert()
		return err
	}
	if err := gitops.Clone(prov.CloneURL(s.Owner, s.Repo), s.Workspace, s.Branch); err != nil {
		revert()
		return err
	}

	cctx, cancel := context.WithTimeout(ctx, m.cfg.AgentTimeout)
	defer cancel()
	res, err := m.runAgent(cctx, s, s.Workspace, workPrompt(feedback, newCommits, s.LastHeadSHA, headSHA), s.AgentSessionID)
	if err != nil {
		revert()
		return err
	}
	_ = m.store.Update(s.ID, func(x *session.Session) {
		x.AgentSessionID = res.SessionID
		x.TotalCostUSD += res.CostUSD
	})

	changed, err := gitops.HasChanges(s.Workspace)
	if err != nil {
		revert()
		return err
	}
	if changed {
		if err := gitops.CommitAll(s.Workspace, "Address PR feedback"); err != nil {
			revert()
			return err
		}
	}
	newLastHead := headSHA
	ahead, err := gitops.AheadCount(s.Workspace, "origin/"+s.Branch)
	if err == nil && ahead > 0 {
		if err := m.push(prov, s); err != nil {
			revert()
			return err
		}
		if sha, err := gitops.HeadSHA(s.Workspace); err == nil {
			newLastHead = sha
		}
	}

	if err := prov.PostComment(ctx, s.Owner, s.Repo, s.PRNumber, res.Result+"\n\n"+commentMarker); err != nil {
		revert()
		return err
	}

	// Advance cursors. Comments: past the newest one handled (+1s, the API's
	// `since` filter is inclusive at the boundary). Head: what we pushed, or
	// the head we just reviewed.
	newLastChecked := s.LastCheckedAt
	if len(feedback) > 0 {
		newLastChecked = feedback[len(feedback)-1].CreatedAt.Add(time.Second)
	}
	_ = m.store.Update(s.ID, func(x *session.Session) {
		x.Status = session.StatusWatching
		x.LastCheckedAt = newLastChecked
		x.LastHeadSHA = newLastHead
	})
	m.releaseWorkspace(s)
	m.emit(ctx, s, session.EventReplied,
		fmt.Sprintf("Replied on %s/%s #%d", s.Owner, s.Repo, s.PRNumber),
		replySummary(feedback, newCommits))
	log.Printf("session %s: replied on PR #%d", s.ID, s.PRNumber)
	return nil
}

// replySummary describes, for a notification, what a work unit handled.
func replySummary(feedback []session.Feedback, commits []session.Commit) string {
	var parts []string
	if n := len(feedback); n > 0 {
		parts = append(parts, fmt.Sprintf("addressed %d comment(s)", n))
	}
	if n := len(commits); n > 0 {
		parts = append(parts, fmt.Sprintf("reviewed %d new commit(s)", n))
	}
	if len(parts) == 0 {
		return "Posted a reply."
	}
	s := strings.Join(parts, " and ")
	return strings.ToUpper(s[:1]) + s[1:] + "."
}

func (m *Manager) finish(s session.Session, status session.Status) {
	m.releaseWorkspace(s)
	_ = m.store.Update(s.ID, func(x *session.Session) { x.Status = status })
	switch status {
	case session.StatusMerged:
		m.emit(context.Background(), s, session.EventMerged,
			fmt.Sprintf("Merged: %s/%s #%d", s.Owner, s.Repo, s.PRNumber), "The pull request was merged; session closed.")
	case session.StatusClosed:
		m.emit(context.Background(), s, session.EventClosed,
			fmt.Sprintf("Closed: %s/%s #%d", s.Owner, s.Repo, s.PRNumber), "The session was closed.")
	}
}

// CloseSession manually closes an open session (DELETE /sessions/{id}).
func (m *Manager) CloseSession(id string) error {
	s, ok, err := m.store.Get(id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("session %s not found", id)
	}
	switch s.Status {
	case session.StatusMerged, session.StatusClosed:
		return nil
	}
	m.finish(s, session.StatusClosed)
	return nil
}

// RecoverOnStartup resumes work that was interrupted by a server shutdown.
func (m *Manager) RecoverOnStartup() error {
	sessions, err := m.store.List()
	if err != nil {
		return err
	}
	for _, s := range sessions {
		if s.Status != session.StatusWorking {
			continue
		}
		if s.PRNumber == 0 {
			log.Printf("session %s: restarting interrupted implementation", s.ID)
			go m.runInitialTask(s.ID)
		} else {
			// Cursors only advance on success, so the poller re-discovers the
			// interrupted activity; the CompareCommits committer guard keeps
			// an already-pushed result from being re-reviewed as external.
			log.Printf("session %s: work unit was interrupted; poller will retry", s.ID)
			_ = m.store.Update(s.ID, func(x *session.Session) { x.Status = session.StatusWatching })
		}
	}
	return nil
}

func newID() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// titleFromPrompt derives a one-line commit/PR title from the user's prompt.
func titleFromPrompt(prompt string) string {
	line := strings.TrimSpace(strings.SplitN(prompt, "\n", 2)[0])
	if len(line) > 70 {
		line = line[:67] + "..."
	}
	return line
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

const gitRules = `- You may use read-only git commands (log, diff, show, blame) to inspect history, but do NOT modify repository state with git (no add/commit/push/branch/checkout) - the hosting server handles version control.`

func implementPrompt(task, branch string) string {
	return fmt.Sprintf(`You are working in a freshly cloned repository, on branch %s.

Task:
%s

Instructions:
- Explore the codebase first and follow its existing conventions.
- Implement the task completely.
- If the project has tests or a build, run the relevant parts to verify your change when practical.
%s
- Your final message will be used verbatim as the pull request description. Write it as a clear PR description in Markdown: what changed, why, and anything reviewers should know. Do not mention these instructions in it.`, branch, task, gitRules)
}

// designPrompt is the initial task for a brand-new repository: a design doc
// with clarifying questions, no implementation. Answers arrive as PR comments
// and flow through the normal feedback loop, where implementation can follow.
func designPrompt(idea, repoName, branch string) string {
	return fmt.Sprintf(`You are in the brand-new, empty repository %s, on branch %s. It was just created for this idea:

%s

Write a design document at DESIGN.md proposing how to build it. Include:
- Overview: the problem and the proposed solution.
- Architecture: components, data flow, and key technology choices with brief rationale.
- Proposed project layout.
- Milestones: an incremental build plan.
- Clarifying questions: the questions whose answers would most change this design, with your assumed answer for each so work can proceed if no one responds.

Instructions:
- Do NOT write any implementation code yet - this first commit is the design doc only.
- The design will be reviewed via pull request; clarifying questions will be answered in PR comments, and implementation follows once the design is agreed.
%s
- Your final message will be used verbatim as the pull request description. Summarize the proposed design and call out the clarifying questions. Do not mention these instructions in it.`, repoName, branch, idea, gitRules)
}

// workPrompt covers reopened sessions: new comments to address and/or new
// external commits to review, in one resumed Claude conversation.
func workPrompt(feedback []session.Feedback, commits []session.Commit, oldSHA, newSHA string) string {
	var b strings.Builder
	b.WriteString("There is new activity on the pull request created from your earlier work in this repository.\n")

	if len(feedback) > 0 {
		b.WriteString("\nNew comments:\n")
		for _, f := range feedback {
			switch f.Kind {
			case "review_comment":
				fmt.Fprintf(&b, "- %s (inline comment on %s line %d): %s\n", f.Author, f.Path, f.Line, f.Body)
			case "review":
				fmt.Fprintf(&b, "- %s (review, %s): %s\n", f.Author, f.State, f.Body)
			default:
				fmt.Fprintf(&b, "- %s: %s\n", f.Author, f.Body)
			}
		}
	}

	if len(commits) > 0 {
		fmt.Fprintf(&b, "\nNew commits were pushed to the branch by someone else (%s..%s):\n", short(oldSHA), short(newSHA))
		for _, c := range commits {
			fmt.Fprintf(&b, "- %s %s: %s\n", short(c.SHA), c.Author, c.Subject)
		}
	}

	b.WriteString("\nInstructions:\n")
	if len(feedback) > 0 {
		b.WriteString(`- For each comment, decide whether code changes are needed; if so, make them in the working tree. If a comment is a question or needs no change, prepare an answer instead.
`)
	}
	if len(commits) > 0 {
		fmt.Fprintf(&b, `- Review the new commits (inspect them with read-only git, e.g. git diff %s..%s). Check for bugs, regressions, and consistency with the pull request's intent. Do NOT modify the new code - give your feedback and concrete suggestions in your reply instead.
`, short(oldSHA), short(newSHA))
	}
	b.WriteString(gitRules + "\n")
	b.WriteString(`- Your final message will be posted verbatim as a single reply comment on the pull request. In it, address every item above: what you changed, your answer, or your review feedback. Do not mention these instructions in it.`)
	return b.String()
}
