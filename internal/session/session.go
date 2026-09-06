// Package session defines the core domain types: the persistent record of a
// hosted coding-agent session and the PR feedback it responds to.
package session

import "time"

// Status is the lifecycle state of a hosted coding-agent session.
type Status string

const (
	// ModeImplement is the default feature/issue lifecycle: codey implements
	// work, opens a PR, and watches that PR for follow-up feedback.
	ModeImplement = "implement"
	// ModeReview is a one-shot PR review triggered by a top-level PR comment
	// or requested via the create-review API.
	ModeReview = "review"
)

const (
	// StatusWorking: a workspace exists and the coding agent is running, waiting
	// to resume after a usage limit, or completing downstream delivery.
	StatusWorking Status = "working"
	// StatusWatching: no workspace; just stored state plus a poller watching
	// the PR for new comments, new commits, and merge/close.
	StatusWatching Status = "watching"
	// StatusMerged: PR merged; session done.
	StatusMerged Status = "merged"
	// StatusClosed: PR closed without merge, or session manually closed.
	StatusClosed Status = "closed"
	// StatusReviewed: one-shot PR review was posted and the session is done.
	StatusReviewed Status = "reviewed"
	// StatusError: gave up after repeated failures; see Error field.
	StatusError Status = "error"
)

// Session is the persistent record of one feature request -> PR lifecycle.
type Session struct {
	ID       string `json:"id"`
	Mode     string `json:"mode,omitempty"`
	RepoURL  string `json:"repo_url"`
	Provider string `json:"provider"` // hosting provider name, e.g. "github"
	Agent    string `json:"agent"`    // coding agent name, e.g. "claude", "codex", "grok", "opencode", or "agy"
	// AgentAutoSelected is true when Agent was chosen at random because the user
	// didn't pin one. Such a session may be restarted fresh on a different
	// available agent if its first agent run immediately hits a usage limit; a
	// pinned agent is never switched.
	AgentAutoSelected bool   `json:"agent_auto_selected,omitempty"`
	Owner             string `json:"owner"`
	Repo              string `json:"repo"`
	NewRepo           bool   `json:"new_repo,omitempty"`
	Private           bool   `json:"private,omitempty"`
	WebhookURL        string `json:"webhook_url,omitempty"` // per-session notification webhook
	Prompt            string `json:"prompt"`
	BaseBranch        string `json:"base_branch"`
	Branch            string `json:"branch"`
	Workspace         string `json:"workspace"`
	AgentSessionID    string `json:"agent_session_id,omitempty"`
	// AgentResumeState is opaque agent-reported state passed back on the next
	// resumed turn (see agent.Result.ResumeState). The agent tags it with the
	// conversation it belongs to, so a value left behind by another
	// conversation is ignored rather than misapplied.
	AgentResumeState       string           `json:"agent_resume_state,omitempty"`
	PRNumber               int              `json:"pr_number,omitempty"`
	PRURL                  string           `json:"pr_url,omitempty"`
	IssueNumber            int              `json:"issue_number,omitempty"` // issue that triggered the session (0 = prompt-driven)
	IssueURL               string           `json:"issue_url,omitempty"`
	ReviewTriggerCommentID int64            `json:"review_trigger_comment_id,omitempty"`
	Status                 Status           `json:"status"`
	LastCheckedAt          time.Time        `json:"last_checked_at"`
	LastHeadSHA            string           `json:"last_head_sha,omitempty"`
	ConsecutiveErrors      int              `json:"consecutive_errors"`
	Error                  string           `json:"error,omitempty"`
	PendingAgentRun        *PendingAgentRun `json:"pending_agent_run,omitempty"`
	PendingDelivery        *PendingDelivery `json:"pending_delivery,omitempty"`
	// BranchCleanupPending and BranchCleanupAttempts keep deletion of codey's
	// remote branch durable and bounded across provider failures and restarts
	// after the PR reaches a terminal state.
	BranchCleanupPending  bool      `json:"branch_cleanup_pending,omitempty"`
	BranchCleanupAttempts int       `json:"branch_cleanup_attempts,omitempty"`
	CreatedAt             time.Time `json:"created_at"`
	UpdatedAt             time.Time `json:"updated_at"`
}

const (
	PendingAgentInitial  = "initial"
	PendingAgentIssue    = "issue"
	PendingAgentFeedback = "feedback"
	PendingAgentReview   = "review"
	// PendingAgentRebase is a turn that resolves the conflicts a rebase of a
	// pending reply stopped on. Unlike the others it is checkpointed before it
	// ever runs (see NotStarted), so that it runs through the same gated,
	// pausable, recoverable path as every other agent turn instead of inline
	// in the delivery that needed it.
	PendingAgentRebase     = "rebase"
	PendingAgentBaseRebase = "base_rebase"
)

// PendingAgentRun checkpoints an interrupted or completed agent turn. The
// workspace and conversation are preserved so a later attempt can resume the
// same turn instead of starting it over. Once the agent finishes,
// CompletedOutput is saved before local finalization so restart recovery does
// not invoke the agent a second time.
type PendingAgentRun struct {
	Kind string `json:"kind"`
	// AgentSessionID is the conversation to resume; PreviousAgentSessionID is
	// the session's conversation from before the turn, restored if the
	// checkpoint is abandoned, and compared against AgentSessionID to decide
	// whether the resumed conversation ever saw OriginalPrompt.
	AgentSessionID         string `json:"agent_session_id"`
	PreviousAgentSessionID string `json:"previous_agent_session_id,omitempty"`
	OriginalPrompt         string `json:"original_prompt"`
	// WatchDriven marks a turn the poll loop started for PR or issue activity,
	// whose finalization failures are retried by rediscovery rather than
	// counted.
	WatchDriven bool `json:"watch_driven,omitempty"`
	// Completed and CompletedOutput record a resumed agent that finished, so a
	// crash during finalization does not run it a second time.
	Completed       bool   `json:"completed,omitempty"`
	CompletedOutput string `json:"completed_output,omitempty"`

	// Feedback and issue turns: the cursor state the completed turn advances
	// the session to, and (PR feedback) the remote head it was based on and
	// the summary its notification carries.
	LastCheckedAt time.Time `json:"last_checked_at,omitzero"`
	HeadSHA       string    `json:"head_sha,omitempty"` // review turns: the PR head under review
	Summary       string    `json:"summary,omitempty"`
	// LeaseSHA pins a rewritten feedback branch's push to the remote head
	// observed before rebasing, independent of subsequent fetches.
	LeaseSHA string `json:"lease_sha,omitempty"`
	// Base-rebase conflict turns retain the feedback to run after the server
	// finishes rebasing. The nested turn has no Feedback of its own.
	Feedback      *PendingAgentRun `json:"feedback,omitempty"`
	RebaseBranch  string           `json:"rebase_branch,omitempty"`
	RebaseHeadSHA string           `json:"rebase_head_sha,omitempty"`
	ConflictTurns int              `json:"conflict_turns,omitempty"`

	// NotStarted marks a checkpoint written before its
	// turn ever ran, so the first launch sends OriginalPrompt itself rather
	// than a continuation of it; it is cleared once the agent has been sent
	// the prompt. A checkpoint taken from an interrupted run never sets it.
	NotStarted bool `json:"not_started,omitempty"`
}

const (
	PendingOpenPR  = "open_pr"
	PendingComment = "comment"
	PendingReview  = "review"
)

// PendingDelivery preserves the result of a successful agent turn while its
// Git or hosting-provider side effects are still incomplete. Retrying this
// state never invokes the coding agent again.
type PendingDelivery struct {
	Kind  string `json:"kind"`
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
	// HeadSHA is the commit the delivery is about: the local commit a
	// PendingOpenPR pushes, or the PR head a PendingReview was written
	// against.
	HeadSHA string  `json:"head_sha,omitempty"`
	Review  *Review `json:"review,omitempty"`
	Push    bool    `json:"push,omitempty"`
	// LastCheckedAt and LastHeadSHA are the cursors a PendingComment advances
	// the session to once it is posted.
	LastCheckedAt time.Time `json:"last_checked_at,omitzero"`
	LastHeadSHA   string    `json:"last_head_sha,omitempty"`
	// BaseHeadSHA is the remote head a PendingComment's turn was based on: the
	// cursor to fall back to if its push is rejected outright, and the one
	// left in place after a rebase so the commits rebased over are still
	// reviewed.
	BaseHeadSHA string `json:"base_head_sha,omitempty"`
	Summary     string `json:"summary,omitempty"`
	// RebaseRounds counts how many times this delivery has rebased onto a
	// branch that moved under its push, and ConflictTurns how many agent turns
	// the current rebase has spent resolving conflicts. Both are persisted so
	// the bounds on them hold across attempts and restarts.
	RebaseRounds  int    `json:"rebase_rounds,omitempty"`
	ConflictTurns int    `json:"conflict_turns,omitempty"`
	LeaseSHA      string `json:"lease_sha,omitempty"`
	// MergeHeadSHA checkpoints integration of a concurrent push after a lease
	// rejection. It is cleared only after that exact commit is incorporated.
	MergeHeadSHA string `json:"merge_head_sha,omitempty"`
}

// AgentRun is the durable diagnostic record for one invocation of a coding
// agent. It is recorded for failed as well as successful runs and preserves
// the prompt, final output, cost, timing, and error for debugging.
type AgentRun struct {
	ID                   int64     `json:"id"`
	SessionID            string    `json:"session_id"`
	Kind                 string    `json:"kind"`
	Agent                string    `json:"agent"`
	Prompt               string    `json:"prompt"`
	Output               string    `json:"output"`
	Error                string    `json:"error,omitempty"`
	AgentSessionID       string    `json:"agent_session_id,omitempty"`
	ResumeAgentSessionID string    `json:"resume_agent_session_id,omitempty"`
	CostUSD              float64   `json:"cost_usd"`
	DurationSeconds      float64   `json:"duration_seconds"`
	StartedAt            time.Time `json:"started_at"`
	CompletedAt          time.Time `json:"completed_at"`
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

// PullRequest is a PR discovered during review-trigger discovery.
type PullRequest struct {
	Owner   string
	Repo    string
	Number  int
	Title   string
	Body    string
	HTMLURL string
}

// PRConversation is everything that has been said about a pull request: its
// description plus the full history of conversation comments, review
// summaries, and inline review comments, oldest first. It is gathered for
// one-shot reviews so the agent reviews the change in the context of the
// discussion around it rather than the diff alone.
type PRConversation struct {
	Title  string
	Body   string
	Author string
	// BaseRef is the branch the pull request targets, which is what its diff is
	// computed against. A reviewer needs it to reproduce that diff locally.
	BaseRef  string
	Feedback []Feedback
}

// IssueConversation is an issue's description and full comment history,
// gathered for issues a reviewed pull request links to.
type IssueConversation struct {
	Owner    string
	Repo     string
	Number   int
	Body     string
	Author   string
	State    string // IssueOpen or IssueClosed, per the hosting package
	Comments []Feedback
}

// PRComment is a top-level PR conversation comment paired with the pull
// request it was posted on, as reported by the hosting provider's event feed.
type PRComment struct {
	PR      PullRequest
	Comment Comment
}

// Comment is a top-level issue/PR conversation comment.
type Comment struct {
	ID        int64
	Author    string
	Body      string
	CreatedAt time.Time
}

// Review is a structured pull request review to submit to the hosting
// provider. The provider always submits it as a comment.
type Review struct {
	Body     string
	Comments []ReviewComment
}

// ReviewComment is one inline comment in a pull request review.
type ReviewComment struct {
	Path string
	Line int
	Side string
	Body string
}

// Commit is a commit pushed to the PR branch by someone other than codey,
// which the coding agent should review.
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

// Feedback is one piece of PR feedback the coding agent should address.
type Feedback struct {
	Kind      string // one of the Kind* constants
	Author    string
	Body      string
	CreatedAt time.Time
	Path      string // KindReviewComment only
	Line      int    // KindReviewComment only
	// Outdated marks a KindReviewComment whose diff anchor is no longer part
	// of the pull request's current diff: the code it was written about has
	// been changed since, so the comment may already have been addressed. Line
	// is then the line the comment was originally written against, not a line
	// of the current file.
	Outdated bool   // KindReviewComment only
	State    string // KindReview only: APPROVED, CHANGES_REQUESTED, COMMENTED
}
