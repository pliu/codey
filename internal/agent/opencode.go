package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/pliu/codey/internal/textutil"
)

// OpenCode drives the opencode CLI (`opencode run`).
type OpenCode struct {
	// Model is an optional model override (provider/model, e.g. "anthropic/claude-sonnet-4");
	// opencode's default is used if empty.
	Model string
}

var _ Agent = OpenCode{}

func (OpenCode) Name() string { return "opencode" }

// Available reports whether the `opencode` CLI is installed on this host and
// has at least one provider credential: `opencode auth list` prints the table
// header and a "0 credentials" count line without any.
func (OpenCode) Available() bool {
	return cliInstalled("opencode") && cliReady("opencode", opencodeLoggedIn, "auth", "list")
}

// opencodeCredentialsRe matches the credential count `opencode auth list`
// reports on its last line, e.g. "└  1 credentials" (the word is always
// plural). Box-drawing characters and ANSI escapes surround it, but the count
// and word are plain text.
var opencodeCredentialsRe = regexp.MustCompile(`(?i)(\d+)\s+credentials`)

// opencodeLoggedIn reads `opencode auth list`. A "0 credentials" count is a
// confirmed negative; anything else — the command missing or failing, or any
// count above zero — reads as ready (fail open, like every CLI probe).
func opencodeLoggedIn(stdout, stderr string) bool {
	m := opencodeCredentialsRe.FindStringSubmatch(strings.Join([]string{stdout, stderr}, "\n"))
	if m == nil {
		return true
	}
	n, _ := strconv.Atoi(m[1])
	return n > 0
}

// opencodeEvent is one line of `opencode run --format json` output (JSONL).
// Every event carries the session id at the top level; the interesting ones
// are "text" (the model's output, via part.text), "step_finish" (which reports
// that step's cost via part.cost), and "error" (a fatal run failure).
type opencodeEvent struct {
	Type      string         `json:"type"`
	SessionID string         `json:"sessionID"`
	Part      *opencodePart  `json:"part"`
	Error     *opencodeError `json:"error"`
}

type opencodePart struct {
	Type      string  `json:"type"`
	Text      string  `json:"text"`
	MessageID string  `json:"messageID"`
	Cost      float64 `json:"cost"`
}

// opencodeError is the error object an "error" event carries, e.g.
// {"name":"UnknownError","data":{"message":"..."}}.
type opencodeError struct {
	Name string `json:"name"`
	Data struct {
		Message string `json:"message"`
	} `json:"data"`
}

// Run executes one opencode turn. opencode persists sessions itself, so
// --session resumes one (including across server restarts), but it mints its
// own id for a new conversation and names it in the first stream event, so a
// fresh run's id is only known once the CLI prints — a run killed before then
// leaves nothing to resume, like Codex. --auto auto-approves tool use because
// this runs unattended. Resume state is unused: each step_finish reports that
// step's own cost, so a resumed run is priced from its own events.
func (o OpenCode) Run(ctx context.Context, workdir, prompt, resumeID, _ string) (*Result, error) {
	args := []string{"run", "--format", "json", "--auto"}
	if resumeID != "" {
		args = append(args, "--session", resumeID)
	}
	if o.Model != "" {
		args = append(args, "--model", o.Model)
	}
	args = append(args, prompt)

	stdout, stderr, runErr := runCLI(ctx, workdir, "opencode", args...)

	sessionID, message, costUSD, errMsg := parseOpenCodeOutput(stdout)
	if resumeID != "" {
		// Resuming keeps the original session id; prefer it for stability, so
		// a resumed run that is cut short before printing anything still names
		// the conversation to resume.
		sessionID = resumeID
	}
	result := &Result{SessionID: sessionID, Result: message, CostUSD: costUSD}
	if runErr != nil {
		// The reported message is bounded like every other message this
		// returns; it is empty when the stream carried no error event, which
		// is where stderr takes over.
		detail := textutil.Truncate(errMsg, 2000)
		if detail == "" {
			detail = textutil.Truncate(string(stderr), 2000)
		}
		if le := limitErrorFor("opencode", detail+"\n"+string(stdout)); le != nil {
			return result, le
		}
		return result, fmt.Errorf("opencode failed: %w: %s", runErr, detail)
	}
	if errMsg != "" {
		if le := limitErrorFor("opencode", errMsg); le != nil {
			return result, le
		}
		return result, fmt.Errorf("opencode run reported an error: %s", textutil.Truncate(errMsg, 2000))
	}
	if sessionID == "" {
		return result, fmt.Errorf("opencode output missing session id: %s", textutil.Truncate(string(stdout), 2000))
	}
	return result, nil
}

// parseOpenCodeOutput scans the JSONL stream for the session id, the final
// assistant message, the total cost of this run, and any fatal error. Lines
// that don't parse as JSON are skipped. The assistant's text parts arrive
// grouped by message, so the result is the text of the last message; step costs
// are per step (observed, not session-cumulative), so they are summed.
func parseOpenCodeOutput(out []byte) (sessionID, message string, costUSD float64, errMsg string) {
	lastMessage := ""
	lastMessageID := ""
	for raw := range bytes.Lines(out) {
		line := bytes.TrimSpace(raw)
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var e opencodeEvent
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		if e.SessionID != "" {
			sessionID = e.SessionID
		}
		switch {
		case e.Type == "text" && e.Part != nil && e.Part.Type == "text":
			if e.Part.MessageID != lastMessageID {
				lastMessageID = e.Part.MessageID
				lastMessage = ""
			}
			if lastMessage != "" {
				lastMessage += "\n"
			}
			lastMessage += e.Part.Text
		case e.Type == "step_finish" && e.Part != nil:
			costUSD += e.Part.Cost
		case e.Type == "error":
			if e.Error != nil && e.Error.Data.Message != "" {
				errMsg = e.Error.Data.Message
			} else {
				errMsg = "opencode reported a failure"
			}
		}
	}
	return sessionID, lastMessage, costUSD, errMsg
}
