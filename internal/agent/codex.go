package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"

	"github.com/pliu/codey/internal/textutil"
)

// Codex drives the OpenAI Codex CLI (`codex exec`).
type Codex struct {
	// Model is an optional model override (codex's default is used if empty).
	Model string
}

var _ Agent = Codex{}

func (Codex) Name() string { return "codex" }

// Available reports whether the `codex` CLI is installed on this host.
func (Codex) Available() bool { return cliInstalled("codex") }

// codexEvent is one line of `codex exec --json` output (JSONL). The schema
// carries the session id on a "thread.started" event and the agent's output
// on "agent_message" items (which may be emitted flat or wrapped in an
// "item" envelope, so both shapes are handled).
type codexEvent struct {
	Type     string      `json:"type"`
	ThreadID string      `json:"thread_id"`
	Model    string      `json:"model"`
	Text     string      `json:"text"`
	Message  string      `json:"message"`
	Error    string      `json:"error"`
	Item     *codexItem  `json:"item"`
	Usage    *codexUsage `json:"usage"`
}

type codexItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// codexUsage holds token counts from a usage event. Codex reports these as
// cumulative totals for the whole thread — including turns from earlier
// invocations when resuming — not per-event increments.
type codexUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
}

// codexResumeState is the opaque state carried between runs of one codex
// thread (via Result.ResumeState): the last cumulative usage snapshot, tagged
// with the thread it belongs to so state from another conversation is never
// applied.
type codexResumeState struct {
	ThreadID string     `json:"thread_id"`
	Usage    codexUsage `json:"usage"`
}

// codexPrevUsage decodes the usage baseline for a resumed thread. State that
// is absent, malformed, or recorded for a different thread yields a zero
// baseline, which prices the thread's full reported usage (the pre-baseline
// behavior).
func codexPrevUsage(resumeID, resumeState string) codexUsage {
	if resumeID == "" || resumeState == "" {
		return codexUsage{}
	}
	var st codexResumeState
	if json.Unmarshal([]byte(resumeState), &st) != nil || st.ThreadID != resumeID {
		return codexUsage{}
	}
	return st.Usage
}

type codexTokenPrice struct {
	InputPerM       float64
	CachedInputPerM float64
	OutputPerM      float64
}

const codexDefaultModel = "gpt-5.5"

// Standard OpenAI API text-token prices per 1M tokens. Codex's JSONL output
// reports usage, not dollars, so keep this table aligned with API pricing docs.
var codexTokenPrices = map[string]codexTokenPrice{
	"gpt-5.6-sol":   {InputPerM: 5, CachedInputPerM: 0.5, OutputPerM: 30},
	"gpt-5.6-terra": {InputPerM: 2.5, CachedInputPerM: 0.25, OutputPerM: 15},
	"gpt-5.6-luna":  {InputPerM: 1, CachedInputPerM: 0.1, OutputPerM: 6},
	"gpt-5.5":       {InputPerM: 5, CachedInputPerM: 0.5, OutputPerM: 30},
	"gpt-5.5-pro":   {InputPerM: 30, CachedInputPerM: 30, OutputPerM: 180},
	"gpt-5.4":       {InputPerM: 2.5, CachedInputPerM: 0.25, OutputPerM: 15},
	"gpt-5.4-mini":  {InputPerM: 0.75, CachedInputPerM: 0.075, OutputPerM: 4.5},
	"gpt-5.4-nano":  {InputPerM: 0.2, CachedInputPerM: 0.02, OutputPerM: 1.25},
	"gpt-5.4-pro":   {InputPerM: 30, CachedInputPerM: 30, OutputPerM: 180},
	"gpt-5.2":       {InputPerM: 1.75, CachedInputPerM: 0.175, OutputPerM: 14},
	"gpt-5.2-pro":   {InputPerM: 21, CachedInputPerM: 21, OutputPerM: 168},
	"gpt-5.1":       {InputPerM: 1.25, CachedInputPerM: 0.125, OutputPerM: 10},
	"gpt-5":         {InputPerM: 1.25, CachedInputPerM: 0.125, OutputPerM: 10},
	"gpt-5-mini":    {InputPerM: 0.25, CachedInputPerM: 0.025, OutputPerM: 2},
	"gpt-5-nano":    {InputPerM: 0.05, CachedInputPerM: 0.005, OutputPerM: 0.4},
	"gpt-5-pro":     {InputPerM: 15, CachedInputPerM: 15, OutputPerM: 120},
	"gpt-4.1":       {InputPerM: 2, CachedInputPerM: 0.5, OutputPerM: 8},
	"gpt-4.1-mini":  {InputPerM: 0.4, CachedInputPerM: 0.1, OutputPerM: 1.6},
	"gpt-4.1-nano":  {InputPerM: 0.1, CachedInputPerM: 0.025, OutputPerM: 0.4},
	"o3":            {InputPerM: 2, CachedInputPerM: 0.5, OutputPerM: 8},
	"o4-mini":       {InputPerM: 1.1, CachedInputPerM: 0.275, OutputPerM: 4.4},
}

// Run executes one Codex turn. Codex persists sessions itself, so resume by
// thread id works across restarts. The sandbox/approval bypass makes it fully
// unattended (this process already runs in an isolated workspace).
func (c Codex) Run(ctx context.Context, workdir, prompt, resumeID, resumeState string) (*Result, error) {
	args := []string{"exec"}
	if resumeID != "" {
		args = append(args, "resume", resumeID)
	}
	args = append(args, "--json", "--dangerously-bypass-approvals-and-sandbox")
	if c.Model != "" {
		args = append(args, "--model", c.Model)
	}
	args = append(args, prompt)

	cmd := exec.CommandContext(ctx, "codex", args...)
	cmd.Dir = workdir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()

	sessionID, message, costUSD, lastUsage, codexErr := parseCodexOutput(stdout.Bytes(), c.Model, codexPrevUsage(resumeID, resumeState))
	if resumeID != "" {
		// Resuming keeps the original thread id; prefer it for stability.
		sessionID = resumeID
	}
	result := &Result{SessionID: sessionID, Result: message, CostUSD: costUSD}
	if sessionID != "" {
		// Hand the thread's latest cumulative usage back to the caller (even on
		// error paths: any partial usage was billed above, so the next resume
		// must start from this baseline rather than re-price it).
		if b, err := json.Marshal(codexResumeState{ThreadID: sessionID, Usage: lastUsage}); err == nil {
			result.ResumeState = string(b)
		}
	}
	if runErr != nil {
		detail := codexErr
		if detail == "" {
			detail = textutil.Truncate(stderr.String(), 2000)
		}
		if le := limitErrorFor("codex", codexErr+"\n"+stderr.String()); le != nil {
			return result, le
		}
		return result, fmt.Errorf("codex failed: %w: %s", runErr, detail)
	}
	if codexErr != "" {
		if le := limitErrorFor("codex", codexErr); le != nil {
			return result, le
		}
		return result, fmt.Errorf("codex run reported an error: %s", textutil.Truncate(codexErr, 2000))
	}
	if sessionID == "" {
		return result, fmt.Errorf("codex output missing thread id: %s", textutil.Truncate(stdout.String(), 2000))
	}
	return result, nil
}

// parseCodexOutput scans the JSONL stream for the thread id, the last agent
// message, token usage, and any error. Lines that don't parse as JSON are skipped.
// Codex reports usage as cumulative totals for the whole thread, so each event
// is priced on its increment over the previous snapshot (at the model in effect
// at that point). prevUsage is the baseline from the last run of a resumed
// thread — without it a resumed run would re-price every earlier turn — and
// lastUsage is the final snapshot to persist as the next run's baseline
// (prevUsage unchanged when the stream carried no usage events).
func parseCodexOutput(out []byte, configuredModel string, prevUsage codexUsage) (sessionID, message string, costUSD float64, lastUsage codexUsage, errMsg string) {
	model := configuredModel
	if model == "" {
		model = codexDefaultModel
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024) // allow long lines
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] != '{' {
			continue
		}
		var e codexEvent
		if json.Unmarshal([]byte(line), &e) != nil {
			continue
		}
		if e.Model != "" {
			model = e.Model
		}
		if e.Usage != nil {
			costUSD += codexUsageCostUSD(codexUsageDelta(*e.Usage, prevUsage), model)
			prevUsage = *e.Usage
		}
		switch {
		case e.ThreadID != "":
			sessionID = e.ThreadID
		case e.Type == "agent_message" && e.Text != "":
			message = e.Text
		case e.Item != nil && e.Item.Type == "agent_message" && e.Item.Text != "":
			message = e.Item.Text
		case e.Type == "error" || e.Type == "turn.failed":
			if e.Error != "" {
				errMsg = e.Error
			} else if e.Message != "" {
				errMsg = e.Message
			} else {
				errMsg = "codex reported a failure"
			}
		}
	}
	return sessionID, message, costUSD, prevUsage, errMsg
}

// codexUsageDelta returns the increment between two cumulative usage
// snapshots. Components are clamped at zero in case a counter ever resets.
func codexUsageDelta(cur, prev codexUsage) codexUsage {
	return codexUsage{
		InputTokens:           max(0, cur.InputTokens-prev.InputTokens),
		CachedInputTokens:     max(0, cur.CachedInputTokens-prev.CachedInputTokens),
		OutputTokens:          max(0, cur.OutputTokens-prev.OutputTokens),
		ReasoningOutputTokens: max(0, cur.ReasoningOutputTokens-prev.ReasoningOutputTokens),
	}
}

func codexUsageCostUSD(u codexUsage, model string) float64 {
	price, ok := codexTokenPrices[normalizeCodexModel(model)]
	if !ok {
		return 0
	}
	cached := max(0, min(u.CachedInputTokens, u.InputTokens))
	uncached := max(0, u.InputTokens-cached)
	return ((float64(uncached) * price.InputPerM) +
		(float64(cached) * price.CachedInputPerM) +
		(float64(u.OutputTokens) * price.OutputPerM)) / 1_000_000
}

func normalizeCodexModel(model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return model
	}
	if base, _, ok := strings.Cut(model, " "); ok {
		model = base
	}
	model = strings.TrimSuffix(model, "-latest")
	for {
		i := strings.LastIndex(model, "-")
		if i == -1 {
			return model
		}
		suffix := model[i+1:]
		if len(suffix) != 8 {
			return model
		}
		for _, r := range suffix {
			if r < '0' || r > '9' {
				return model
			}
		}
		model = model[:i]
	}
}
