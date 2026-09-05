package session

import "time"

// Summary is the public session view. It excludes workspace credentials,
// conversation identifiers and internal continuation/delivery payloads.
type Summary struct {
	ID                string    `json:"id"`
	Mode              string    `json:"mode"`
	RepoURL           string    `json:"repo_url"`
	Provider          string    `json:"provider"`
	Agent             string    `json:"agent"`
	AgentAutoSelected bool      `json:"agent_auto_selected"`
	Owner             string    `json:"owner"`
	Repo              string    `json:"repo"`
	NewRepo           bool      `json:"new_repo"`
	Private           bool      `json:"private"`
	Prompt            string    `json:"prompt"`
	BaseBranch        string    `json:"base_branch"`
	Branch            string    `json:"branch"`
	PRNumber          int       `json:"pr_number"`
	PRURL             string    `json:"pr_url"`
	IssueNumber       int       `json:"issue_number"`
	IssueURL          string    `json:"issue_url"`
	Status            Status    `json:"status"`
	ConsecutiveErrors int       `json:"consecutive_errors"`
	Error             string    `json:"error"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
	AgentRunCount     int       `json:"agent_run_count"`
	TotalCostUSD      float64   `json:"total_cost_usd"`
	TotalTimeSeconds  float64   `json:"total_time_seconds"`
}

// AgentRunPage is an ascending page after a stable run ID. Appended runs do
// not shift earlier pages. NextAfterID advances only past returned records.
type AgentRunPage struct {
	AgentRuns   []AgentRun `json:"agent_runs"`
	NextAfterID int64      `json:"next_after_id"`
	HasMore     bool       `json:"has_more"`
}
