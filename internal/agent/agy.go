package agent

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

// Agy drives the Google Antigravity CLI (`agy -p`).
type Agy struct {
	// Model is an optional model override (a model slug from `agy models`,
	// e.g. "gemini-3.8-flash-medium"); agy's default is used if empty.
	Model string
}

var _ Agent = Agy{}

func (Agy) Name() string { return "agy" }

// Available reports whether the `agy` CLI is installed on this host and
// authenticated. `agy models` lists the model slugs for the signed-in account;
// a run with no cached credentials exits with an `authentication required`
// error instead of hanging, which is the confirmed negative probed for here.
func (Agy) Available() bool {
	return cliInstalled("agy") && cliReady("agy", agyLoggedIn, "models")
}

// agyLoggedIn reads `agy models`. An authentication error is a confirmed
// negative; anything else — the command missing or reworded, or any model
// list — reads as ready (fail open, like every CLI probe).
func agyLoggedIn(stdout, stderr string) bool {
	low := strings.ToLower(stdout + "\n" + stderr)
	for _, p := range []string{"authentication required", "not authenticated", "not logged in"} {
		if strings.Contains(low, p) {
			return false
		}
	}
	return true
}

// agyResult is the JSON envelope the agy CLI prints with
// `--output-format json`: one object on completion carrying the conversation
// id for later resumes, the terminal status, and the agent's free-text
// response (or the failure in error).
type agyResult struct {
	ConversationID string `json:"conversation_id"`
	Status         string `json:"status"`
	Response       string `json:"response"`
	Error          string `json:"error"`
}

// agyPrintTimeoutMargin keeps agy's own print-mode deadline clear of codey's.
// agy self-terminates at --print-timeout (5 minutes by default) and reports it
// as an ordinary run failure, which is neither checkpointed nor resumed — so
// without this every turn over that limit would be lost well before
// AgentTimeout, unlike every other agent, which runs until codey stops it.
// Padding past the caller's deadline leaves codey's timeout the one that
// fires, and with it the checkpoint-and-resume path.
const agyPrintTimeoutMargin = time.Minute

// agyUnboundedPrintTimeout is what a caller with no deadline gets: there is
// nothing to pad, and agy still requires a value that won't preempt the turn.
const agyUnboundedPrintTimeout = 24 * time.Hour

// agyPrintTimeout is the --print-timeout to hand agy for a run under ctx.
func agyPrintTimeout(ctx context.Context) time.Duration {
	deadline, ok := ctx.Deadline()
	if !ok {
		return agyUnboundedPrintTimeout
	}
	timeout := time.Until(deadline) + agyPrintTimeoutMargin
	if timeout < agyPrintTimeoutMargin {
		// The deadline has already passed; the run is over before it starts,
		// but the flag still needs a positive duration to parse.
		timeout = agyPrintTimeoutMargin
	}
	return timeout.Round(time.Second)
}

// Run executes one agy turn in headless (print) mode. agy persists
// conversations itself, so --conversation resumes one (including across server
// restarts), but it mints its own id for a new conversation and reports it in
// the result envelope, so a fresh run's id is only known once the CLI prints —
// a run killed before then leaves nothing to resume, like Codex and opencode.
// --dangerously-skip-permissions auto-approves tool use because this runs
// unattended. Resume state is unused: the envelope reports token usage, not
// dollars, so there is no per-run cost to attribute (recorded as 0).
func (a Agy) Run(ctx context.Context, workdir, prompt, resumeID, _ string) (*Result, error) {
	args := []string{"-p", prompt, "--output-format", "json", "--dangerously-skip-permissions",
		"--print-timeout", agyPrintTimeout(ctx).String()}
	if resumeID != "" {
		args = append(args, "--conversation", resumeID)
	}
	if a.Model != "" {
		args = append(args, "--model", a.Model)
	}

	stdout, stderr, runErr := runCLI(ctx, workdir, "agy", args...)

	var res agyResult
	parseErr := json.Unmarshal([]byte(strings.TrimSpace(string(stdout))), &res)
	sessionID := res.ConversationID
	if resumeID != "" {
		// Resuming keeps the original conversation id; prefer it for stability,
		// so a resumed run that is cut short before printing anything still
		// names the conversation to resume.
		sessionID = resumeID
	}
	result := &Result{SessionID: sessionID}
	if parseErr == nil {
		result.Result = res.Response
	}
	// res.Error is the CLI's own account of a failure (an invalid model
	// selection reports the whole model list); a non-SUCCESS status without
	// one is still a failure.
	reported := res.Error
	if parseErr == nil && reported == "" && res.Status != "" && res.Status != "SUCCESS" {
		reported = "run ended with status " + res.Status
	}
	return finishRun(runOutcome{
		name: "agy", result: result, runErr: runErr, stdout: stdout, stderr: stderr,
		detail: res.Error, parseErr: parseErr, reported: reported, needsID: true,
	})
}
