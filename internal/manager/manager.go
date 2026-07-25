// Package manager orchestrates the session lifecycle. A session is stored
// state plus a watcher: workspaces are normally ephemeral, created per work
// unit and deleted afterwards. A workspace is retained when a usage limit
// interrupts a resumable agent turn, then removed after continuation finishes.
// The underlying coding-agent conversation persists on disk and is resumed by
// session ID, so context carries across work units and server restarts.
//
// The package is split by concern:
//   - manager.go: shared state, session creation, the initial implement task,
//     and manual lifecycle operations (rerun, close, startup recovery).
//   - poll.go: the poll loop and the PR work unit (comments/commits -> reply).
//   - issues.go: label-driven issue sessions.
//   - review.go: one-shot PR review sessions triggered by comments.
//   - prompts.go: the prompt templates sent to coding agents.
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
	"github.com/pliu/codey/internal/textutil"
	"github.com/pliu/go-utils/set"
)

// commentMarker tags every comment/PR body codey posts, so the poller can
// ignore its own output even if author matching fails.
const commentMarker = "<!-- codey -->"

type Config struct {
	WorkspaceDir         string
	AgentTimeout         time.Duration
	MaxConsecutiveErrors int
	IssueLabel           string           // watch issues with this label ("" disables)
	PRReviewTrigger      string           // top-level PR comment trigger ("" disables)
	PRCommentUsers       *set.Set[string] // watched-PR feedback authors; nil allows all, empty allows none
	MaxConcurrency       int              // max sessions per agent running at once; 0 = unlimited
	LimitCooldown        time.Duration    // pause length when an agent's limit reset time is unknown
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
	// inflight dedupes task launches (which run in goroutines): without it,
	// CreateSession and a poll tick could start the same session twice.
	inflightMu sync.Mutex
	inflight   map[string]bool
	// relaunchFresh marks an in-flight initial task that switched agents after
	// an immediate startup limit. The launch wrapper consumes the mark after it
	// releases the old agent's slot, then starts the replacement immediately.
	relaunchFresh map[string]bool
	// runAgentOverride, when non-nil, replaces real agent dispatch — a test
	// seam so tests can stub the coding agent without spawning a CLI.
	runAgentOverride func(ctx context.Context, workdir, prompt, resumeID string) (*agent.Result, error)
	// randIntn returns a random index in [0,n); it backs random agent selection
	// (pickAgent) and is a seam so tests can make the choice deterministic.
	randIntn func(n int) int
	// startupLimitWindow is the maximum agent-run duration that identifies a
	// limit as an agent startup failure rather than an interrupted work turn.
	// It is fixed to five seconds in production and mutable only as a test seam.
	startupLimitWindow time.Duration
}

const defaultStartupLimitWindow = 5 * time.Second

func New(st store.Store, registry *hosting.Registry, agents *agent.Registry, notifier notify.Notifier, cfg Config) *Manager {
	if notifier == nil {
		notifier = notify.Nop{}
	}
	return &Manager{
		store:              st,
		registry:           registry,
		agents:             agents,
		notifier:           notifier,
		cfg:                cfg,
		gates:              make(map[string]*gate),
		inflight:           make(map[string]bool),
		relaunchFresh:      make(map[string]bool),
		randIntn:           mrand.IntN,
		startupLimitWindow: defaultStartupLimitWindow,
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
// The review marker deliberately does not contain commentMarker: a review
// posted on a codey-managed PR is meant to be picked up by that PR's implement
// session as feedback to address, not filtered out as codey's own output.
func (m *Manager) agentReviewBody(s session.Session, body string) string {
	return fmt.Sprintf("%s\n\n%s\n_Review by `%s`._", strings.TrimSpace(body), reviewMarker(s), m.agentName(s))
}

// agentReviewCommentBody stamps one inline comment of a review with the same
// session marker its summary carries, so a session that later quotes the
// comment can attribute it to codey rather than to the human whose account it
// was posted under. It carries no visible footer: the comments hang off a
// review whose summary already names the agent, and repeating that on every
// line would bury the review itself.
func (m *Manager) agentReviewCommentBody(s session.Session, body string) string {
	return fmt.Sprintf("%s\n\n%s", strings.TrimSpace(body), reviewMarker(s))
}

// availableAgents returns the agents that can take work right now: discovered
// on this host (per the registry's latest probe of installed CLIs) and not
// paused for a usage limit. When exclude is non-empty it is omitted (used when
// reassigning away from a throttled agent).
func (m *Manager) availableAgents(exclude string) []string {
	var available []string
	for _, name := range m.agents.Available() {
		if name == exclude {
			continue
		}
		if _, paused := m.gateFor(name).paused(); !paused {
			available = append(available, name)
		}
	}
	return available
}

// pickAgent resolves the coding agent for a new session. A caller-specified
// agent is honored verbatim. When none is specified, one is chosen at random
// from the agents that are currently available — discovered on this host and
// not paused on a usage limit — so sessions spread across the providers that
// still have budget. When every discovered agent is paused, it falls back to
// the default; if the default itself isn't discovered on this host, another
// discovered agent is picked at random instead. The chosen name is stored on
// the session and reused for every later turn, so a session never switches
// agents mid-flight.
func (m *Manager) pickAgent(requested string) string {
	if requested != "" {
		return requested
	}
	if available := m.availableAgents(""); len(available) > 0 {
		return available[m.randIntn(len(available))]
	}
	discovered := m.agents.Available()
	if len(discovered) == 0 || m.agents.IsAvailable(m.agents.Default()) {
		return m.agents.Default()
	}
	return discovered[m.randIntn(len(discovered))]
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

// restartAfterStartupLimit reacts to a limit that rejected an auto-selected
// agent within the startup window. It pauses that agent, discards any provider
// conversation/resume state the failed startup happened to return, clears the
// workspace, and immediately relaunches the session on another available
// agent. If every other agent is unavailable, the session remains pending and
// retries fresh after the failed agent's pause lifts.
func (m *Manager) restartAfterStartupLimit(le *agent.LimitError, s session.Session) {
	if current, ok, err := m.store.Get(s.ID); err == nil && ok {
		s = current
	}
	current := m.agentName(s)
	m.pauseForLimit(le, s.ID, current)
	available := m.availableAgents(current)
	if len(available) == 0 {
		return // nothing else free; wait out current's throttle
	}
	next := available[m.randIntn(len(available))]
	updated, err := m.updateUnlessTerminal(s.ID, func(x *session.Session) {
		x.Agent = next
		x.AgentSessionID = ""
		x.AgentResumeState = ""
		x.PendingAgentRun = nil
		x.PendingDelivery = nil
		x.ConsecutiveErrors = 0
		x.Error = ""
	})
	if err != nil || !updated {
		if err != nil {
			log.Printf("session %s: reset after agent %q startup limit: %v", s.ID, current, err)
		}
		return
	}
	m.releaseWorkspace(s)
	m.inflightMu.Lock()
	m.relaunchFresh[s.ID] = true
	m.inflightMu.Unlock()
	log.Printf("session %s: agent %q hit a startup limit; restarting fresh on available agent %q",
		s.ID, current, next)
}

// runAgent runs one turn of the session's coding agent (or the test override)
// and durably records its input and outcome for debugging. A logging failure is
// reported separately and never masks the agent's result or error.
func (m *Manager) runAgent(ctx context.Context, s session.Session, kind, workdir, prompt, resumeID string) (*agent.Result, error) {
	started := time.Now().UTC()
	var res *agent.Result
	var runErr error
	if m.runAgentOverride != nil {
		res, runErr = m.runAgentOverride(ctx, workdir, prompt, resumeID)
	} else {
		var ag agent.Agent
		ag, runErr = m.agents.Get(s.Agent)
		if runErr == nil {
			res, runErr = ag.Run(ctx, workdir, prompt, resumeID, s.AgentResumeState)
		}
	}
	completed := time.Now().UTC()
	run := session.AgentRun{
		SessionID:            s.ID,
		Kind:                 kind,
		Agent:                m.agentName(s),
		Prompt:               prompt,
		ResumeAgentSessionID: resumeID,
		StartedAt:            started,
		CompletedAt:          completed,
	}
	if res != nil {
		run.Output = res.Result
		run.AgentSessionID = res.SessionID
		run.CostUSD = res.CostUSD
	}
	if runErr != nil {
		run.Error = runErr.Error()
	}
	if err := m.store.RecordAgentRun(run); err != nil {
		log.Printf("session %s: record %s agent run: %v", s.ID, kind, err)
	}
	// Persist agent-reported resume state (e.g. codex's cumulative usage
	// baseline) even for failed runs: any partial usage was billed on this
	// run's record, so the next resume must not re-price it. The state is
	// tagged with its conversation, so it is safe to store unconditionally.
	if res != nil && res.ResumeState != "" && res.ResumeState != s.AgentResumeState {
		if _, err := m.updateUnlessTerminal(s.ID, func(x *session.Session) { x.AgentResumeState = res.ResumeState }); err != nil {
			log.Printf("session %s: save agent resume state: %v", s.ID, err)
		}
	}
	return res, runErr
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

// AvailableAgentNames returns the agent names discovered on this host.
// DefaultAgentName returns the default. Both back the GET /api/agents
// endpoint, which deliberately omits undiscovered agents: they can't take
// sessions, so clients have no use for them.
func (m *Manager) AvailableAgentNames() []string { return m.agents.Available() }
func (m *Manager) DefaultAgentName() string      { return m.agents.Default() }

// emit delivers an event to the global notifier and, if the session has its
// own webhook, to that too.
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
	if s.WebhookURL != "" {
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
		if !m.agents.IsAvailable(p.Agent) {
			return session.Session{}, fmt.Errorf("agent %q is not available on this host (available: %v)",
				p.Agent, m.agents.Available())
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
		Workspace:         filepath.Join(m.cfg.WorkspaceDir, id),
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

// launch runs task(id) in a goroutine when a concurrency slot is free for the
// session's agent, the agent is not paused for a usage limit, and the session
// isn't already launched. Otherwise it does nothing: the session stays pending
// and the poll loop relaunches it once a slot frees or the pause lifts. A
// non-nil ready filter can veto the launch based on the loaded session. When
// gated is false the agent gate is bypassed — only the inflight dedup applies —
// for tasks that don't consume coding-agent quota or concurrency.
func (m *Manager) launch(id string, gated bool, ready func(session.Session) bool, task func(string)) {
	s, ok, err := m.store.Get(id)
	if err != nil || !ok {
		return
	}
	if ready != nil && !ready(s) {
		return
	}
	var g *gate
	if gated {
		g = m.gateFor(m.agentName(s))
	}
	m.inflightMu.Lock()
	if m.inflight[id] {
		m.inflightMu.Unlock()
		return
	}
	if g != nil && !g.acquire() {
		m.inflightMu.Unlock()
		return
	}
	m.inflight[id] = true
	m.inflightMu.Unlock()
	go func() {
		defer func() {
			if g != nil {
				g.release()
			}
			m.inflightMu.Lock()
			delete(m.inflight, id)
			relaunchFresh := m.relaunchFresh[id]
			delete(m.relaunchFresh, id)
			m.inflightMu.Unlock()
			if relaunchFresh {
				m.startFreshSession(id)
			}
		}()
		task(id)
	}()
}

// startFreshSession starts the initial action for a just-reassigned session.
// It is called only after the previous launch released its inflight marker and
// old agent gate, so the replacement agent can acquire its own slot at once.
func (m *Manager) startFreshSession(id string) {
	s, ok, err := m.store.Get(id)
	if err != nil || !ok || s.Status != session.StatusWorking {
		return
	}
	if s.Mode == session.ModeReview {
		m.startReview(id)
		return
	}
	m.startInitial(id)
}

// startInitial launches the initial implement-and-open-PR task for a pending
// session (status working, no PR yet).
func (m *Manager) startInitial(id string) {
	m.launch(id, true, nil, m.runInitialTask)
}

// failTask counts one failed attempt at a session's task. Until the configured
// MaxConsecutiveErrors threshold is reached, the session is left pending and
// the poll loop relaunches it. At the threshold it flips to error and emits an
// event. This mirrors how the poll loop retries
// watched-PR work and how usage-limit pauses resume, so a transient agent
// error (e.g. the CLI exiting 1) gets another shot rather than killing the
// session outright. kind names the task in logs; eventTitle heads the
// notification when the session gives up.
func (m *Manager) failTask(ctx context.Context, id, kind, eventTitle string, err error) {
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
		log.Printf("session %s: %s failed, will retry: %v", id, kind, err)
		return
	}
	log.Printf("session %s: %s failed, giving up after %d attempts: %v",
		id, kind, m.cfg.MaxConsecutiveErrors, err)
	if cur, ok, _ := m.store.Get(id); ok {
		m.emit(ctx, cur, session.EventError, eventTitle, gitops.RedactToken(err.Error()))
	}
}

// runInitialTask clones the repo, has the coding agent implement the feature,
// commits, pushes, opens the PR, then releases the workspace and starts watching.
func (m *Manager) runInitialTask(id string) {
	ctx := context.Background()
	fail := func(err error) { m.failTask(ctx, id, "initial task", "Session failed", err) }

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

	// An issue on an existing empty repository is the issue-driven equivalent
	// of the UI's "create new repo" request. Persist the promotion before
	// bootstrapping so retries and startup recovery stay on the design-first
	// path after main has been initialized.
	if s.IssueNumber != 0 && !s.NewRepo {
		empty, err := gitops.RemoteIsEmpty(prov.CloneURL(s.Owner, s.Repo))
		if err != nil {
			fail(err)
			return
		}
		if empty {
			s.NewRepo = true
			s.BaseBranch = "main"
			updated, err := m.updateUnlessTerminal(id, func(x *session.Session) {
				x.NewRepo = true
				x.BaseBranch = "main"
			})
			if err != nil {
				fail(err)
				return
			}
			if !updated {
				return
			}
			log.Printf("session %s: issue %s/%s#%d is on an empty repository; using the new-repo design flow",
				id, s.Owner, s.Repo, s.IssueNumber)
		}
	}

	// Issue-driven sessions on initialized repositories assess the issue first
	// (clarify or implement); they have their own turn handler.
	if s.IssueNumber != 0 && !s.NewRepo {
		log.Printf("session %s: picking up issue %s/%s#%d on agent %q", id, s.Owner, s.Repo, s.IssueNumber, m.agentName(s))
		startupLimit, err := m.handleIssueTurn(ctx, prov, s, issuePrompt(s), nil)
		if err != nil {
			if le := agent.AsLimit(err); le != nil {
				if startupLimit {
					m.restartAfterStartupLimit(le, s)
				} else {
					m.pauseForLimit(le, s.ID, m.agentName(s))
				}
				return
			}
			fail(err)
		}
		return
	}

	log.Printf("session %s: implementing %q in %s/%s on agent %q", id, textutil.Truncate(s.Prompt, 80), s.Owner, s.Repo, m.agentName(s))

	if err := clearWorkspace(s); err != nil {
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
	res, checkpointed, startupLimit, err := m.runCheckpointableAgentTurn(ctx, prov, s, "initial", prompt, "", session.PendingAgentRun{
		Kind: session.PendingAgentInitial, OriginalPrompt: prompt,
	})
	if err != nil {
		if le := agent.AsLimit(err); le != nil {
			// A returned conversation ID pins this partially-completed turn to
			// the same agent and workspace. Without one, retain the established
			// fresh-retry/reassignment behavior.
			if checkpointed {
				m.pauseForLimit(le, s.ID, m.agentName(s))
				return
			}
			if startupLimit {
				m.restartAfterStartupLimit(le, s)
			} else {
				m.pauseForLimit(le, s.ID, m.agentName(s))
			}
			return
		}
		fail(err)
		return
	}
	if err := m.completeInitialTurn(ctx, prov, s, res); err != nil {
		fail(err)
	}
}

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
	pushedSHA, err := gitops.HeadSHA(s.Workspace)
	if err != nil {
		return err
	}

	desc := res.Result
	footer := "Opened by codey session `" + s.ID + "`"
	if s.IssueNumber != 0 {
		desc += fmt.Sprintf("\n\nCloses #%d", s.IssueNumber)
		footer += fmt.Sprintf(" for issue #%d", s.IssueNumber)
	}
	body := m.agentPRBody(s, desc, footer)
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

// push refreshes the remote URL (in case the provider token rotated) and pushes.
func (m *Manager) push(prov hosting.Provider, s session.Session) error {
	if err := gitops.SetRemote(s.Workspace, prov.CloneURL(s.Owner, s.Repo)); err != nil {
		return err
	}
	return gitops.Push(s.Workspace, s.Branch)
}

// stripRemoteToken swaps the workspace's tokenized remote for the plain clone
// URL before an agent turn. The agent runs unsandboxed on untrusted input (PR
// comments, issue bodies), so the token must not sit in .git/config where a
// prompt-injected instruction could read it. The full branch history is
// already local, and push re-embeds the token when it's needed.
func stripRemoteToken(prov hosting.Provider, s session.Session) error {
	return gitops.SetRemote(s.Workspace, prov.PlainCloneURL(s.Owner, s.Repo))
}

// clearWorkspace removes any leftover clone and ensures the workspaces parent
// directory exists, so the next clone starts fresh (which also makes restart
// recovery idempotent).
func clearWorkspace(s session.Session) error {
	if err := os.RemoveAll(s.Workspace); err != nil {
		return err
	}
	return os.MkdirAll(filepath.Dir(s.Workspace), 0o755)
}

// freshWorkspace resets the session's workspace to a fresh clone of branch
// ("" = the provider's default branch).
func freshWorkspace(prov hosting.Provider, s session.Session, branch string) error {
	if err := clearWorkspace(s); err != nil {
		return err
	}
	return gitops.Clone(prov.CloneURL(s.Owner, s.Repo), s.Workspace, branch)
}

// commitIfDirty stages and commits any uncommitted workspace changes, then
// returns how many commits HEAD is ahead of baseRef. Shared by the initial
// implement path, issue turns, and PR work units. AheadCount errors are
// returned (not swallowed): callers must not push/reply/advance cursors when
// they cannot tell whether local commits need publishing. For work units that
// previously ignored AheadCount failures, this is an intentional behavior
// alignment with the initial/issue paths — a persistent failure retries until
// MaxConsecutiveErrors rather than limping with an unpushed commit.
func commitIfDirty(workdir, message, baseRef string) (ahead int, err error) {
	changed, err := gitops.HasChanges(workdir)
	if err != nil {
		return 0, err
	}
	if changed {
		if err := gitops.CommitAll(workdir, message); err != nil {
			return 0, err
		}
	}
	return gitops.AheadCount(workdir, baseRef)
}

// withoutCodeyComments drops feedback that carries codey's own marker so the
// poller never treats its replies as user activity.
func withoutCodeyComments(all []session.Feedback) []session.Feedback {
	var out []session.Feedback
	for _, f := range all {
		if strings.Contains(f.Body, commentMarker) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// feedbackFromAllowedUsers partitions PR feedback by its author allowlist.
// GitHub logins are case-insensitive. A nil allowlist preserves the historical
// behavior of accepting every user; a configured but empty allowlist accepts
// no feedback.
func feedbackFromAllowedUsers(all []session.Feedback, allowedUsers *set.Set[string]) (allowed, ignored []session.Feedback) {
	if allowedUsers == nil {
		return all, nil
	}
	for _, f := range all {
		if allowedUsers.Contains(strings.ToLower(f.Author)) {
			allowed = append(allowed, f)
		} else {
			ignored = append(ignored, f)
		}
	}
	return allowed, ignored
}

// releaseWorkspace deletes the clone; it is recreated on demand for the next
// work unit. Agent conversation storage is keyed to the workspace path (not
// its contents), so resuming still works after re-cloning.
func (m *Manager) releaseWorkspace(s session.Session) {
	if err := os.RemoveAll(s.Workspace); err != nil {
		log.Printf("session %s: failed to remove workspace: %v", s.ID, err)
	}
}

func isDuplicateClaim(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "unique")
}

// sessionRef is the number a notification should reference: the PR once one
// exists, otherwise the triggering issue.
func sessionRef(s session.Session) int {
	if s.PRNumber != 0 {
		return s.PRNumber
	}
	return s.IssueNumber
}

func (m *Manager) finish(s session.Session, status session.Status) bool {
	return m.finishWith(s, status, false)
}

// finishPR is the terminal transition for an implementation session whose PR
// was merged or closed. It records remote branch cleanup before the terminal
// state so deletion can be retried independently after the session is done.
func (m *Manager) finishPR(s session.Session, status session.Status) bool {
	return m.finishWith(s, status, true)
}

func (m *Manager) finishWith(s session.Session, status session.Status, cleanupBranch bool) bool {
	m.releaseWorkspace(s)
	updated, _ := m.updateUnlessTerminal(s.ID, func(x *session.Session) {
		x.Status = status
		x.PendingAgentRun = nil
		x.PendingDelivery = nil
		x.BranchCleanupPending = cleanupBranch
		x.BranchCleanupAttempts = 0
	})
	if !updated {
		return false
	}
	switch status {
	case session.StatusMerged:
		m.emit(context.Background(), s, session.EventMerged,
			fmt.Sprintf("Merged: %s/%s #%d", s.Owner, s.Repo, s.PRNumber), "The pull request was merged; session closed.")
	case session.StatusClosed:
		m.emit(context.Background(), s, session.EventClosed,
			fmt.Sprintf("Closed: %s/%s #%d", s.Owner, s.Repo, sessionRef(s)), "The session was closed.")
	}
	return true
}

// retryBranchCleanup removes codey's remote feature branch and clears the
// durable pending bit. Failures are counted persistently and retried only up
// to branchCleanupMaxAttempts; housekeeping never reopens or fails the
// already-terminal session.
func (m *Manager) retryBranchCleanup(ctx context.Context, prov hosting.Provider, s session.Session) {
	if s.Branch == "" {
		if err := m.clearBranchCleanup(s); err != nil {
			log.Printf("session %s: record empty branch cleanup, will retry: %v", s.ID, err)
		}
		return
	}
	if err := prov.DeleteBranch(ctx, s.Owner, s.Repo, s.Branch); err != nil {
		m.recordBranchCleanupFailure(s, err)
		return
	}
	if err := m.clearBranchCleanup(s); err != nil {
		log.Printf("session %s: record branch cleanup, will retry: %v", s.ID, err)
		return
	}
	log.Printf("session %s: deleted branch %s/%s %q", s.ID, s.Owner, s.Repo, s.Branch)
}

func (m *Manager) clearBranchCleanup(s session.Session) error {
	return m.store.Update(s.ID, func(x *session.Session) {
		if x.Branch == s.Branch {
			x.BranchCleanupPending = false
			x.BranchCleanupAttempts = 0
		}
	})
}

func (m *Manager) recordBranchCleanupFailure(s session.Session, cleanupErr error) {
	attempts := 0
	pending := true
	updated := false
	err := m.store.Update(s.ID, func(x *session.Session) {
		if !x.BranchCleanupPending || x.Branch != s.Branch {
			return
		}
		x.BranchCleanupAttempts++
		attempts = x.BranchCleanupAttempts
		if attempts >= branchCleanupMaxAttempts {
			x.BranchCleanupPending = false
			pending = false
		}
		updated = true
	})
	if err != nil {
		log.Printf("session %s: record failed branch cleanup attempt: %v", s.ID, err)
		return
	}
	if !updated {
		return
	}
	if !pending {
		log.Printf("session %s: delete branch %s/%s %q failed after %d attempts; giving up: %v",
			s.ID, s.Owner, s.Repo, s.Branch, attempts, cleanupErr)
		return
	}
	log.Printf("session %s: delete branch %s/%s %q attempt %d/%d failed, will retry: %v",
		s.ID, s.Owner, s.Repo, s.Branch, attempts, branchCleanupMaxAttempts, cleanupErr)
}

// Rerun revives a session that gave up (status error), clearing the error and
// putting it back into the poll loop's retry path. It's the manual companion to
// the automatic retry: triggered from the web UI for a session that exhausted
// MaxConsecutiveErrors. Sessions that aren't in the error state are left
// untouched.
//
// Clearing ConsecutiveErrors/Error and the status transition run in one
// updateIfStatus via resume (same decision tree as RecoverOnStartup):
//   - has pending post-agent delivery → StatusWorking + retry only that delivery
//   - ModeReview → StatusWorking + startReview
//   - has PR (or issue session that already ran a turn) → StatusWatching
//   - otherwise → StatusWorking + startInitial
//
// Persistence errors from that update are returned so a failed rerun is not
// reported as success with a half-cleared error session.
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
	log.Printf("session %s: manual rerun requested", id)
	updated, err := m.resume(s, func(x *session.Session) {
		x.ConsecutiveErrors = 0
		x.Error = ""
	})
	if err != nil {
		return err
	}
	if !updated {
		return fmt.Errorf("session %s left the error state concurrently; nothing to rerun", id)
	}
	return nil
}

// resume re-pends a session into the poll loop's work path based on how far it
// got. Persisted post-agent delivery resumes directly without invoking the
// agent. A session that already opened a PR, or an issue session that already
// ran a turn, goes back to watching — the poller re-discovers the activity it
// failed on, since cursors only advance on success. One that never produced
// output restarts its initial task from scratch. Shared by startup recovery and
// the manual rerun.
//
// before, if non-nil, runs inside the same updateIfStatus as the status change
// (used by Rerun to clear error fields atomically). The boolean is whether that
// update matched s.Status and applied; store errors are returned to the caller.
func (m *Manager) resume(s session.Session, before func(*session.Session)) (bool, error) {
	action := nextSessionAction(s)
	next := session.StatusWorking
	var start func(string)
	switch action {
	case actionResumeAgent:
		log.Printf("session %s: resuming interrupted %s agent run", s.ID, s.PendingAgentRun.Kind)
		start = m.startPendingAgentRun
	case actionDeliver:
		log.Printf("session %s: resuming pending %s delivery", s.ID, s.PendingDelivery.Kind)
		start = m.startPendingDelivery
	case actionRunReview:
		log.Printf("session %s: resuming PR review task", s.ID)
		start = m.startReview
	case actionWatchPR:
		log.Printf("session %s: resuming work unit via watching", s.ID)
		next = session.StatusWatching
	case actionWatchIssue:
		log.Printf("session %s: resuming issue turn via watching", s.ID)
		next = session.StatusWatching
	case actionRunInitial:
		log.Printf("session %s: (re)starting initial task", s.ID)
		start = m.startInitial
	}
	updated, err := m.updateIfStatus(s.ID, s.Status, func(x *session.Session) {
		if before != nil {
			before(x)
		}
		x.Status = next
	})
	if err != nil || !updated {
		return updated, err
	}
	if start != nil {
		start(s.ID)
	}
	return true, nil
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
	if isTerminal(s.Status) {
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
		// Interrupted mid-flight. resume continues a checkpointed agent turn or
		// persisted post-agent delivery, sends completed PR sessions back to
		// watching, or restarts an initial task with no resumable state.
		log.Printf("session %s: interrupted by shutdown; resuming", s.ID)
		if _, err := m.resume(s, nil); err != nil {
			log.Printf("session %s: resume after shutdown failed: %v", s.ID, err)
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
	return textutil.Truncate(line, 70)
}
