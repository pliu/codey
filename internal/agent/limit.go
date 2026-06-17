package agent

import (
	"regexp"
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
	"session limit", // Claude Code: "You've hit your session limit · resets 7:30pm (...)"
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

// resetClockRe matches Claude Code's human-readable reset notice, e.g.
// "...resets 7:30pm (America/New_York)" or "resets 7pm (UTC)".
var resetClockRe = regexp.MustCompile(`(?i)resets?\s+(\d{1,2})(?::(\d{2}))?\s*(am|pm)?\s*\(([^)]+)\)`)

// limitReset extracts a reset time from a limit message so the pause lasts
// exactly until the limit refreshes. Two formats are understood:
//   - a trailing unix timestamp after a pipe ("...limit reached|1700000000"); and
//   - a wall-clock notice ("...resets 7:30pm (America/New_York)"), resolved to
//     the next occurrence of that local time in the named zone.
func limitReset(text string) (time.Time, bool) {
	if i := strings.LastIndexByte(text, '|'); i >= 0 {
		field := strings.TrimSpace(text[i+1:])
		if n, err := strconv.ParseInt(field, 10, 64); err == nil && n > 1_000_000_000 {
			return time.Unix(n, 0).UTC(), true
		}
	}
	if m := resetClockRe.FindStringSubmatch(text); m != nil {
		hour, _ := strconv.Atoi(m[1])
		minute := 0
		if m[2] != "" {
			minute, _ = strconv.Atoi(m[2])
		}
		switch strings.ToLower(m[3]) {
		case "pm":
			if hour != 12 {
				hour += 12
			}
		case "am":
			if hour == 12 {
				hour = 0
			}
		}
		if hour > 23 || minute > 59 {
			return time.Time{}, false
		}
		loc, err := time.LoadLocation(strings.TrimSpace(m[4]))
		if err != nil {
			loc = time.UTC
		}
		now := time.Now().In(loc)
		reset := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, loc)
		if !reset.After(now) {
			reset = reset.Add(24 * time.Hour) // already passed today -> tomorrow
		}
		return reset.UTC(), true
	}
	return time.Time{}, false
}
