package manager

import (
	"strings"
	"testing"
	"time"

	"github.com/pliu/codey/internal/session"
)

func TestWorkPromptSections(t *testing.T) {
	fb := []session.Feedback{{Kind: "comment", Author: "alice", Body: "fix the typo", CreatedAt: time.Now()}}
	commits := []session.Commit{{SHA: "abcdef1234567890", Author: "Bob", Subject: "tweak config"}}

	onlyComments := workPrompt(fb, nil, "old", "new")
	if !strings.Contains(onlyComments, "fix the typo") || strings.Contains(onlyComments, "New commits") {
		t.Fatalf("comments-only prompt wrong:\n%s", onlyComments)
	}

	onlyCommits := workPrompt(nil, commits, "oldsha1234", "newsha1234")
	if !strings.Contains(onlyCommits, "tweak config") || strings.Contains(onlyCommits, "New comments") {
		t.Fatalf("commits-only prompt wrong:\n%s", onlyCommits)
	}
	if !strings.Contains(onlyCommits, "Do NOT modify the new code") {
		t.Fatal("review prompt must forbid modifying external commits")
	}

	both := workPrompt(fb, commits, "old", "new")
	if !strings.Contains(both, "fix the typo") || !strings.Contains(both, "tweak config") {
		t.Fatalf("combined prompt missing a section:\n%s", both)
	}
}

// --- issue-driven sessions -------------------------------------------------
