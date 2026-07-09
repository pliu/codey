// Package session defines the core domain types: the persistent record of a
// hosted Claude Code session and the PR feedback it responds to.
package session

import "time"

// Status is the lifecycle state of a hosted Claude Code session.
type Status string

const (
	// StatusWorking: a workspace exists and Claude is running (initial
	// implementation or a follow-up work unit).
	StatusWorking Status = "working"
	// StatusWatching: no workspace; just stored state plus a poller watching
	// the PR for new comments, new commits, and merge/close.
	StatusWatching Status = "watching"
	// StatusMerged: PR merged; session done.
	StatusMerged Status = "merged"
	// StatusClosed: PR closed without merge, or session manually closed.
	StatusClosed Status = "closed"
	// StatusError: gave up after repeated failures; see Error field.
	StatusError Status = "error"
)

// Session is the persistent record of one feature request -> PR lifecycle.
type Session struct {
	ID       string `json:"id"`
	RepoURL  string `json:"repo_url"`
	Provider string `json:"provider"` // hosting provider name, e.g. "github"
	Agent    string `json:"agent"`    // coding agent name, e.g. "claude", "codex", or "grok"
	// AgentAutoSelected is true when Agent was chosen at random because the user
	// didn't pin one. Such a session may be switched to a different available
	// agent if its agent is throttled before the first turn establishes a
	// conversation; a pinned agent is never switched.
	AgentAutoSelected bool `json:"agent_auto_selected,omitempty"`
	// Reviewer optionally names a second agent that reviews codey's own pushes
	// on this session's PR, posting its findings as a PR comment for the
	// implementing agent to address. Empty means no cross-agent review.
	Reviewer string `json:"reviewer,omitempty"`
	// ReviewerSessionID is the reviewer's own agent conversation, resumed on
	// each review so it keeps context across rounds — separate from
	// AgentSessionID, the implementing agent's conversation.
	ReviewerSessionID string        `json:"reviewer_session_id,omitempty"`
	Owner             string        `json:"owner"`
	Repo              string        `json:"repo"`
	NewRepo           bool          `json:"new_repo,omitempty"`
	Private           bool          `json:"private,omitempty"`
	WebhookURL        string        `json:"webhook_url,omitempty"` // per-session notification webhook
	Prompt            string        `json:"prompt"`
	BaseBranch        string        `json:"base_branch"`
	Branch            string        `json:"branch"`
	Workspace         string        `json:"workspace"`
	AgentSessionID    string        `json:"agent_session_id,omitempty"`
	PRNumber          int           `json:"pr_number,omitempty"`
	PRURL             string        `json:"pr_url,omitempty"`
	IssueNumber       int           `json:"issue_number,omitempty"` // issue that triggered the session (0 = prompt-driven)
	IssueURL          string        `json:"issue_url,omitempty"`
	Status            Status        `json:"status"`
	LastCheckedAt     time.Time     `json:"last_checked_at"`
	LastHeadSHA       string        `json:"last_head_sha,omitempty"`
	ConsecutiveErrors int           `json:"consecutive_errors"`
	Error             string        `json:"error,omitempty"`
	TotalCostUSD      float64       `json:"total_cost_usd"`
	TotalTimeSeconds  float64       `json:"total_time_seconds"`
	Interactions      []Interaction `json:"interactions,omitempty"`
	CreatedAt         time.Time     `json:"created_at"`
	UpdatedAt         time.Time     `json:"updated_at"`
}

// Interaction records the cost and elapsed wall time for one completed agent
// turn in a session. Sessions can be resumed many times, so these entries make
// the aggregate session totals inspectable per turn.
type Interaction struct {
	Kind            string    `json:"kind"`
	CostUSD         float64   `json:"cost_usd"`
	DurationSeconds float64   `json:"duration_seconds"`
	StartedAt       time.Time `json:"started_at"`
	CompletedAt     time.Time `json:"completed_at"`
}

// EventType classifies a notification about a session's progress.
type EventType string

const (
	// EventPROpened: a pull request was created. Ready for review.
	EventPROpened EventType = "pr_opened"
	// EventReplied: codey pushed changes and/or posted a comment/review on the
	// PR in response to activity. Ready for another look.
	EventReplied EventType = "replied"
	// EventMerged: the PR was merged and the session finished.
	EventMerged EventType = "merged"
	// EventClosed: the PR was closed without merge, or the session was closed.
	EventClosed EventType = "closed"
	// EventError: the session failed.
	EventError EventType = "error"
)

// NeedsReview reports whether an event of this type means the PR is waiting on
// the user (a fresh PR or a new codey reply).
func (t EventType) NeedsReview() bool {
	return t == EventPROpened || t == EventReplied
}

// Event is a notification about something that happened to a session. The
// manager emits one at each lifecycle transition; the notify package delivers
// it to the configured chat apps.
type Event struct {
	ID        string    `json:"id"`
	SessionID string    `json:"session_id"`
	Type      EventType `json:"type"`
	Title     string    `json:"title"`
	Message   string    `json:"message"`
	PRURL     string    `json:"pr_url,omitempty"`
	IssueURL  string    `json:"issue_url,omitempty"` // triggering issue; linked when there's no PR yet
	CreatedAt time.Time `json:"created_at"`
}

// Issue is a GitHub issue codey has been asked to act on (via a label).
type Issue struct {
	Owner   string
	Repo    string
	Number  int
	Title   string
	Body    string
	HTMLURL string
}

// Commit is a commit pushed to the PR branch by someone other than codey,
// which Claude should review.
type Commit struct {
	SHA       string
	Author    string
	Committer string
	Subject   string
}

// Feedback kinds, stored in Feedback.Kind.
const (
	KindComment       = "comment"        // top-level PR conversation (issue) comment
	KindReviewComment = "review_comment" // inline comment anchored to a diff line
	KindReview        = "review"         // body typed when submitting a review
)

// Feedback is one piece of PR feedback Claude should address.
type Feedback struct {
	Kind      string // one of the Kind* constants
	Author    string
	Body      string
	CreatedAt time.Time
	Path      string // KindReviewComment only
	Line      int    // KindReviewComment only
	State     string // KindReview only: APPROVED, CHANGES_REQUESTED, COMMENTED
}
