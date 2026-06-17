package agent

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestLimitErrorFor(t *testing.T) {
	cases := []struct {
		text  string
		match bool
	}{
		{"Claude AI usage limit reached", true},
		{"Error: 429 Too Many Requests", true},
		{"rate_limit_exceeded", true},
		{"You have exceeded your quota", true},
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

func TestLimitErrorParsesResetTime(t *testing.T) {
	le := limitErrorFor("claude", "Claude AI usage limit reached|1700000000")
	if le == nil {
		t.Fatal("expected a limit error")
	}
	if want := time.Unix(1700000000, 0).UTC(); !le.RetryAt.Equal(want) {
		t.Fatalf("RetryAt = %v, want %v", le.RetryAt, want)
	}
	// No trailing timestamp: RetryAt stays zero so the manager applies a cooldown.
	if le := limitErrorFor("codex", "rate limit exceeded"); le == nil || !le.RetryAt.IsZero() {
		t.Fatalf("expected limit error with zero RetryAt, got %+v", le)
	}
}

func TestClaudeReturnsLimitError(t *testing.T) {
	// A non-zero exit whose output names a usage limit surfaces as *LimitError.
	stubBin(t, "claude", `echo "Claude AI usage limit reached|1700000000" >&2; exit 1`)
	_, err := ClaudeCode{}.Run(context.Background(), t.TempDir(), "do it", "")
	var le *LimitError
	if !errors.As(err, &le) {
		t.Fatalf("expected *LimitError, got %v", err)
	}
	if le.Agent != "claude" || le.RetryAt.IsZero() {
		t.Fatalf("limit error not populated: %+v", le)
	}
}

func TestCodexReturnsLimitError(t *testing.T) {
	stubBin(t, "codex", `printf '{"type":"error","message":"rate limit exceeded, try again later"}\n'`)
	_, err := Codex{}.Run(context.Background(), t.TempDir(), "x", "")
	var le *LimitError
	if !errors.As(err, &le) {
		t.Fatalf("expected *LimitError, got %v", err)
	}
	if le.Agent != "codex" {
		t.Fatalf("limit error agent = %q", le.Agent)
	}
}
