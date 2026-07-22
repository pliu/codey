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
