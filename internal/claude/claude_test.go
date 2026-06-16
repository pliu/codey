package claude

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stubClaude puts a fake `claude` executable on PATH that prints the given
// shell-quoted JSON (with "$@" available for arg echoing).
func stubClaude(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "claude")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestRunParsesResultAndPassesArgs(t *testing.T) {
	// Echo the CLI args back inside the result so the test can assert them.
	stubClaude(t, `printf '{"type":"result","subtype":"success","is_error":false,"session_id":"s-123","result":"args: %s","total_cost_usd":0.5}' "$*"`)

	res, err := Run(context.Background(), t.TempDir(), "do the thing", "prev-session")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.SessionID != "s-123" || res.TotalCostUSD != 0.5 {
		t.Fatalf("result = %+v", res)
	}
	for _, want := range []string{
		"-p", "--output-format json", "--dangerously-skip-permissions",
		"--resume prev-session", "do the thing",
	} {
		if !strings.Contains(res.Result, want) {
			t.Errorf("CLI args missing %q: %s", want, res.Result)
		}
	}
}

func TestRunOmitsResumeWhenEmpty(t *testing.T) {
	stubClaude(t, `printf '{"type":"result","subtype":"success","session_id":"s-1","result":"args: %s"}' "$*"`)
	res, err := Run(context.Background(), t.TempDir(), "task", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Result, "--resume") {
		t.Fatalf("--resume should be omitted for new sessions: %s", res.Result)
	}
}

func TestRunErrorSubtype(t *testing.T) {
	stubClaude(t, `printf '{"type":"result","subtype":"error_max_turns","is_error":true,"session_id":"s-1","result":"ran out"}'`)
	if _, err := Run(context.Background(), t.TempDir(), "task", ""); err == nil {
		t.Fatal("error subtype should return an error")
	} else if !strings.Contains(err.Error(), "error_max_turns") {
		t.Fatalf("error should name the subtype: %v", err)
	}
}

func TestRunMissingSessionID(t *testing.T) {
	stubClaude(t, `printf '{"type":"result","subtype":"success","result":"ok"}'`)
	if _, err := Run(context.Background(), t.TempDir(), "task", ""); err == nil {
		t.Fatal("missing session_id should return an error")
	}
}

func TestRunNonZeroExit(t *testing.T) {
	stubClaude(t, `echo "boom" >&2; exit 1`)
	if _, err := Run(context.Background(), t.TempDir(), "task", ""); err == nil {
		t.Fatal("non-zero exit should return an error")
	} else if !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error should include stderr: %v", err)
	}
}
