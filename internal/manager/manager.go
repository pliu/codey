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
	"encoding/json"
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

// reviewCommentBatchWindow is how long codey waits after the newest inline
// review comment before working on a PR, so a burst of inline comments is
// addressed in a single run instead of one run per comment. Whenever there are
// unprocessed inline comments, the run waits out this window even if regular
// comments or commits are also pending — they're swept up with the batch.
// PRs with no pending inline comments are unaffected. See checkSession.
const reviewCommentBatchWindow = 15 * time.Minute

const (
	prReviewCursorKey = "pr_review_trigger_cursor"
	prReviewLag       = 5 * time.Minute
)

// prReviewBackfillSince is used when no discovery cursor exists yet: scan
// essentially all history, claim matching trigger comments, then lock the
// cursor to "now". GitHub rejects year-0001 timestamps, so pick a date before
// public GitHub issues existed. A var so tests can shrink the window if needed.
var prReviewBackfillSince = time.Date(2008, 1, 1, 0, 0, 0, 0, time.UTC)

var retryablePushInitialBackoff = time.Second
var retryablePushMaxBackoff = time.Minute

type Config struct {
	Port                 string
	GitHubToken          string
	DataDir              string
	PollInterval         time.Duration
	AgentTimeout         time.Duration
	MaxConsecutiveErrors int
	IssueLabel           string        // watch issues with this label ("" disables)
	PRReviewTrigger      string        // top-level PR comment trigger ("" disables)
	PRReviewAuthor       string        // GitHub login allowed to trigger PR reviews ("" = authenticated user)
	MaxConcurrency       int           // max sessions per agent running at once; 0 = unlimited
	LimitCooldown        time.Duration // pause length when an agent's limit reset time is unknown
	NotifyAllEvents      bool          // deliver all events, not just attention-needed events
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
	// initialInflight tracks async tasks (initial implement, PR review, and
	// watching work units / issue turns). It dedupes launches and lets the poll
	// loop distinguish an in-flight task from an orphaned working claim that
	// needs releaseToWatching recovery.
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

// agentReplyBody formats an agent-authored issue or PR conversation reply.
// Naming the agent in the visible footer makes the author clear when sessions
// are distributed across multiple providers. The marker remains in every
// reply so the poller can filter codey's own comments.
func (m *Manager) agentReplyBody(s session.Session, body string) string {
	return fmt.Sprintf("%s\n\n%s\n_Reply by `%s`._", body, commentMarker, m.agentName(s))
}

// agentPRBody formats the pull request description from the agent's final
// message. Like agentReplyBody, it names the agent so the PR conversation
// (whose first post is the description) shows who implemented the change.
func (m *Manager) agentPRBody(s session.Session, body, footer string) string {
	return fmt.Sprintf("%s\n\n%s\n_%s via `%s`._", body, commentMarker, footer, m.agentName(s))
}

// agentReviewBody formats the conversation-level summary of a one-shot pull
// request review. The visible footer identifies which agent performed the
// review, while the hidden marker preserves restart-safe deduplication.
func (m *Manager) agentReviewBody(s session.Session, body string) string {
	return fmt.Sprintf("%s\n\n%s\n_Review by `%s`._", strings.TrimSpace(body), reviewMarker(s), m.agentName(s))
}

// pickAgent resolves the coding agent for a new session. A caller-specified
// agent is honored verbatim. When none is specified, one is chosen at random
// from the agents that are currently available — registered and not paused on a
// usage limit — so sessions spread across the providers that still have budget.
// If no agent is available (all paused), it falls back to the default. The
// chosen name is stored on the session and reused for every later turn, so a
// session never switches agents mid-flight.
func (m *Manager) pickAgent(requested string) string {
	if requested != "" {
		return requested
	}
	var available []string
	for _, name := range m.agents.Names() {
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
	return st == session.StatusMerged || st == session.StatusClosed || st == session.StatusReviewed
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
// own webhook, to that too. The same "attention needed only" policy (unless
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
	if s.WebhookURL != "" && (m.cfg.NotifyAllEvents || typ.NeedsAttention()) {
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
	// Validate an explicitly requested agent; an empty request is filled by
	// pickAgent (random among the available agents) below.
	if p.Agent != "" {
		if _, err := m.agents.Get(p.Agent); err != nil {
			return session.Session{}, err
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
		Mode:              session.ModeImplement,
		RepoURL:           p.RepoURL,
		Provider:          prov.Name(),
		Agent:             m.pickAgent(p.Agent),
		AgentAutoSelected: p.Agent == "",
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
	res, err := m.runAgent(cctx, s, s.Workspace, prompt, "")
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

	body := m.agentPRBody(s, res.Result, "Opened by codey session `"+id+"`")
	num, url, err := prov.CreatePR(ctx, s.Owner, s.Repo, title, body, s.Branch, s.BaseBranch)
	if err != nil {
		fail(err)
		return
	}
	// Stay working through cleanup + emit so a concurrent poll cannot act on
	// the session (e.g. merge) before EventPROpened is delivered.
	updated, err := m.updateIfStatus(id, session.StatusWorking, func(x *session.Session) {
		x.PRNumber = num
		x.PRURL = url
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
	if err := m.releaseToWatching(id); err != nil {
		log.Printf("session %s: release to watching after PR open: %v", id, err)
	}
}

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
		// Stay working through cleanup + emit so a concurrent poll cannot act
		// on this session before EventReplied is delivered.
		updated, err := m.updateIfStatus(s.ID, session.StatusWorking, func(x *session.Session) {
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
		return m.releaseToWatching(s.ID)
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
	// Stay working through cleanup + emit; release the claim only after.
	updated, err := m.updateIfStatus(s.ID, session.StatusWorking, func(x *session.Session) {
		x.PRNumber = num
		x.PRURL = url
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
	return m.releaseToWatching(s.ID)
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

	// Gate and launch the turn asynchronously (same pattern as PR work units and
	// initial tasks) so a long agent run does not stall the poll loop. Cursors
	// only advance on success, so a full gate simply retries on a later tick.
	agentName := m.agentName(s)
	return m.launchAsync(s.ID, agentName, func() {
		log.Printf("session %s: %d new answer(s) on issue %s/%s#%d on agent %q", s.ID, len(answers), s.Owner, s.Repo, s.IssueNumber, agentName)
		if err := m.handleIssueTurn(context.Background(), prov, s, issueFeedbackPrompt(answers), answers); err != nil {
			// Leave the comment cursor unadvanced and return to watching so the
			// next tick retries the same answers.
			m.releaseWorkspace(s)
			if relErr := m.releaseToWatching(s.ID); relErr != nil {
				log.Printf("session %s: release to watching after issue turn error: %v", s.ID, relErr)
			}
			if le := agent.AsLimit(err); le != nil {
				// Not a real failure: hold this agent and retry once it refreshes.
				m.pauseForLimit(le, s.ID, agentName)
				return
			}
			log.Printf("session %s: issue turn error, will retry: %v", s.ID, err)
		}
	})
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
	// Discover explicit top-level PR review trigger comments.
	m.pollReviewTriggers(ctx)

	sessions, err := m.store.List()
	if err != nil {
		log.Printf("poll: list sessions: %v", err)
		return
	}
	for _, s := range sessions {
		if s.Mode == session.ModeReview && s.Status == session.StatusWorking {
			m.startReview(s.ID)
			continue
		}
		// Relaunch pending initial tasks (freshly created, recovered after a
		// restart, or deferred by a full slot / usage-limit pause). The gate
		// makes this a no-op when there's nothing free to launch; it covers
		// both prompt-driven and issue-driven sessions in their initial turn.
		if s.Status == session.StatusWorking && s.PRNumber == 0 {
			m.startInitial(s.ID)
			continue
		}
		// Orphaned working claim: a completed task failed its final flip to
		// watching and is not currently in-flight. Without this, PollOnce would
		// skip the session forever (working + PR is not relaunched as initial).
		if s.Status == session.StatusWorking && s.Mode != session.ModeReview && !m.taskInflight(s.ID) {
			if s.PRNumber != 0 || (s.IssueNumber != 0 && s.AgentSessionID != "") {
				if err := m.releaseToWatching(s.ID); err != nil {
					log.Printf("session %s: recover stuck working claim: %v", s.ID, err)
				}
				continue
			}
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

func isDuplicateClaim(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "unique")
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
	// PR review trigger comments ("/codey review" [agent]) are handled by
	// pollReviewTriggers as one-shot review sessions. The implement session
	// must not try to "address" them: alone they cause no work unit (cursor
	// still advances past them so we don't re-poll forever), and mixed with
	// real feedback they are stripped from the agent prompt. When mixed, the
	// successful work unit advances past the whole batch (actionable +
	// triggers) so a middle/trailing trigger is consumed without dropping
	// earlier reals that were in promptFeedback this tick.
	promptFeedback, triggerFeedback := splitReviewTriggerFeedback(feedback, m.cfg.PRReviewTrigger)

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

	if len(promptFeedback) == 0 && len(newCommits) == 0 {
		if len(triggerFeedback) > 0 {
			// Trigger-only: no implement work, but consume the comments so the
			// next poll does not keep rediscovering them. Safe because this
			// branch only runs when every non-marker item in the batch was a
			// review trigger (no actionable comments to skip).
			cursor := lastCheckedAfterFeedback(s.LastCheckedAt, triggerFeedback)
			_, _ = m.updateUnlessTerminal(s.ID, func(x *session.Session) {
				x.LastCheckedAt = cursor
			})
		}
		return nil
	}

	// Batch inline review comments: hold while a burst is still arriving (see
	// reviewBatchWait). Cursors only advance on a completed work unit, so
	// returning here just defers — the same feedback is re-fetched on each poll
	// until the window passes.
	if wait := reviewBatchWait(promptFeedback, time.Now()); wait > 0 {
		log.Printf("session %s: PR %s/%s#%d holding %s after newest inline comment to batch review feedback",
			s.ID, s.Owner, s.Repo, s.PRNumber, wait.Round(time.Second))
		return nil
	}

	// Gate and launch the work unit asynchronously so a long agent run does not
	// stall the poll loop (and other sessions behind this one). Cursors only
	// advance on success, so a full gate simply retries on a later tick. The
	// gate slot counts against the same cap as initial tasks.
	// On success, advance past actionable feedback and any review triggers in
	// the same batch so a middle/trailing "/codey review" isn't left behind
	// without skipping earlier reals (they were in promptFeedback this tick).
	agentName := m.agentName(s)
	cursorFeedback := append(append([]session.Feedback{}, promptFeedback...), triggerFeedback...)
	return m.launchAsync(s.ID, agentName, func() {
		if err := m.runWorkUnit(context.Background(), prov, s, promptFeedback, cursorFeedback, newCommits, headSHA); err != nil {
			if le := agent.AsLimit(err); le != nil {
				// Not a real failure: hold this agent and retry once it refreshes.
				m.pauseForLimit(le, s.ID, agentName)
				return
			}
			log.Printf("session %s: work unit error, will retry: %v", s.ID, err)
		}
	})
}

// taskInflight reports whether an async task for id is currently running.
func (m *Manager) taskInflight(id string) bool {
	m.initialMu.Lock()
	defer m.initialMu.Unlock()
	return m.initialInflight[id]
}

// releaseToWatching flips a claimed working session back to watching. It
// retries store failures so a transient error cannot leave the session stuck
// in working (PollOnce skips working sessions that already have a PR, so a
// single discarded error would strand them until process restart). If the
// session has already left working (closed/merged/already watching), it is a
// no-op success. Callers that still see a non-nil error can rely on the next
// poll tick's orphaned-claim recovery to try again.
func (m *Manager) releaseToWatching(id string) error {
	const attempts = 5
	var lastErr error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			time.Sleep(time.Duration(i) * 25 * time.Millisecond)
		}
		updated, err := m.updateIfStatus(id, session.StatusWorking, func(x *session.Session) {
			x.Status = session.StatusWatching
		})
		if err != nil {
			lastErr = err
			log.Printf("session %s: release to watching (attempt %d/%d): %v", id, i+1, attempts, err)
			continue
		}
		if !updated {
			return nil // already left working
		}
		return nil
	}
	return lastErr
}

// launchAsync claims a watching session as working, reserves a gate slot, and
// runs fn in a goroutine. It returns a store error from the claim; a full/paused
// gate or a session that is no longer watching is not an error (nil) — the next
// tick retries. The watching→working claim plus initialInflight stop a later
// poll from starting a second unit for the same session. Callers must not
// release the gate — the goroutine does that when fn returns. fn should keep
// the session in working until all completion side effects finish, then call
// releaseToWatching.
func (m *Manager) launchAsync(id, agentName string, fn func()) error {
	g := m.gateFor(agentName)
	m.initialMu.Lock()
	if m.initialInflight[id] {
		m.initialMu.Unlock()
		return nil
	}
	if !g.acquire() {
		m.initialMu.Unlock()
		return nil
	}
	// Claim before launching so the next poll tick cannot start another unit for
	// the same session. If the claim fails (closed/merged mid-poll), free the
	// slot and treat this as a no-op. Store errors are returned so PollOnce logs
	// them rather than silently skipping forever.
	updated, err := m.updateIfStatus(id, session.StatusWatching, func(x *session.Session) { x.Status = session.StatusWorking })
	if err != nil {
		g.release()
		m.initialMu.Unlock()
		return err
	}
	if !updated {
		g.release()
		m.initialMu.Unlock()
		return nil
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
		fn()
	}()
	return nil
}

// splitReviewTriggerFeedback partitions PR feedback into comments the implement
// session should act on and top-level review-trigger comments to ignore.
// trigger is PR_REVIEW_TRIGGER; when empty, "/codey review" is still stripped
// so bare review requests never reopen implement work. Review sessions are
// started separately by pollReviewTriggers when the feature is enabled.
func splitReviewTriggerFeedback(feedback []session.Feedback, trigger string) (actionable, triggers []session.Feedback) {
	trigger = strings.TrimSpace(trigger)
	if trigger == "" {
		trigger = "/codey review"
	}
	for _, f := range feedback {
		if f.Kind == session.KindComment || f.Kind == "" {
			if _, matches := parseReviewTrigger(f.Body, trigger); matches {
				triggers = append(triggers, f)
				continue
			}
		}
		actionable = append(actionable, f)
	}
	return actionable, triggers
}

// runWorkUnit reopens the session for new activity: re-clone the PR branch,
// resume the Claude Code conversation with the new comments and/or commits,
// push any resulting changes, and post Claude's reply on the PR.
// promptFeedback is what the agent sees; cursorFeedback is used to advance
// LastCheckedAt (actionable feedback plus any review triggers in the same batch).
// The session must already be StatusWorking (claimed by launchAsync).
func (m *Manager) runWorkUnit(ctx context.Context, prov hosting.Provider, s session.Session, promptFeedback, cursorFeedback []session.Feedback, newCommits []session.Commit, headSHA string) error {
	log.Printf("session %s: reopening for PR %s/%s#%d on agent %q (%d comment(s), %d external commit(s))",
		s.ID, s.Owner, s.Repo, s.PRNumber, m.agentName(s), len(promptFeedback), len(newCommits))
	// On failure, release the workspace and go back to watching; cursors only
	// advance on success, so the next poll retries the same activity.
	revert := func() {
		m.releaseWorkspace(s)
		if err := m.releaseToWatching(s.ID); err != nil {
			log.Printf("session %s: release to watching after work unit error: %v", s.ID, err)
		}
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
	res, err := m.runAgent(cctx, s, s.Workspace, workPrompt(promptFeedback, newCommits, s.LastHeadSHA, headSHA), s.AgentSessionID)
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
		if err := m.pushWithRetry(ctx, prov, s); err != nil {
			if gitops.ClassifyPushError(err) == gitops.PushErrorNonRetryable {
				if err := m.handleNonRetryablePushError(ctx, prov, s, cursorFeedback, headSHA, err); err != nil {
					revert()
					return err
				}
				return nil
			}
			revert()
			return err
		}
		if sha, err := gitops.HeadSHA(s.Workspace); err == nil {
			newLastHead = sha
		}
	}

	if err := prov.PostComment(ctx, s.Owner, s.Repo, s.PRNumber, m.agentReplyBody(s, res.Result)); err != nil {
		revert()
		return err
	}

	// Advance cursors while still claimed as working. Flip to watching only after
	// workspace cleanup and EventReplied so a concurrent poll cannot merge/close
	// the session (or start another unit on the same workspace) before those
	// side effects finish. Comments: past the newest one in this batch (+1s, the
	// API's `since` filter is inclusive at the boundary). Head: what we pushed,
	// or the head we just reviewed.
	newLastChecked := lastCheckedAfterFeedback(s.LastCheckedAt, cursorFeedback)
	updated, err := m.updateIfStatus(s.ID, session.StatusWorking, func(x *session.Session) {
		x.LastCheckedAt = newLastChecked
		x.LastHeadSHA = newLastHead
		x.ConsecutiveErrors = 0
		x.Error = ""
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
		replySummary(promptFeedback, newCommits))
	log.Printf("session %s: replied on PR %s/%s#%d", s.ID, s.Owner, s.Repo, s.PRNumber)
	return m.releaseToWatching(s.ID)
}

func (m *Manager) pushWithRetry(ctx context.Context, prov hosting.Provider, s session.Session) error {
	backoff := retryablePushInitialBackoff
	for {
		err := m.push(prov, s)
		if err == nil {
			return nil
		}
		if gitops.ClassifyPushError(err) == gitops.PushErrorNonRetryable {
			return err
		}
		log.Printf("session %s: retryable push error, retrying in %s: %v", s.ID, backoff, err)
		if backoff > 0 {
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		backoff = nextPushBackoff(backoff)
	}
}

func nextPushBackoff(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	next := d * 2
	if retryablePushMaxBackoff > 0 && next > retryablePushMaxBackoff {
		return retryablePushMaxBackoff
	}
	return next
}

func (m *Manager) handleNonRetryablePushError(ctx context.Context, prov hosting.Provider, s session.Session, feedback []session.Feedback, headSHA string, pushErr error) error {
	msg := gitops.RedactToken(pushErr.Error())
	body := "I couldn't push the changes for this turn because Git rejected the push with a non-retryable error.\n\n" +
		"Git reported:\n\n```text\n" + truncate(msg, 4000) + "\n```\n\n" +
		"I won't retry this same activity automatically. After the authorization or repository policy issue is fixed, comment again to retrigger codey.\n\n" +
		commentMarker
	if err := prov.PostComment(ctx, s.Owner, s.Repo, s.PRNumber, body); err != nil {
		return err
	}

	newLastChecked := lastCheckedAfterFeedback(s.LastCheckedAt, feedback)
	// Stay working through cleanup + emit; release the claim only after so a
	// concurrent poll cannot interleave with the error event.
	updated, err := m.updateIfStatus(s.ID, session.StatusWorking, func(x *session.Session) {
		x.LastCheckedAt = newLastChecked
		x.LastHeadSHA = headSHA
		x.ConsecutiveErrors = 0
		x.Error = msg
	})
	if err != nil {
		return err
	}
	m.releaseWorkspace(s)
	if !updated {
		return nil
	}
	m.emit(ctx, s, session.EventError,
		fmt.Sprintf("Push failed on %s/%s #%d", s.Owner, s.Repo, s.PRNumber),
		"Git rejected the push with a non-retryable error. I posted the error on the PR and will wait for new activity before retrying.")
	log.Printf("session %s: non-retryable push rejected on PR %s/%s#%d; advanced cursors and waiting for new activity",
		s.ID, s.Owner, s.Repo, s.PRNumber)
	return m.releaseToWatching(s.ID)
}

func lastCheckedAfterFeedback(current time.Time, feedback []session.Feedback) time.Time {
	if len(feedback) == 0 {
		return current
	}
	// Use the newest timestamp, not the last slice element: callers may pass
	// concatenated partitions (actionable + stripped triggers) that are not
	// time-ordered.
	newest := feedback[0].CreatedAt
	for _, f := range feedback[1:] {
		if f.CreatedAt.After(newest) {
			newest = f.CreatedAt
		}
	}
	return newest.Add(time.Second)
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
		case x.Mode == session.ModeReview:
			x.Status = session.StatusWorking
			startInitial = true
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
		log.Printf("session %s: (re)starting task", id)
		if s.Mode == session.ModeReview {
			m.startReview(id)
		} else {
			m.startInitial(id)
		}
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
	case s.Mode == session.ModeReview:
		log.Printf("session %s: resuming PR review task", s.ID)
		updated, _ := m.updateIfStatus(s.ID, s.Status, func(x *session.Session) { x.Status = session.StatusWorking })
		if updated {
			m.startReview(s.ID)
		}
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

func reviewPrompt(s session.Session, headSHA string) string {
	return fmt.Sprintf(`Review pull request %s/%s#%d at head commit %s.

Inspect the repository and the pull request changes. Produce only valid JSON matching this schema:
{
  "summary": "Overall review summary in Markdown.",
  "comments": [
    {"path": "relative/file.go", "line": 123, "body": "Inline review comment."}
  ]
}

Rules:
- comments is optional; include only comments that should appear inline on changed PR diff lines.
- line must be the final-file line number for the inline comment.
- Do not wrap the JSON in Markdown fences or include any text outside the JSON.
- The review is always submitted as a comment (never approve or request changes).`, s.Owner, s.Repo, s.PRNumber, short(headSHA))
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
