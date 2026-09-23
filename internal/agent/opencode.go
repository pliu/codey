package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// OpenCode drives the opencode CLI (`opencode run`).
type OpenCode struct {
	// Model is an optional model override (provider/model, e.g. "anthropic/claude-opus-5-5");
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
	Type      string              `json:"type"`
	Text      string              `json:"text"`
	MessageID string              `json:"messageID"`
	Cost      float64             `json:"cost"`
	Tokens    *opencodeTokenUsage `json:"tokens"`
}

// opencodeTokenUsage is the token breakdown a step_finish part carries. The
// buckets are disjoint — the reported total is input + output + reasoning +
// cache.read — so reasoning is not part of output and bills alongside it, and
// input excludes the cache hits counted in cache.read.
type opencodeTokenUsage struct {
	Input     int64 `json:"input"`
	Output    int64 `json:"output"`
	Reasoning int64 `json:"reasoning"`
	Cache     struct {
		Read  int64 `json:"read"`
		Write int64 `json:"write"`
	} `json:"cache"`
}

func (u *opencodeTokenUsage) empty() bool {
	return u == nil || u.Input+u.Output+u.Reasoning+u.Cache.Read+u.Cache.Write == 0
}

// opencodeTokenPrice holds per-1M-token list prices.
type opencodeTokenPrice struct {
	InputPerM     float64
	CacheReadPerM float64
	OutputPerM    float64
}

// opencodeDefaultModel prices runs that pin no model, which then use whatever
// this host's opencode is configured for.
const opencodeDefaultModel = "muse-spark-1.3-contributor-free"

// Published per-1M-token list prices, keyed by model id without its provider
// prefix. opencode reports each step's own cost, but a free tier reports it as
// zero, so priced steps that carry token counts are valued here instead. Every
// Muse Spark 1.3 tier is deliberately priced at the standard (non-contributor)
// rate: the contributor and free tiers are the same model bought on different
// terms, and list rates keep a run's cost comparable with the other agents'.
var opencodeTokenPrices = map[string]opencodeTokenPrice{
	"muse-spark-1.3-contributor-free": {InputPerM: 1.25, CacheReadPerM: 0.15, OutputPerM: 4.25},
	"muse-spark-1.3-contributor":      {InputPerM: 1.25, CacheReadPerM: 0.15, OutputPerM: 4.25},
	"muse-spark-1.3":                  {InputPerM: 1.25, CacheReadPerM: 0.15, OutputPerM: 4.25},
}

// opencodeUsageCostUSD prices one step at list rates. Reasoning tokens bill at
// the output rate; cache writes have no published premium for this provider
// (which reports none), so they price at the input rate.
func opencodeUsageCostUSD(u *opencodeTokenUsage, price opencodeTokenPrice) float64 {
	return ((float64(u.Input+u.Cache.Write) * price.InputPerM) +
		(float64(u.Cache.Read) * price.CacheReadPerM) +
		(float64(u.Output+u.Reasoning) * price.OutputPerM)) / 1_000_000
}

// normalizeOpenCodeModel reduces a provider/model id to a price-table key by
// dropping the provider prefix ("opencode/muse-spark-1.3-contributor-free").
// An unset model is the host's own default.
func normalizeOpenCodeModel(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		return opencodeDefaultModel
	}
	if _, base, ok := strings.Cut(model, "/"); ok {
		model = base
	}
	return model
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
// step's own cost and tokens (not conversation totals, unlike codex), so a
// resumed run is priced from its own events.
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

	sessionID, message, costUSD, errMsg := parseOpenCodeOutput(stdout, o.Model)
	if resumeID != "" {
		// Resuming keeps the original session id; prefer it for stability, so
		// a resumed run that is cut short before printing anything still names
		// the conversation to resume.
		sessionID = resumeID
	}
	result := &Result{SessionID: sessionID, Result: message, CostUSD: costUSD}
	return finishRun(runOutcome{
		name: "opencode", result: result, runErr: runErr, stdout: stdout, stderr: stderr,
		detail: errMsg, reported: errMsg, needsID: true,
	})
}

// parseOpenCodeOutput scans the JSONL stream for the session id, the final
// assistant message, the total cost of this run, and any fatal error. Lines
// that don't parse as JSON are skipped. The assistant's text parts arrive
// grouped by message, so the result is the text of the last message.
//
// Steps carry both their own cost and their own token counts, and both are
// summed. Token-priced cost wins whenever the run's model is priced and any
// step reported counts: the free tier stamps every step cost 0, so the reported
// figure would value the whole run at nothing. The reported cost is the
// fallback for an unpriced model or a stream without token counts.
func parseOpenCodeOutput(out []byte, model string) (sessionID, message string, costUSD float64, errMsg string) {
	price, priced := opencodeTokenPrices[normalizeOpenCodeModel(model)]
	var reportedCost, tokenCost float64
	tokensSeen := false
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
			reportedCost += e.Part.Cost
			if priced && !e.Part.Tokens.empty() {
				tokensSeen = true
				tokenCost += opencodeUsageCostUSD(e.Part.Tokens, price)
			}
		case e.Type == "error":
			if e.Error != nil && e.Error.Data.Message != "" {
				errMsg = e.Error.Data.Message
			} else {
				errMsg = "opencode reported a failure"
			}
		}
	}
	if tokensSeen {
		return sessionID, lastMessage, tokenCost, errMsg
	}
	return sessionID, lastMessage, reportedCost, errMsg
}
