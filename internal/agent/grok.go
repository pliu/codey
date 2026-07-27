package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"

	"github.com/pliu/codey/internal/textutil"
)

// Grok drives the Grok Build CLI (`grok -p`).
type Grok struct {
	// Model is an optional model override (grok's default is used if empty).
	Model string
}

var _ Agent = Grok{}

func (Grok) Name() string { return "grok" }

// Available reports whether the `grok` CLI is installed on this host.
func (Grok) Available() bool { return cliInstalled("grok") }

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
// --resume works across server restarts. --yolo auto-approves tool use
// because this runs unattended. Resume state is unused: each JSON result
// already reports that prompt's own cost (not session-cumulative).
func (g Grok) Run(ctx context.Context, workdir, prompt, resumeID, _ string) (*Result, error) {
	// -p takes the prompt as its value (not a trailing positional like claude).
	args := []string{"-p", prompt, "--output-format", "json", "--yolo"}
	if resumeID != "" {
		args = append(args, "--resume", resumeID)
	}
	if g.Model != "" {
		args = append(args, "--model", g.Model)
	}

	cmd := exec.CommandContext(ctx, "grok", args...)
	cmd.Dir = workdir
	cmd.Env = agentEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()

	var res grokResult
	parseErr := json.Unmarshal(stdout.Bytes(), &res)
	var result *Result
	if parseErr == nil {
		result = &Result{
			SessionID: res.SessionID,
			Result:    res.Text,
			CostUSD:   res.TotalCostUSD,
		}
	}

	if runErr != nil {
		detail := stderr.String()
		if parseErr == nil && res.Type == "error" && res.Message != "" {
			detail = res.Message
		}
		if le := limitErrorFor("grok", detail+"\n"+stdout.String()); le != nil {
			return result, le
		}
		return result, fmt.Errorf("grok failed: %w: %s", runErr, textutil.Truncate(detail, 2000))
	}
	if parseErr != nil {
		return nil, fmt.Errorf("parse grok output: %w: %s", parseErr, textutil.Truncate(stdout.String(), 2000))
	}
	if res.Type == "error" {
		if le := limitErrorFor("grok", res.Message); le != nil {
			return result, le
		}
		return result, fmt.Errorf("grok run ended with error: %s", textutil.Truncate(res.Message, 2000))
	}
	if res.SessionID == "" {
		return result, fmt.Errorf("grok output missing sessionId")
	}
	return result, nil
}
