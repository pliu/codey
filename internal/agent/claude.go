package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
)

// ClaudeCode drives the Claude Code CLI (`claude -p`).
type ClaudeCode struct {
	// Model is an optional model override (claude's default is used if empty).
	Model string
}

var _ Agent = ClaudeCode{}

func (ClaudeCode) Name() string { return "claude" }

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
// bypassed because this runs unattended.
func (c ClaudeCode) Run(ctx context.Context, workdir, prompt, resumeID string) (*Result, error) {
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
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if le := limitErrorFor("claude", stderr.String()+"\n"+stdout.String()); le != nil {
			return nil, le
		}
		return nil, fmt.Errorf("claude failed: %w: %s", err, truncate(stderr.String(), 2000))
	}

	var res claudeResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		return nil, fmt.Errorf("parse claude output: %w: %s", err, truncate(stdout.String(), 2000))
	}
	if res.IsError || (res.Subtype != "" && res.Subtype != "success") {
		if le := limitErrorFor("claude", res.Result+" "+res.Subtype); le != nil {
			return nil, le
		}
		return nil, fmt.Errorf("claude run ended with %q: %s", res.Subtype, truncate(res.Result, 2000))
	}
	if res.SessionID == "" {
		return nil, fmt.Errorf("claude output missing session_id")
	}
	return &Result{SessionID: res.SessionID, Result: res.Result, CostUSD: res.TotalCostUSD}, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
