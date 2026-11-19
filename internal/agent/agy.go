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
// id for later resumes, the terminal status, the agent's free-text response
// (or the failure in error), and the run's token usage.
type agyResult struct {
	ConversationID string   `json:"conversation_id"`
	Status         string   `json:"status"`
	Response       string   `json:"response"`
	Error          string   `json:"error"`
	Usage          agyUsage `json:"usage"`
}

// agyUsage holds the token counts agy reports for a run. Two of the envelope's
// fields are deliberately absent because pricing them would double-count:
// thinking_tokens are already part of output_tokens, and total_tokens is
// input plus output alone — cache reads sit outside it, so they are billed on
// top of the full input count rather than as a discounted slice of it.
type agyUsage struct {
	InputTokens     int64 `json:"input_tokens"`
	OutputTokens    int64 `json:"output_tokens"`
	CacheReadTokens int64 `json:"cache_read_tokens"`
}

// agyTokenPrice holds per-1M-token list prices.
type agyTokenPrice struct {
	InputPerM     float64
	CacheReadPerM float64
	OutputPerM    float64
}

// agyDefaultModel prices a run that pins no --model, which then takes whatever
// this host's agy is configured for — the CLI's first-listed preset. The
// envelope never names the model that ran, so an unpinned run cannot be priced
// against anything better than this assumption.
const agyDefaultModel = "gemini-4-neon-high"

// Published Gemini API list prices per 1M tokens, keyed by model slug without
// its reasoning-effort suffix. agy's envelope reports token usage, not dollars,
// so keep this table aligned with the pricing docs.
//
// These are standard list rates, never introductory ones: Gemini 4 Argon and
// Carbon bill at half these figures under an introductory rate through
// 2026-11-30, and Gemini 3.8/3.7/3.6 Flash bill at half through 2026-12-31.
// All are priced at their standard rates here anyway, so a run's recorded cost
// doesn't jump when an introductory rate lapses.
//
// Gemini 3.1 Pro bills 2x input and 1.5x output above 200k prompt tokens. The
// envelope reports a run's totals across all of its turns rather than any one
// request's prompt size, so that band cannot be detected here and long-context
// runs price low — the same blind spot as Codex's long-context band.
//
// The orchestrator presets (gemini-pro-orchestrator-*) and the models agy
// serves from other providers (Claude, GPT-OSS) are left out on purpose:
// Antigravity publishes no standalone per-token list rate for them, so they
// price at 0 like any unknown model.
var agyTokenPrices = map[string]agyTokenPrice{
	"gemini-4-argon":    {InputPerM: 4, CacheReadPerM: 0.2, OutputPerM: 20},
	"gemini-4-carbon":   {InputPerM: 4, CacheReadPerM: 0.2, OutputPerM: 20},
	"gemini-4-neon":     {InputPerM: 3, CacheReadPerM: 0.15, OutputPerM: 15},
	"gemini-4-hydrogen": {InputPerM: 1.5, CacheReadPerM: 0.075, OutputPerM: 7.5},
	"gemini-3.8-flash":  {InputPerM: 1.5, CacheReadPerM: 0.15, OutputPerM: 7.5},
	"gemini-3.7-flash":  {InputPerM: 1.5, CacheReadPerM: 0.15, OutputPerM: 7.5},
	"gemini-3.6-flash":  {InputPerM: 1.5, CacheReadPerM: 0.15, OutputPerM: 7.5},
	"gemini-3.1-pro":    {InputPerM: 2, CacheReadPerM: 0.2, OutputPerM: 12},
}

// agyEffortSuffixes are the reasoning-effort variants agy appends to a model
// slug ("gemini-4-neon-xhigh"). Effort changes how many tokens a run spends,
// not the rate those tokens pay, so every variant folds onto one price key.
var agyEffortSuffixes = []string{"-xhigh", "-high", "-medium", "-low"}

// normalizeAgyModel maps a configured model slug to a price-table key by
// dropping its effort suffix. An unset model is the host's own default.
func normalizeAgyModel(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		model = agyDefaultModel
	}
	for _, suffix := range agyEffortSuffixes {
		if base, ok := strings.CutSuffix(model, suffix); ok {
			return base
		}
	}
	return model
}

// agyUsageCostUSD prices one run at list rates. An unpriced model leaves the
// cost at 0, as it does for Codex.
func agyUsageCostUSD(u agyUsage, model string) float64 {
	price, ok := agyTokenPrices[normalizeAgyModel(model)]
	if !ok {
		return 0
	}
	return ((float64(u.InputTokens) * price.InputPerM) +
		(float64(u.CacheReadTokens) * price.CacheReadPerM) +
		(float64(u.OutputTokens) * price.OutputPerM)) / 1_000_000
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
// unattended. Resume state is unused: the envelope's usage is read as the run's
// own, alongside its own num_turns and duration_seconds, so a resumed run is
// priced from its envelope with no baseline to carry. If agy turns out to
// report a conversation's cumulative usage instead, resumed turns would
// double-count and this needs Codex's stored-baseline treatment.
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
		result.CostUSD = agyUsageCostUSD(res.Usage, a.Model)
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
