package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"

	"github.com/pliu/codey/internal/textutil"
)

// ClaudeCode drives the Claude Code CLI (`claude -p`).
type ClaudeCode struct {
	// Model is an optional model override (claude's default is used if empty).
	Model string
}

var _ Agent = ClaudeCode{}

func (ClaudeCode) Name() string { return "claude" }

// Available reports whether the `claude` CLI is installed on this host.
func (ClaudeCode) Available() bool { return cliInstalled("claude") }

// claudeResult is the JSON the Claude Code CLI prints with --output-format json.
type claudeResult struct {
	Subtype      string  `json:"subtype"`
	IsError      bool    `json:"is_error"`
	SessionID    string  `json:"session_id"`
	Result       string  `json:"result"`
	TotalCostUSD float64 `json:"total_cost_usd"`
}

// Run executes one Claude Code turn. Claude Code persists sessions on disk
// itself, so --resume works across server restarts. Permission checks are
// bypassed because this runs unattended. Resume state is unused: the CLI
// reports each run's own cost directly.
func (c ClaudeCode) Run(ctx context.Context, workdir, prompt, resumeID, _ string) (*Result, error) {
	args := []string{"-p", "--output-format", "json", "--dangerously-skip-permissions"}
	if resumeID != "" {
		args = append(args, "--resume", resumeID)
	}
	if c.Model != "" {
		args = append(args, "--model", c.Model)
	}
	args = append(args, prompt)

	cmd := exec.CommandContext(ctx, "claude", args...)
	cmd.Dir = workdir
	cmd.Env = agentEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()

	var cliResult claudeResult
	parseErr := json.Unmarshal(stdout.Bytes(), &cliResult)
	var result *Result
	if parseErr == nil {
		result = &Result{
			SessionID: cliResult.SessionID,
			Result:    cliResult.Result,
			CostUSD:   cliResult.TotalCostUSD,
		}
	}
	if runErr != nil {
		if le := limitErrorFor("claude", stderr.String()+"\n"+stdout.String()); le != nil {
			return result, le
		}
		return result, fmt.Errorf("claude failed: %w: %s", runErr, textutil.Truncate(stderr.String(), 2000))
	}
	if parseErr != nil {
		return nil, fmt.Errorf("parse claude output: %w: %s", parseErr, textutil.Truncate(stdout.String(), 2000))
	}
	if cliResult.IsError || (cliResult.Subtype != "" && cliResult.Subtype != "success") {
		if le := limitErrorFor("claude", cliResult.Result+" "+cliResult.Subtype); le != nil {
			return result, le
		}
		return result, fmt.Errorf("claude run ended with %q: %s", cliResult.Subtype, textutil.Truncate(cliResult.Result, 2000))
	}
	if cliResult.SessionID == "" {
		return result, fmt.Errorf("claude output missing session_id")
	}
	return result, nil
}
