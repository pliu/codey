package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

// Codex drives the OpenAI Codex CLI (`codex exec`).
type Codex struct {
	// Model is an optional model override (codex's default is used if empty).
	Model string
}

var _ Agent = Codex{}

func (Codex) Name() string { return "codex" }

// codexEvent is one line of `codex exec --json` output (JSONL). The schema
// carries the session id on a "thread.started" event and the agent's output
// on "agent_message" items (which may be emitted flat or wrapped in an
// "item" envelope, so both shapes are handled).
type codexEvent struct {
	Type     string     `json:"type"`
	ThreadID string     `json:"thread_id"`
	Text     string     `json:"text"`
	Message  string     `json:"message"`
	Error    string     `json:"error"`
	Item     *codexItem `json:"item"`
}

type codexItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// Run executes one Codex turn. Codex persists sessions itself, so resume by
// thread id works across restarts. The sandbox/approval bypass makes it fully
// unattended (this process already runs in an isolated workspace).
func (c Codex) Run(ctx context.Context, workdir, prompt, resumeID string) (*Result, error) {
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

	sessionID, message, codexErr := parseCodexOutput(stdout.Bytes())
	if runErr != nil {
		detail := codexErr
		if detail == "" {
			detail = truncate(stderr.String(), 2000)
		}
		if le := limitErrorFor("codex", codexErr+"\n"+stderr.String()); le != nil {
			return nil, le
		}
		return nil, fmt.Errorf("codex failed: %w: %s", runErr, detail)
	}
	if codexErr != "" {
		if le := limitErrorFor("codex", codexErr); le != nil {
			return nil, le
		}
		return nil, fmt.Errorf("codex run reported an error: %s", truncate(codexErr, 2000))
	}
	if sessionID == "" {
		return nil, fmt.Errorf("codex output missing thread id: %s", truncate(stdout.String(), 2000))
	}
	if resumeID != "" {
		// Resuming keeps the original thread id; prefer it for stability.
		sessionID = resumeID
	}
	return &Result{SessionID: sessionID, Result: message}, nil
}

// parseCodexOutput scans the JSONL stream for the thread id, the last agent
// message, and any error. Lines that don't parse as JSON are skipped.
func parseCodexOutput(out []byte) (sessionID, message, errMsg string) {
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
	return sessionID, message, errMsg
}
