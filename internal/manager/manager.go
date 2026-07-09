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
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/gitops"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/notify"
	"github.com/pliu/codey/internal/session"
	"github.com/pliu/codey/internal/store"
)

// commentMarker tags every comment/PR body codey posts, so the poller can
// ignore its own output even if author matching fails.
const commentMarker = "<!-- codey -->"

// reviewerMarker tags comments posted by a session's reviewer agent. It is
// deliberately NOT commentMarker (nor a superstring of it): the poller must
// pick a review up as feedback so the implementing agent addresses it. Its own
// role is loop-bounding — a push made solely in response to reviewer-marked
// feedback is not re-reviewed (see reviewerOnly), so two agents can't
// ping-pong indefinitely.
const reviewerMarker = "<!-- codey-reviewer -->"

// reviewCommentBatchWindow is how long codey waits after the newest inline
// review comment before working on a PR, so a burst of inline comments is
// addressed in a single run instead of one run per comment. Whenever there are
// unprocessed inline comments, the run waits out this window even if regular
// comments or commits are also pending — they're swept up with the batch.
// PRs with no pending inline comments are unaffected. See checkSession.
const reviewCommentBatchWindow = 15 * time.Minute

type Config struct {
	Port                 string
	GitHubToken          string
	DataDir              string
	PollInterval         time.Duration
	AgentTimeout         time.Duration
	MaxConsecutiveErrors int
	IssueLabel           string        // watch issues with this label ("" disables)
	MaxConcurrency       int           // max sessions per agent running at once; 0 = unlimited
	LimitCooldown        time.Duration // pause length when an agent's limit reset time is unknown
	NotifyAllEvents      bool          // deliver all events, not just "needs review"
}

type Manager struct {
	store    store.Store
	registry *hosting.Registry
	agents   *agent.Registry
	notifier notify.Notifier
	cfg      Config
	polling  atomic.Bool
	// gates holds one gate per agent (concurrency cap + usage-limit pause), so
	// each agent's independent token budget is governed on its own.
	gatesMu sync.Mutex
	gates   map[string]*gate
	// initialInflight dedupes initial-task launches (which run in goroutines):
	// without it, CreateSession and a poll tick could start the same one twice.
	initialMu       sync.Mutex
	initialInflight map[string]bool
	// runAgentOverride, when non-nil, replaces real agent dispatch — a test
	// seam so tests can stub the coding agent without spawning a CLI.
	runAgentOverride func(ctx context.Context, workdir, prompt, resumeID string) (*agent.Result, error)
	// randIntn returns a random index in [0,n); it backs random agent selection
	// (pickAgent) and is a seam so tests can make the choice deterministic.
	randIntn func(n int) int
}

func New(st store.Store, registry *hosting.Registry, agents *agent.Registry, notifier notify.Notifier, cfg Config) *Manager {
	if notifier == nil {
		notifier = notify.Nop{}
	}
	return &Manager{
		store:           st,
		registry:        registry,
		agents:          agents,
		notifier:        notifier,
		cfg:             cfg,
		gates:           make(map[string]*gate),
		initialInflight: make(map[string]bool),
		randIntn:        mrand.IntN,
	}
}

// gateFor returns the gate for an agent, creating it on first use. Each agent
// has its own concurrency cap and usage-limit pause.
func (m *Manager) gateFor(agentName string) *gate {
	m.gatesMu.Lock()
	defer m.gatesMu.Unlock()
	g, ok := m.gates[agentName]
	if !ok {
		g = newGate(m.cfg.MaxConcurrency)
		m.gates[agentName] = g
	}
	return g
}

// agentName resolves the agent a session runs on, falling back to the default
// for older sessions stored before the field existed.
func (m *Manager) agentName(s session.Session) string {
	if s.Agent != "" {
		return s.Agent
	}
	return m.agents.Default()
}

// pickAgent resolves the coding agent for a new session. A caller-specified
// agent is honored verbatim. When none is specified, one is chosen at random
// from the agents that are currently available — registered and not paused on a
// usage limit — so sessions spread across the providers that still have budget.
// exclude names an agent to leave out of the random pool (the session's
// reviewer, so the implementer and reviewer stay distinct). If no agent is
// available (all paused or excluded), it falls back to the default. The chosen
// name is stored on the session and reused for every later turn, so a session
// never switches agents mid-flight.
func (m *Manager) pickAgent(requested, exclude string) string {
	if requested != "" {
		return requested
	}
	var available []string
	for _, name := range m.agents.Names() {
		if name == exclude {
			continue
		}
		if _, paused := m.gateFor(name).paused(); !paused {
			available = append(available, name)
		}
	}
	if len(available) == 0 {
		return m.agents.Default()
	}
	return available[m.randIntn(len(available))]
}

// pauseForLimit holds every session on the agent until its usage limit is
// expected to refresh (the reported reset time, or now + LimitCooldown when the
// agent didn't report one). The paused sessions are retried automatically: the
// poll loop relaunches pending initial tasks and rediscovers watched-PR work
// once the pause lifts.
func (m *Manager) pauseForLimit(le *agent.LimitError, sessionID, agentName string) {
	until := le.RetryAt
	if until.IsZero() {
		until = time.Now().Add(m.cfg.LimitCooldown)
	}
	m.gateFor(agentName).pause(until)
	log.Printf("session %s: agent %q hit a usage limit; pausing its sessions until %s",
		sessionID, agentName, until.UTC().Format(time.RFC3339))
}

// handleInitialLimit reacts to a usage limit hit on a session's first run. It
// pauses the throttled agent (like pauseForLimit), then — when the agent was
// auto-selected and no conversation has been established yet — reassigns the
// session to another currently-available agent so the poll loop relaunches it
// there immediately, instead of waiting out the throttle on the chosen agent.
// A user-pinned agent, or a session that already established a conversation, is
// left to wait for its agent to refresh.
func (m *Manager) handleInitialLimit(le *agent.LimitError, s session.Session) {
	current := m.agentName(s)
	m.pauseForLimit(le, s.ID, current)
	if !s.AgentAutoSelected || s.AgentSessionID != "" {
		return
	}
	var available []string
	for _, name := range m.agents.Names() {
		if name == current {
			continue // the agent we just throttled
		}
		if name == s.Reviewer {
			continue // reserved for reviewing; the implementer must differ
		}
		if _, paused := m.gateFor(name).paused(); !paused {
			available = append(available, name)
		}
	}
	if len(available) == 0 {
		return // nothing else free; wait out current's throttle
	}
	next := available[m.randIntn(len(available))]
	_, _ = m.updateUnlessTerminal(s.ID, func(x *session.Session) { x.Agent = next })
	log.Printf("session %s: agent %q throttled on first run; reassigned to available agent %q",
		s.ID, current, next)
}

// runAgent runs one turn of the named coding agent (or the test override) —
// the session's implementing agent or its reviewer.
func (m *Manager) runAgent(ctx context.Context, agentName, workdir, prompt, resumeID string) (*agent.Result, error) {
	if m.runAgentOverride != nil {
		return m.runAgentOverride(ctx, workdir, prompt, resumeID)
	}
	ag, err := m.agents.Get(agentName)
	if err != nil {
		return nil, err
	}
	return ag.Run(ctx, workdir, prompt, resumeID)
}

func recordInteraction(s *session.Session, kind string, started, completed time.Time, res *agent.Result) {
	if completed.Before(started) {
		completed = started
	}
	duration := completed.Sub(started).Seconds()
	cost := 0.0
	if res != nil {
		cost = res.CostUSD
	}
	s.TotalCostUSD += cost
	s.TotalTimeSeconds += duration
	s.Interactions = append(s.Interactions, session.Interaction{
		Kind:            kind,
		CostUSD:         cost,
		DurationSeconds: duration,
		StartedAt:       started,
		CompletedAt:     completed,
	})
}

func isTerminal(st session.Status) bool {
	return st == session.StatusMerged || st == session.StatusClosed
}

func (m *Manager) updateIfStatus(id string, want session.Status, fn func(*session.Session)) (bool, error) {
	updated := false
	err := m.store.Update(id, func(s *session.Session) {
		if s.Status != want {
			return
		}
		fn(s)
		updated = true
	})
	return updated, err
}

func (m *Manager) updateUnlessTerminal(id string, fn func(*session.Session)) (bool, error) {
	updated := false
	err := m.store.Update(id, func(s *session.Session) {
		if isTerminal(s.Status) {
			return
		}
		fn(s)
		updated = true
	})
	return updated, err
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
		IssueURL:  s.IssueURL,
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
	Reviewer   string // optional second agent that reviews codey's pushes; must differ from Agent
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
	// Validate an explicitly requested agent; an empty request is filled by
	// pickAgent (random among the available agents) below.
	if p.Agent != "" {
		if _, err := m.agents.Get(p.Agent); err != nil {
			return session.Session{}, err
		}
	}
	if p.Reviewer != "" {
		if _, err := m.agents.Get(p.Reviewer); err != nil {
			return session.Session{}, err
		}
		// The point of a reviewer is a second pair of eyes; the same agent
		// reviewing its own conversation adds nothing. An empty Agent is safe:
		// pickAgent excludes the reviewer from the random pool.
		if p.Reviewer == p.Agent {
			return session.Session{}, errors.New("reviewer must be a different agent from the coding agent")
		}
	}
	baseBranch := p.BaseBranch
	if p.NewRepo && baseBranch == "" {
		baseBranch = "main"
	}
	id := newID()
	now := time.Now().UTC()
	s := session.Session{
		ID:                id,
		RepoURL:           p.RepoURL,
		Provider:          prov.Name(),
		Agent:             m.pickAgent(p.Agent, p.Reviewer),
		AgentAutoSelected: p.Agent == "",
		Reviewer:          p.Reviewer,
		Owner:             owner,
		Repo:              repo,
		NewRepo:           p.NewRepo,
		Private:           p.Private,
		WebhookURL:        p.WebhookURL,
		Prompt:            p.Prompt,
		BaseBranch:        baseBranch,
		Branch:            "codey/" + id,
		Workspace:         filepath.Join(m.cfg.DataDir, "workspaces", id),
		Status:            session.StatusWorking,
		LastCheckedAt:     now,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := m.store.Put(s); err != nil {
		return session.Session{}, err
	}
	m.startInitial(id)
	return s, nil
}

// startInitial launches the initial implement-and-open-PR task for a pending
// session (status working, no PR yet) when a concurrency slot is free and the
// session's agent is not paused for a usage limit. Otherwise it does nothing:
// the session stays pending and the poll loop relaunches it once a slot frees
// or the pause lifts. The gate also guards against launching the same session
// twice.
func (m *Manager) startInitial(id string) {
	s, ok, err := m.store.Get(id)
	if err != nil || !ok {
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
		m.runInitialTask(id)
	}()
}

// failPoll marks a watched session as failed and notifies. It is used only for
// terminal poll failures — the PR, issue, or repository no longer exists — so
// there is nothing left to watch. Every other poll failure is treated as
// transient and retried (see PollOnce), so a network outage or a GitHub blip
// never lands a just-waiting session in the error state.
func (m *Manager) failPoll(s session.Session, err error) {
	msg := gitops.RedactToken(err.Error())
	updated, _ := m.updateUnlessTerminal(s.ID, func(x *session.Session) {
		x.Status = session.StatusError
		x.Error = msg
	})
	if !updated {
		return
	}
	ref := s.PRNumber
	if ref == 0 {
		ref = s.IssueNumber
	}
	m.emit(context.Background(), s, session.EventError,
		fmt.Sprintf("Session failed: %s/%s #%d", s.Owner, s.Repo, ref), msg)
}

// runInitialTask clones the repo, has Claude implement the feature, commits,
// pushes, opens the PR, then releases the workspace and starts watching.
func (m *Manager) runInitialTask(id string) {
	ctx := context.Background()
	// A failed initial task isn't fatal on the first stumble: leave the session
	// pending (working, no PR) and let the poll loop relaunch it, counting
	// failures until MaxConsecutiveErrors before giving up. This mirrors how the
	// poll loop retries watched-PR work (noteError) and how usage-limit pauses
	// resume, so a transient agent error (e.g. claude exiting 1) gets another
	// shot rather than killing the session outright.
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
			log.Printf("session %s: initial task failed, will retry: %v", id, err)
			return
		}
		log.Printf("session %s: initial task failed, giving up after %d attempts: %v",
			id, m.cfg.MaxConsecutiveErrors, err)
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

	// Issue-driven sessions assess the issue first (clarify or implement);
	// they have their own turn handler.
	if s.IssueNumber != 0 {
		log.Printf("session %s: picking up issue %s/%s#%d on agent %q", id, s.Owner, s.Repo, s.IssueNumber, m.agentName(s))
		if err := m.handleIssueTurn(ctx, prov, s, issuePrompt(s), nil); err != nil {
			if le := agent.AsLimit(err); le != nil {
				// Leave the session pending (working, no PR); the poll loop
				// retries the initial turn once the agent's pause lifts — on a
				// different available agent if this one was auto-selected.
				m.handleInitialLimit(le, s)
				return
			}
			fail(err)
		}
		return
	}

	log.Printf("session %s: implementing %q in %s/%s on agent %q", id, truncate(s.Prompt, 80), s.Owner, s.Repo, m.agentName(s))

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
			_, _ = m.updateUnlessTerminal(id, func(x *session.Session) { x.BaseBranch = base })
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
	started := time.Now().UTC()
	res, err := m.runAgent(cctx, m.agentName(s), s.Workspace, prompt, "")
	completed := time.Now().UTC()
	if err != nil {
		if le := agent.AsLimit(err); le != nil {
			// Leave the session pending (working, no PR); the poll loop retries
			// the initial task once the agent's pause lifts — on a different
			// available agent if this one was auto-selected.
			m.handleInitialLimit(le, s)
			return
		}
		fail(err)
		return
	}
	_, _ = m.updateUnlessTerminal(id, func(x *session.Session) {
		x.AgentSessionID = res.SessionID
		recordInteraction(x, "initial", started, completed, res)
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
	updated, err := m.updateIfStatus(id, session.StatusWorking, func(x *session.Session) {
		x.PRNumber = num
		x.PRURL = url
		x.Status = session.StatusWatching
		x.LastHeadSHA = pushedSHA
		x.LastCheckedAt = time.Now().UTC()
		x.ConsecutiveErrors = 0
	})
	if err != nil {
		fail(err)
		return
	}
	if !updated {
		m.releaseWorkspace(s)
		return
	}
	m.releaseWorkspace(s)
	s.PRURL = url
	s.PRNumber = num
	kind := "Pull request opened"
	if s.NewRepo {
		kind = "Design proposal opened"
	}
	m.emit(ctx, s, session.EventPROpened,
		fmt.Sprintf("%s: %s/%s #%d", kind, s.Owner, s.Repo, num), title)
	log.Printf("session %s: opened PR %s/%s#%d %s", id, s.Owner, s.Repo, num, url)
	m.runReview(ctx, prov, s, "")
}

// createIssueSession starts an issue-driven session for a labeled issue.
func (m *Manager) createIssueSession(prov hosting.Provider, iss session.Issue) (session.Session, error) {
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
		Agent:             m.pickAgent("", ""),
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
		return session.Session{}, err
	}
	log.Printf("session %s: created for issue %s/%s#%d", id, iss.Owner, iss.Repo, iss.Number)
	m.startInitial(id)
	return s, nil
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

	cctx, cancel := context.WithTimeout(ctx, m.cfg.AgentTimeout)
	defer cancel()
	started := time.Now().UTC()
	res, err := m.runAgent(cctx, m.agentName(s), s.Workspace, prompt, s.AgentSessionID)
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
		if err := prov.PostComment(ctx, s.Owner, s.Repo, s.IssueNumber, res.Result+"\n\n"+commentMarker); err != nil {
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
	body := fmt.Sprintf("%s\n\nCloses #%d\n\n%s\n_Opened by codey session `%s` for issue #%d._",
		res.Result, s.IssueNumber, commentMarker, s.ID, s.IssueNumber)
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

	// Discover newly-labeled issues and spin up sessions for them.
	m.pollIssues(ctx)

	sessions, err := m.store.List()
	if err != nil {
		log.Printf("poll: list sessions: %v", err)
		return
	}
	for _, s := range sessions {
		// Relaunch pending initial tasks (freshly created, recovered after a
		// restart, or deferred by a full slot / usage-limit pause). The gate
		// makes this a no-op when there's nothing free to launch; it covers
		// both prompt-driven and issue-driven sessions in their initial turn.
		if s.Status == session.StatusWorking && s.PRNumber == 0 {
			m.startInitial(s.ID)
			continue
		}
		if s.Status != session.StatusWatching {
			continue
		}
		// Don't poll the host for sessions whose agent is paused on a usage
		// limit; the work is rediscovered (cursors don't advance) once the
		// pause lifts.
		if _, paused := m.gateFor(m.agentName(s)).paused(); paused {
			continue
		}
		// A session watches its PR once one exists; before that, an
		// issue-driven session watches the issue for answers.
		var checkErr error
		switch {
		case s.PRNumber != 0:
			checkErr = m.checkSession(ctx, s)
		case s.IssueNumber != 0:
			checkErr = m.checkIssue(ctx, s)
		default:
			continue
		}
		if checkErr != nil {
			if errors.Is(checkErr, hosting.ErrNotFound) {
				// The PR, issue, or repo is gone; watching it can never succeed,
				// so fail the session and surface it.
				log.Printf("session %s: poll error, no longer exists: %v", s.ID, checkErr)
				m.failPoll(s, checkErr)
				continue
			}
			// Any other failure (network outage, rate limit, transient 5xx) is
			// not the session's fault and is assumed to clear on its own: log and
			// retry on the next tick without flipping the session into error. The
			// PR is just waiting; cursors only advance on success, so nothing is
			// lost.
			log.Printf("session %s: poll error, will retry: %v", s.ID, checkErr)
		}
	}
}

// pollIssues scans every provider for open issues carrying the configured
// label and starts an issue-driven session for any that don't have one yet.
func (m *Manager) pollIssues(ctx context.Context) {
	if m.cfg.IssueLabel == "" {
		return
	}
	sessions, err := m.store.List()
	if err != nil {
		log.Printf("issue poll: list sessions: %v", err)
		return
	}
	byIssue := map[string]session.Session{}
	for _, s := range sessions {
		if s.IssueNumber != 0 {
			byIssue[issueKey(s.Provider, s.Owner, s.Repo, s.IssueNumber)] = s
		}
	}
	for _, prov := range m.registry.All() {
		issues, err := prov.SearchOpenIssuesByLabel(ctx, m.cfg.IssueLabel)
		if err != nil {
			log.Printf("issue search (%s): %v", prov.Name(), err)
			continue
		}
		for _, iss := range issues {
			key := issueKey(prov.Name(), iss.Owner, iss.Repo, iss.Number)
			if existing, ok := byIssue[key]; ok {
				// One session per issue — never create a second. If that
				// session has finished but the issue still carries the label,
				// the earlier label cleanup didn't take; strip it now
				// (idempotent, so retrying every tick until it sticks is safe).
				if existing.Status == session.StatusClosed || existing.Status == session.StatusMerged {
					if err := prov.RemoveLabel(ctx, iss.Owner, iss.Repo, iss.Number, m.cfg.IssueLabel); err != nil {
						log.Printf("remove stale label from %s/%s#%d: %v", iss.Owner, iss.Repo, iss.Number, err)
					}
				}
				continue
			}
			byIssue[key] = session.Session{IssueNumber: iss.Number} // mark seen within this tick
			if _, err := m.createIssueSession(prov, iss); err != nil {
				log.Printf("create issue session for %s/%s#%d: %v", iss.Owner, iss.Repo, iss.Number, err)
			}
		}
	}
}

func issueKey(provider, owner, repo string, number int) string {
	return fmt.Sprintf("%s:%s/%s#%d", provider, owner, repo, number)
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
		log.Printf("session %s: PR %s/%s#%d merged, session done", s.ID, s.Owner, s.Repo, s.PRNumber)
		m.finish(s, session.StatusMerged)
		return nil
	case hosting.PRClosed:
		log.Printf("session %s: PR %s/%s#%d closed without merge, session done", s.ID, s.Owner, s.Repo, s.PRNumber)
		if s.IssueNumber != 0 {
			m.releaseIssue(ctx, prov, s, fmt.Sprintf(
				"codey's pull request (#%d) was closed without merging, so I've removed the `%s` label and won't take further action on this issue.",
				s.PRNumber, m.cfg.IssueLabel))
		}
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
			_, _ = m.updateUnlessTerminal(s.ID, func(x *session.Session) { x.LastHeadSHA = headSHA })
			s.LastHeadSHA = headSHA
		}
	}

	if len(feedback) == 0 && len(newCommits) == 0 {
		return nil
	}

	// Batch inline review comments: hold while a burst is still arriving (see
	// reviewBatchWait). Cursors only advance on a completed work unit, so
	// returning here just defers — the same feedback is re-fetched on each poll
	// until the window passes.
	if wait := reviewBatchWait(feedback, time.Now()); wait > 0 {
		log.Printf("session %s: PR %s/%s#%d holding %s after newest inline comment to batch review feedback",
			s.ID, s.Owner, s.Repo, s.PRNumber, wait.Round(time.Second))
		return nil
	}

	// Gate the work unit: skip (and retry on a later poll, since cursors only
	// advance on success) when no concurrency slot is free or the agent is
	// paused for a usage limit. The work unit runs inline, so it counts against
	// the cap alongside any initial tasks running in goroutines.
	agentName := m.agentName(s)
	g := m.gateFor(agentName)
	if !g.acquire() {
		return nil
	}
	defer g.release()
	if err := m.runWorkUnit(ctx, prov, s, feedback, newCommits, headSHA); err != nil {
		if le := agent.AsLimit(err); le != nil {
			// Not a real failure: hold this agent and retry once it refreshes.
			m.pauseForLimit(le, s.ID, agentName)
			return nil
		}
		return err
	}
	return nil
}

// runWorkUnit reopens the session for new activity: re-clone the PR branch,
// resume the Claude Code conversation with the new comments and/or commits,
// push any resulting changes, and post Claude's reply on the PR.
func (m *Manager) runWorkUnit(ctx context.Context, prov hosting.Provider, s session.Session, feedback []session.Feedback, newCommits []session.Commit, headSHA string) error {
	log.Printf("session %s: reopening for PR %s/%s#%d on agent %q (%d comment(s), %d external commit(s))",
		s.ID, s.Owner, s.Repo, s.PRNumber, m.agentName(s), len(feedback), len(newCommits))
	updated, err := m.updateIfStatus(s.ID, session.StatusWatching, func(x *session.Session) { x.Status = session.StatusWorking })
	if err != nil || !updated {
		return err
	}
	// On failure, release the workspace and go back to watching; cursors only
	// advance on success, so the next poll retries the same activity.
	revert := func() {
		m.releaseWorkspace(s)
		_, _ = m.updateIfStatus(s.ID, session.StatusWorking, func(x *session.Session) { x.Status = session.StatusWatching })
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
	started := time.Now().UTC()
	res, err := m.runAgent(cctx, m.agentName(s), s.Workspace, workPrompt(feedback, newCommits, s.LastHeadSHA, headSHA), s.AgentSessionID)
	completed := time.Now().UTC()
	if err != nil {
		revert()
		return err
	}
	_, _ = m.updateUnlessTerminal(s.ID, func(x *session.Session) {
		x.AgentSessionID = res.SessionID
		recordInteraction(x, "feedback", started, completed, res)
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
	updated, err = m.updateIfStatus(s.ID, session.StatusWorking, func(x *session.Session) {
		x.Status = session.StatusWatching
		x.LastCheckedAt = newLastChecked
		x.LastHeadSHA = newLastHead
	})
	if err != nil {
		revert()
		return err
	}
	m.releaseWorkspace(s)
	if !updated {
		return nil
	}
	m.emit(ctx, s, session.EventReplied,
		fmt.Sprintf("Replied on %s/%s #%d", s.Owner, s.Repo, s.PRNumber),
		replySummary(feedback, newCommits))
	log.Printf("session %s: replied on PR %s/%s#%d", s.ID, s.Owner, s.Repo, s.PRNumber)
	// A push gets a cross-agent review of the newly pushed commits — unless the
	// push only addressed the reviewer's own feedback (see reviewerOnly), which
	// caps the automatic back-and-forth at one round per human interaction.
	if newLastHead != headSHA && !reviewerOnly(feedback) {
		m.runReview(ctx, prov, s, headSHA)
	}
	return nil
}

// reviewerOnly reports whether every piece of feedback came from the session's
// reviewer agent (recognized by the marker stamped into review comments). Such
// a work unit's push is not re-reviewed automatically: the reviewer already
// had its say, and re-reviewing every fix would let the two agents ping-pong
// without bound. The next human comment restarts the cycle.
func reviewerOnly(feedback []session.Feedback) bool {
	if len(feedback) == 0 {
		return false
	}
	for _, f := range feedback {
		if !strings.Contains(f.Body, reviewerMarker) {
			return false
		}
	}
	return true
}

// runReview has the session's reviewer agent — a second, independent agent —
// review codey's own push and post its findings as a PR comment. oldSHA bounds
// the review to the newly pushed commits; empty means the whole PR diff (the
// initial review). The reviewer keeps its own conversation (ReviewerSessionID)
// and its own workspace clone, so its context never mixes with the
// implementing agent's. The comment is stamped with reviewerMarker, not
// commentMarker, so the poller picks it up as feedback and the implementing
// agent addresses it on the next tick. Best-effort: the implementing work
// already succeeded and its cursors advanced, so a review failure is only
// logged (a usage limit still pauses the reviewer's gate) — the next push gets
// a fresh chance. No event is emitted; the implementing agent's follow-up
// reply emits one.
func (m *Manager) runReview(ctx context.Context, prov hosting.Provider, s session.Session, oldSHA string) {
	if s.Reviewer == "" {
		return
	}
	g := m.gateFor(s.Reviewer)
	if !g.acquire() {
		log.Printf("session %s: reviewer %q is at capacity or paused; skipping review", s.ID, s.Reviewer)
		return
	}
	defer g.release()

	workdir := s.Workspace + "-review"
	if err := os.RemoveAll(workdir); err != nil {
		log.Printf("session %s: review skipped: %v", s.ID, err)
		return
	}
	defer os.RemoveAll(workdir)
	if err := gitops.Clone(prov.CloneURL(s.Owner, s.Repo), workdir, s.Branch); err != nil {
		log.Printf("session %s: review skipped, clone failed: %v", s.ID, gitops.RedactToken(err.Error()))
		return
	}

	log.Printf("session %s: reviewer %q reviewing PR %s/%s#%d", s.ID, s.Reviewer, s.Owner, s.Repo, s.PRNumber)
	cctx, cancel := context.WithTimeout(ctx, m.cfg.AgentTimeout)
	defer cancel()
	started := time.Now().UTC()
	res, err := m.runAgent(cctx, s.Reviewer, workdir, reviewPrompt(s.Prompt, s.BaseBranch, oldSHA), s.ReviewerSessionID)
	completed := time.Now().UTC()
	if err != nil {
		if le := agent.AsLimit(err); le != nil {
			m.pauseForLimit(le, s.ID, s.Reviewer)
			return
		}
		log.Printf("session %s: review by %q failed: %v", s.ID, s.Reviewer, gitops.RedactToken(err.Error()))
		return
	}
	_, _ = m.updateUnlessTerminal(s.ID, func(x *session.Session) {
		x.ReviewerSessionID = res.SessionID
		recordInteraction(x, "review", started, completed, res)
	})

	body := res.Result + "\n\n" + reviewerMarker + "\n_Review by `" + s.Reviewer + "` for codey session `" + s.ID + "`._"
	if err := prov.PostComment(ctx, s.Owner, s.Repo, s.PRNumber, body); err != nil {
		log.Printf("session %s: post review comment: %v", s.ID, err)
		return
	}
	log.Printf("session %s: reviewer %q posted a review on PR %s/%s#%d", s.ID, s.Reviewer, s.Owner, s.Repo, s.PRNumber)
}

// reviewBatchWait returns how much longer a PR's pending feedback should be
// held before working on it, to batch a burst of inline review comments into a
// single run. It is the time left in reviewCommentBatchWindow measured from the
// newest inline (KindReviewComment) comment; a value <= 0 means proceed now.
// Feedback with no inline comments is never held, so regular comments and
// commits are unaffected — though any pending inline comment holds the whole
// batch, sweeping them up once the window elapses.
func reviewBatchWait(feedback []session.Feedback, now time.Time) time.Duration {
	var newest time.Time
	for _, f := range feedback {
		if f.Kind == session.KindReviewComment && f.CreatedAt.After(newest) {
			newest = f.CreatedAt
		}
	}
	if newest.IsZero() {
		return 0
	}
	return reviewCommentBatchWindow - now.Sub(newest)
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

// Rerun revives a session that gave up (status error), clearing the error and
// putting it back into the poll loop's retry path. It's the manual companion to
// the automatic retry: triggered from the web UI or a Discord slash command for
// a session that exhausted MaxConsecutiveErrors. Sessions that aren't in the
// error state (still working, watching, merged, or closed) are left untouched.
func (m *Manager) Rerun(id string) error {
	s, ok, err := m.store.Get(id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("session %s not found", id)
	}
	if s.Status != session.StatusError {
		return fmt.Errorf("session %s is %s, not error; nothing to rerun", id, s.Status)
	}
	startInitial := false
	updated, err := m.updateIfStatus(id, session.StatusError, func(x *session.Session) {
		x.ConsecutiveErrors = 0
		x.Error = ""
		switch {
		case x.PRNumber != 0:
			x.Status = session.StatusWatching
		case x.IssueNumber != 0 && x.AgentSessionID != "":
			x.Status = session.StatusWatching
		default:
			x.Status = session.StatusWorking
			startInitial = true
		}
	})
	if err != nil {
		return err
	}
	if !updated {
		cur, ok, err := m.store.Get(id)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("session %s not found", id)
		}
		return fmt.Errorf("session %s is %s, not error; nothing to rerun", id, cur.Status)
	}
	log.Printf("session %s: manual rerun requested", id)
	if startInitial {
		log.Printf("session %s: (re)starting initial task", id)
		m.startInitial(id)
	} else {
		log.Printf("session %s: resuming via watching", id)
	}
	return nil
}

// resume re-pends a session into the poll loop's work path based on how far it
// got. A session that already opened a PR, or an issue session that already ran
// a turn, goes back to watching — the poller re-discovers the activity it
// failed on, since cursors only advance on success. One that never produced
// output restarts its initial task from scratch. Shared by startup recovery and
// the manual rerun.
func (m *Manager) resume(s session.Session) {
	switch {
	case s.PRNumber != 0:
		log.Printf("session %s: resuming work unit via watching", s.ID)
		_, _ = m.updateIfStatus(s.ID, s.Status, func(x *session.Session) { x.Status = session.StatusWatching })
	case s.IssueNumber != 0 && s.AgentSessionID != "":
		log.Printf("session %s: resuming issue turn via watching", s.ID)
		_, _ = m.updateIfStatus(s.ID, s.Status, func(x *session.Session) { x.Status = session.StatusWatching })
	default:
		log.Printf("session %s: (re)starting initial task", s.ID)
		updated, _ := m.updateIfStatus(s.ID, s.Status, func(x *session.Session) { x.Status = session.StatusWorking })
		if updated {
			m.startInitial(s.ID)
		}
	}
}

// CloseSession manually closes an open session (DELETE /sessions/{id}). The PR
// is left as-is — codey just stops watching it — but an issue-driven session's
// triggering issue is released (label removed) so it isn't re-picked up. The
// issue cleanup is best-effort — failures are logged, not surfaced — so the
// session always closes even if the provider is unreachable.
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
	// Flip to closed before the (network-bound) issue release below, so the poll
	// loop won't pick the session up and start a fresh work unit on it while the
	// GitHub calls are in flight — it only acts on watching sessions.
	m.finish(s, session.StatusClosed)
	if s.IssueNumber != 0 {
		if prov, err := m.provider(s); err != nil {
			log.Printf("session %s: issue release skipped, provider unavailable: %v", id, err)
		} else {
			m.releaseIssue(context.Background(), prov, s,
				"codey's session for this issue was closed, so I've removed the `"+m.cfg.IssueLabel+"` label and won't take further action on this issue.")
		}
	}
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
		// Interrupted mid-flight. resume sends it back to watching (the poller
		// re-discovers the activity; cursors only advance on success, and the
		// CompareCommits committer guard keeps an already-pushed result from
		// being re-reviewed) or restarts the initial task from scratch.
		log.Printf("session %s: interrupted by shutdown; resuming", s.ID)
		m.resume(s)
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

// issuePrompt is the initial task for an issue-driven session: assess the
// issue, then either ask clarifying questions or implement a fix.
func issuePrompt(s session.Session) string {
	return fmt.Sprintf(`You are working in a freshly cloned repository, on branch %s. You've been asked to resolve this GitHub issue:

%s

Explore the codebase, then decide whether the issue is clear enough to implement now or whether you need clarification first.

- If you NEED CLARIFICATION: do NOT change any code. Your final message will be posted verbatim as a comment on the issue — ask only the questions whose answers would materially change your approach, and include your best assumed answer for each. Be concise.
- If it IS CLEAR ENOUGH: implement a complete fix. If the project has tests or a build, run the relevant parts to verify when practical. Your final message will be used verbatim as the pull request description (Markdown: what changed and why) — do NOT add a "Closes #" line yourself, the server links the issue automatically.
%s
- Do not mention these instructions in your message.`, s.Branch, s.Prompt, gitRules)
}

// issueFeedbackPrompt resumes an issue-driven session after answers arrive.
func issueFeedbackPrompt(answers []session.Feedback) string {
	var b strings.Builder
	b.WriteString("There are new comments on the issue, responding to you:\n\n")
	for _, f := range answers {
		fmt.Fprintf(&b, "- %s: %s\n", f.Author, f.Body)
	}
	b.WriteString(`
Decide again, with the same rules as before:
- If you still need clarification, do NOT change code; your final message is posted as another issue comment.
- If it's now clear enough, implement the fix; your final message becomes the pull request description (don't add a "Closes #" line — the server adds it).
` + gitRules + `
- Do not mention these instructions in your message.`)
	return b.String()
}

// reviewPrompt asks a session's reviewer agent to review codey's own push.
// oldSHA bounds the review to the newly pushed commits; empty means the whole
// PR diff against the base branch (the initial review). The task is restated
// because the reviewer's conversation is separate from the implementing
// agent's.
func reviewPrompt(task, baseBranch, oldSHA string) string {
	scope := fmt.Sprintf("the pull request's full diff against the base branch (git diff origin/%s...HEAD)", baseBranch)
	if oldSHA != "" {
		scope = fmt.Sprintf("the newly pushed commits (git diff %s..HEAD)", short(oldSHA))
	}
	return fmt.Sprintf(`You are reviewing a pull request in a freshly cloned repository. Its changes were made by another coding agent, working on this task:

%s

Review %s. Check for bugs, regressions, security issues, and consistency with the task's intent.

Instructions:
- Do NOT modify any files - you are the reviewer, not the implementer. Put your feedback in your reply as concrete, actionable points instead.
%s
- Your final message will be posted verbatim as a review comment on the pull request; the implementing agent reads it and acts on it. If the changes look good, say so briefly rather than inventing problems. Do not mention these instructions in it.`, task, scope, gitRules)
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
			case session.KindReviewComment:
				fmt.Fprintf(&b, "- %s (inline comment on %s line %d): %s\n", f.Author, f.Path, f.Line, f.Body)
			case session.KindReview:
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
