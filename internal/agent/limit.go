package agent

import (
	"strconv"
	"strings"
	"time"
)

// LimitError indicates a coding agent could not complete because it hit a
// provider usage/rate (token) limit rather than a genuine failure. The manager
// reacts by pausing every session on the same agent until the limit is
// expected to refresh, then retrying — instead of marking the session failed.
//
// RetryAt is the reset time when the agent reports one (Claude Code prints a
// trailing unix timestamp); it is the zero time when unknown, in which case the
// manager applies a default cooldown.
type LimitError struct {
	Agent   string    // agent name, e.g. "claude" or "codex"
	RetryAt time.Time // when the limit is expected to reset; zero if unknown
	Detail  string    // the underlying CLI message, for logs
}

func (e *LimitError) Error() string {
	msg := "usage/token limit reached"
	if e.Agent != "" {
		msg = e.Agent + ": " + msg
	}
	if !e.RetryAt.IsZero() {
		msg += " (resets " + e.RetryAt.UTC().Format(time.RFC3339) + ")"
	}
	if e.Detail != "" {
		msg += ": " + truncate(e.Detail, 300)
	}
	return msg
}

// limitPhrases are substrings (matched case-insensitively) that mark a usage or
// rate-limit failure in a coding-agent CLI's output.
var limitPhrases = []string{
	"usage limit",
	"rate limit",
	"rate_limit",
	"rate-limit",
	"too many requests",
	"resource_exhausted",
	"quota",
	"429",
}

// limitErrorFor returns a *LimitError if text looks like a usage/rate-limit
// failure for the named agent, otherwise nil. When the message carries a reset
// time it is extracted onto the error.
func limitErrorFor(agent, text string) *LimitError {
	low := strings.ToLower(text)
	matched := false
	for _, p := range limitPhrases {
		if strings.Contains(low, p) {
			matched = true
			break
		}
	}
	if !matched {
		return nil
	}
	le := &LimitError{Agent: agent, Detail: strings.TrimSpace(text)}
	if t, ok := limitReset(text); ok {
		le.RetryAt = t
	}
	return le
}

// limitReset extracts a reset time from a limit message. Claude Code reports
// "Claude AI usage limit reached|1700000000" — a trailing unix timestamp after
// a pipe — which we parse so the pause lasts exactly until the limit refreshes.
func limitReset(text string) (time.Time, bool) {
	if i := strings.LastIndexByte(text, '|'); i >= 0 {
		field := strings.TrimSpace(text[i+1:])
		if n, err := strconv.ParseInt(field, 10, 64); err == nil && n > 1_000_000_000 {
			return time.Unix(n, 0).UTC(), true
		}
	}
	return time.Time{}, false
}
