package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/pliu/codey/internal/textutil"
)

// ClaudeCode drives the Claude Code CLI (`claude -p`).
type ClaudeCode struct {
	// Model is an optional model override (claude's default is used if empty).
	Model string
}

var _ Agent = ClaudeCode{}

func (ClaudeCode) Name() string { return "claude" }

// Available reports whether the `claude` CLI is installed on this host and
// logged in.
func (ClaudeCode) Available() bool {
	return cliInstalled("claude") && cliReady("claude", claudeLoggedIn, "auth", "status", "--json")
}

// claudeLoggedIn reads `claude auth status --json`, which prints
// {"loggedIn": false, ...} when the CLI holds no credentials. Anything else on
// stdout — an older CLI without the subcommand, a future change of shape — is
// not a confirmed negative and reads as ready.
func claudeLoggedIn(stdout, _ string) bool {
	var status struct {
		LoggedIn *bool `json:"loggedIn"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(stdout)), &status) != nil || status.LoggedIn == nil {
		return true
	}
	return *status.LoggedIn
}

// claudeResult is the JSON the Claude Code CLI prints with --output-format json.
type claudeResult struct {
	Subtype      string  `json:"subtype"`
	IsError      bool    `json:"is_error"`
	SessionID    string  `json:"session_id"`
	Result       string  `json:"result"`
	TotalCostUSD float64 `json:"total_cost_usd"`
}

// Run executes one Claude Code turn. Claude Code persists sessions on disk
// itself, so --resume works across server restarts. A new conversation runs
// under an id codey picks (--session-id), so the turn stays resumable even if
// the CLI is killed before it prints anything. Permission checks are bypassed
// because this runs unattended. Resume state is unused: the CLI reports each
// run's own cost directly.
func (c ClaudeCode) Run(ctx context.Context, workdir, prompt, resumeID, _ string) (*Result, error) {
	sessionID := resumeID
	args := []string{"-p", "--output-format", "json", "--dangerously-skip-permissions"}
	if resumeID != "" {
		args = append(args, "--resume", resumeID)
	} else {
		sessionID = newConversationID()
		args = append(args, "--session-id", sessionID)
	}
	if c.Model != "" {
		args = append(args, "--model", c.Model)
	}
	args = append(args, prompt)

	stdout, stderr, runErr := runCLI(ctx, workdir, "claude", args...)

	// The conversation id is known whatever the CLI managed to print, so every
	// return below carries a result the caller can checkpoint and resume.
	result := &Result{SessionID: sessionID}
	var cliResult claudeResult
	parseErr := json.Unmarshal(stdout, &cliResult)
	if parseErr == nil {
		result.Result = cliResult.Result
		result.CostUSD = cliResult.TotalCostUSD
		if cliResult.SessionID != "" {
			// What the CLI reports wins: it is the conversation that actually
			// exists, whether or not it is the id that was asked for.
			result.SessionID = cliResult.SessionID
		}
	}
	if runErr != nil {
		if le := limitErrorFor("claude", string(stderr)+"\n"+string(stdout)); le != nil {
			return result, le
		}
		return result, fmt.Errorf("claude failed: %w: %s", runErr, textutil.Truncate(string(stderr), 2000))
	}
	if parseErr != nil {
		return result, fmt.Errorf("parse claude output: %w: %s", parseErr, textutil.Truncate(string(stdout), 2000))
	}
	if cliResult.IsError || (cliResult.Subtype != "" && cliResult.Subtype != "success") {
		if le := limitErrorFor("claude", cliResult.Result+" "+cliResult.Subtype); le != nil {
			return result, le
		}
		return result, fmt.Errorf("claude run ended with %q: %s", cliResult.Subtype, textutil.Truncate(cliResult.Result, 2000))
	}
	return result, nil
}
