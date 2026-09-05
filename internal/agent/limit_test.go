package agent

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestLimitErrorFor(t *testing.T) {
	cases := []struct {
		text  string
		match bool
	}{
		{"You've hit your session limit · resets 7:30pm (America/New_York)", true},
		{"SESSION LIMIT reached", true}, // case-insensitive
		{"Your organization has disabled Claude subscription access for Claude Code · Use an Anthropic API key instead, or ask your admin to enable access", true},
		// Phrases we haven't confirmed for a real agent are intentionally not
		// matched yet (added per-agent once their real message is known).
		{"Claude AI usage limit reached", false},
		{"Error: 429 Too Many Requests", false},
		{"rate_limit_exceeded", false},
		{"normal failure: file not found", false},
		{"", false},
	}
	for _, c := range cases {
		got := limitErrorFor("claude", c.text)
		if (got != nil) != c.match {
			t.Errorf("limitErrorFor(%q) matched=%v, want %v", c.text, got != nil, c.match)
		}
	}
}

func TestLimitErrorParsesClockResetTime(t *testing.T) {
	// Claude Code's actual notice format, with a wall-clock reset time + zone.
	le := limitErrorFor("claude", "You've hit your session limit · resets 7:30pm (America/New_York)")
	if le == nil {
		t.Fatal("expected a limit error for the session-limit notice")
	}
	if le.RetryAt.IsZero() {
		t.Fatal("expected a reset time parsed from the wall-clock notice")
	}
	// The reset must land at 19:30 New York time, in the future.
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tz database unavailable: %v", err)
	}
	got := le.RetryAt.In(ny)
	if got.Hour() != 19 || got.Minute() != 30 {
		t.Fatalf("reset = %v, want 19:30 America/New_York", got)
	}
	if !le.RetryAt.After(time.Now()) {
		t.Fatalf("reset %v should be in the future", le.RetryAt)
	}
}

func TestLimitErrorWithoutResetTime(t *testing.T) {
	// A session-limit message with no parseable reset: RetryAt stays zero so the
	// manager applies its cooldown.
	le := limitErrorFor("claude", "you've hit your session limit")
	if le == nil || !le.RetryAt.IsZero() {
		t.Fatalf("expected a limit error with zero RetryAt, got %+v", le)
	}
}

func TestAsLimit(t *testing.T) {
	wrapped := fmt.Errorf("claude failed: %w", &LimitError{Agent: "claude"})
	if le := AsLimit(wrapped); le == nil || le.Agent != "claude" {
		t.Fatalf("AsLimit should unwrap the limit error, got %+v", le)
	}
	if AsLimit(errors.New("ordinary error")) != nil {
		t.Fatal("AsLimit should return nil for a non-limit error")
	}
}

func TestClaudeReturnsLimitError(t *testing.T) {
	// A non-zero exit whose output names the session limit surfaces as *LimitError.
	stubBin(t, "claude", `echo "You've hit your session limit · resets 7:30pm (America/New_York)" >&2; exit 1`)
	_, err := ClaudeCode{}.Run(context.Background(), t.TempDir(), "do it", "", "")
	var le *LimitError
	if !errors.As(err, &le) {
		t.Fatalf("expected *LimitError, got %v", err)
	}
	if le.Agent != "claude" || le.RetryAt.IsZero() {
		t.Fatalf("limit error not populated: %+v", le)
	}
}

func TestClaudeReturnsLimitErrorWhenSubscriptionAccessIsDisabled(t *testing.T) {
	// Subscription access can be removed without removing the CLI. Treat that
	// like an unknown-reset usage limit so the manager temporarily takes Claude
	// out of auto-selection and can move a new session to another agent.
	stubBin(t, "claude", `echo "Your organization has disabled Claude subscription access for Claude Code · Use an Anthropic API key instead, or ask your admin to enable access" >&2; exit 1`)
	_, err := ClaudeCode{}.Run(context.Background(), t.TempDir(), "do it", "", "")
	var le *LimitError
	if !errors.As(err, &le) {
		t.Fatalf("expected *LimitError, got %v", err)
	}
	if le.Agent != "claude" || !le.RetryAt.IsZero() {
		t.Fatalf("limit error not populated: %+v", le)
	}
}

func TestAgentLimitDetectionUsesErrorOutput(t *testing.T) {
	for _, tc := range []struct {
		agent       Agent
		output      string
		limitOutput string
	}{
		{ClaudeCode{}, `{"subtype":"success","result":"configuration: session limit = 10"}`, `{"subtype":"error","is_error":true,"result":"session limit reached"}`},
		{Codex{}, `{"type":"item.completed","item":{"type":"command_execution","aggregated_output":"configuration: session limit = 10"}}`, `{"type":"error","message":"session limit reached"}`},
		{Grok{}, `{"type":"result","text":"configuration: session limit = 10"}`, `{"type":"error","message":"session limit reached"}`},
		{OpenCode{}, `{"type":"text","part":{"type":"text","text":"configuration: session limit = 10"}}`, `{"type":"error","error":{"name":"UnknownError","data":{"message":"session limit reached"}}}`},
		{Agy{}, `{"status":"SUCCESS","response":"configuration: session limit = 10"}`, `{"status":"ERROR","error":"session limit reached"}`},
	} {
		t.Run(tc.agent.Name(), func(t *testing.T) {
			for _, scenario := range []struct {
				name      string
				output    string
				stderr    string
				exit      int
				wantLimit bool
			}{
				{"ordinary_output", tc.output, "connection reset by peer", 1, false},
				{"reported_limit_nonzero_exit", tc.limitOutput, "connection reset by peer", 1, true},
				{"reported_limit_zero_exit", tc.limitOutput, "", 0, true},
				{"stderr_limit", "", "session limit reached", 1, true},
			} {
				t.Run(scenario.name, func(t *testing.T) {
					stubBin(t, tc.agent.Name(), fmt.Sprintf("cat <<'CODEY_OUTPUT'\n%s\nCODEY_OUTPUT\necho '%s' >&2\nexit %d", scenario.output, scenario.stderr, scenario.exit))
					res, err := tc.agent.Run(context.Background(), t.TempDir(), "inspect config", "conversation-1", "")
					if err == nil {
						t.Fatal("expected a failed run")
					}
					if got := AsLimit(err) != nil; got != scenario.wantLimit {
						t.Fatalf("usage limit = %v, want %v: %v", got, scenario.wantLimit, err)
					}
					if res == nil || res.SessionID != "conversation-1" {
						t.Fatalf("failed run lost its conversation: %+v", res)
					}
				})
			}
		})
	}
}
