package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/pliu/codey/internal/textutil"
)

// Grok drives the Grok Build CLI (`grok -p`).
type Grok struct {
	// Model is an optional model override (grok's default is used if empty).
	Model string
}

var _ Agent = Grok{}

func (Grok) Name() string { return "grok" }

// Available reports whether the `grok` CLI is installed on this host and
// logged in. Grok may refresh an expired OIDC token during `grok models` but
// still print the authentication state it observed before the refresh. Retry
// that confirmed negative once so the refreshed token gets a fresh verdict.
func (Grok) Available() bool {
	if !cliInstalled("grok") {
		return false
	}
	if cliReady("grok", grokLoggedIn, "models") {
		return true
	}
	return cliReady("grok", grokLoggedIn, "models")
}

// grokLoggedIn reads `grok models`, the closest thing the CLI has to a status
// command: it prints "You are not authenticated." without credentials and
// "You are logged in with ..." with them, exiting zero either way. Any other
// output is not a confirmed negative and reads as ready.
func grokLoggedIn(stdout, stderr string) bool {
	return !strings.Contains(strings.ToLower(stdout+"\n"+stderr), "not authenticated")
}

// grokResult is the JSON the Grok CLI prints with --output-format json.
// Success objects carry text/sessionId and per-prompt spend fields; failures
// use type "error" with message (and may still include spend when billed).
type grokResult struct {
	Type         string  `json:"type"`
	Text         string  `json:"text"`
	SessionID    string  `json:"sessionId"`
	Message      string  `json:"message"`
	TotalCostUSD float64 `json:"total_cost_usd"`
}

// Run executes one Grok turn. Grok persists sessions on disk itself, so
// --resume works across server restarts. A new conversation runs under an id
// codey picks (--session-id), so the turn stays resumable even if the CLI is
// killed before it prints anything. --yolo auto-approves tool use because this
// runs unattended. Resume state is unused: each JSON result already reports
// that prompt's own cost (not session-cumulative).
func (g Grok) Run(ctx context.Context, workdir, prompt, resumeID, _ string) (*Result, error) {
	sessionID := resumeID
	// -p takes the prompt as its value (not a trailing positional like claude).
	args := []string{"-p", prompt, "--output-format", "json", "--yolo"}
	if resumeID != "" {
		args = append(args, "--resume", resumeID)
	} else {
		sessionID = newConversationID()
		args = append(args, "--session-id", sessionID)
	}
	if g.Model != "" {
		args = append(args, "--model", g.Model)
	}

	stdout, stderr, runErr := runCLI(ctx, workdir, "grok", args...)

	// The conversation id is known whatever the CLI managed to print, so every
	// return below carries a result the caller can checkpoint and resume.
	result := &Result{SessionID: sessionID}
	var res grokResult
	parseErr := json.Unmarshal(stdout, &res)
	if parseErr == nil {
		result.Result = res.Text
		result.CostUSD = res.TotalCostUSD
		if res.SessionID != "" {
			// What the CLI reports wins: it is the conversation that actually
			// exists, whether or not it is the id that was asked for.
			result.SessionID = res.SessionID
		}
	}

	if runErr != nil {
		detail := string(stderr)
		if parseErr == nil && res.Type == "error" && res.Message != "" {
			detail = res.Message
		}
		if le := limitErrorFor("grok", detail+"\n"+string(stdout)); le != nil {
			return result, le
		}
		return result, fmt.Errorf("grok failed: %w: %s", runErr, textutil.Truncate(detail, 2000))
	}
	if parseErr != nil {
		return result, fmt.Errorf("parse grok output: %w: %s", parseErr, textutil.Truncate(string(stdout), 2000))
	}
	if res.Type == "error" {
		if le := limitErrorFor("grok", res.Message); le != nil {
			return result, le
		}
		return result, fmt.Errorf("grok run ended with error: %s", textutil.Truncate(res.Message, 2000))
	}
	return result, nil
}
