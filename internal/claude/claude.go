// Package claude runs headless Claude Code sessions via the claude CLI.
package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
)

// Result is the JSON the Claude Code CLI prints with --output-format json.
type Result struct {
	Type         string  `json:"type"`
	Subtype      string  `json:"subtype"`
	IsError      bool    `json:"is_error"`
	SessionID    string  `json:"session_id"`
	Result       string  `json:"result"`
	NumTurns     int     `json:"num_turns"`
	TotalCostUSD float64 `json:"total_cost_usd"`
}

// Run executes one Claude Code turn in workdir. If resumeSessionID is
// non-empty, the existing session is resumed with full prior context; Claude
// Code persists sessions on disk itself, so resume works across server
// restarts. Permission checks are bypassed because this runs unattended.
func Run(ctx context.Context, workdir, prompt, resumeSessionID string) (*Result, error) {
	args := []string{"-p", "--output-format", "json", "--dangerously-skip-permissions"}
	if resumeSessionID != "" {
		args = append(args, "--resume", resumeSessionID)
	}
	args = append(args, prompt)

	cmd := exec.CommandContext(ctx, "claude", args...)
	cmd.Dir = workdir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("claude failed: %w: %s", err, truncate(stderr.String(), 2000))
	}

	var res Result
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		return nil, fmt.Errorf("parse claude output: %w: %s", err, truncate(stdout.String(), 2000))
	}
	if res.IsError || (res.Subtype != "" && res.Subtype != "success") {
		return nil, fmt.Errorf("claude run ended with %q: %s", res.Subtype, truncate(res.Result, 2000))
	}
	if res.SessionID == "" {
		return nil, fmt.Errorf("claude output missing session_id")
	}
	return &res, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
