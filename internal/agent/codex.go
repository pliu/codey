package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

// Available reports whether the `codex` CLI is installed on this host and
// logged in.
func (Codex) Available() bool {
	return cliInstalled("codex") && cliReady("codex", codexLoggedIn, "login", "status")
}

// codexLoggedIn reads `codex login status`, which prints "Not logged in"
// without credentials and "Logged in using ..." with them. Any other output is
// not a confirmed negative and reads as ready.
func codexLoggedIn(stdout, stderr string) bool {
	return !strings.Contains(strings.ToLower(stdout+"\n"+stderr), "not logged in")
}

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

	stdout, stderr, runErr := runCLI(ctx, workdir, "codex", args...)

	sessionID, message, costUSD, lastUsage, codexErr := parseCodexOutput(stdout, c.Model, codexPrevUsage(resumeID, resumeState))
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
		// The reported message is bounded like every other message this
		// returns; it is empty when the stream carried no error event, which
		// is where stderr takes over.
		detail := textutil.Truncate(codexErr, 2000)
		if detail == "" {
			detail = textutil.Truncate(string(stderr), 2000)
		}
		if le := limitErrorFor("codex", codexErr+"\n"+string(stderr)); le != nil {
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
		return result, fmt.Errorf("codex output missing thread id: %s", textutil.Truncate(string(stdout), 2000))
	}
	return result, nil
}

// parseCodexOutput scans the JSONL stream for the thread id, the last agent
// message, token usage, and any error. Lines that don't parse as JSON are
// skipped. Lines are split without a length cap: the whole stream is already
// in memory, so capping one line would only risk dropping the tail of a run —
// the thread id, the final message, the usage totals — over a single long
// event.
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
	for raw := range bytes.Lines(out) {
		line := bytes.TrimSpace(raw)
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var e codexEvent
		if json.Unmarshal(line, &e) != nil {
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
