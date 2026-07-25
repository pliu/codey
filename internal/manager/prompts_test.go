package manager

import (
	"fmt"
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
	if strings.Contains(onlyComments, "OUTDATED") {
		t.Fatalf("nothing is outdated, so the prompt should not mention it:\n%s", onlyComments)
	}

	// A stale inline comment is tagged, and the tag is explained once.
	stale := append(fb, session.Feedback{
		Kind: session.KindReviewComment, Author: "bob", Body: "name this",
		Path: "retry.go", Line: 12, Outdated: true, CreatedAt: time.Now(),
	})
	withStale := workPrompt(stale, nil, "old", "new")
	if !strings.Contains(withStale, "- bob (inline comment on retry.go line 12, OUTDATED): name this") {
		t.Fatalf("an outdated inline comment should be tagged:\n%s", withStale)
	}
	if !strings.Contains(withStale, "marked OUTDATED was written against code that has changed since") {
		t.Fatalf("the prompt should explain what OUTDATED means:\n%s", withStale)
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

func TestReviewPromptIncludesConversationAndLinkedIssues(t *testing.T) {
	s := session.Session{Owner: "owner", Repo: "repo", PRNumber: 12}
	conv := session.PRConversation{
		Author: "alice",
		Body:   "Retries now back off exponentially.\n\nCloses #7",
		Feedback: []session.Feedback{
			{Kind: session.KindComment, Author: "bob", Body: "why exponential?"},
			{Kind: session.KindReviewComment, Author: "carol", Body: "cap this", Path: "retry.go", Line: 40},
			{Kind: session.KindReview, Author: "dave", State: "CHANGES_REQUESTED", Body: "needs a test"},
		},
	}
	linked := []session.IssueConversation{{
		Owner: "owner", Repo: "repo", Number: 7,
		Author: "erin", State: "open", Body: "We retry immediately and get rate limited.",
		Comments: []session.Feedback{{Kind: session.KindComment, Author: "frank", Body: "cap at one minute"}},
	}}

	got := reviewPrompt(s, "abcdef1234567890", conv, linked)

	for _, want := range []string{
		"owner/repo#12 at head commit abcdef1",
		"Opened by: alice",
		"Retries now back off exponentially.",
		"- bob: why exponential?",
		"- carol (inline comment on retry.go line 40): cap this",
		"- dave (review, CHANGES_REQUESTED): needs a test",
		"Linked issue owner/repo#7 (open)",
		"We retry immediately and get rate limited.",
		"- frank: cap at one minute",
		"Produce only valid JSON",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("review prompt missing %q:\n%s", want, got)
		}
	}
}

func TestReviewPromptMarksOutdatedInlineComments(t *testing.T) {
	conv := session.PRConversation{
		Feedback: []session.Feedback{
			{Kind: session.KindReviewComment, Author: "carol", Body: "cap this", Path: "retry.go", Line: 40},
			{Kind: session.KindReviewComment, Author: "dave", Body: "name this", Path: "retry.go", Line: 12, Outdated: true},
		},
	}
	got := reviewPrompt(session.Session{Owner: "owner", Repo: "repo", PRNumber: 12},
		"abcdef1234567890", conv, nil)

	if !strings.Contains(got, "- carol (inline comment on retry.go line 40): cap this") {
		t.Fatalf("a current inline comment should render unmarked:\n%s", got)
	}
	if !strings.Contains(got, "- dave (inline comment on retry.go line 12, OUTDATED): name this") {
		t.Fatalf("an outdated inline comment should be tagged:\n%s", got)
	}
	if !strings.Contains(got, "marked OUTDATED") {
		t.Fatalf("the prompt should explain what OUTDATED means:\n%s", got)
	}

	// With nothing outdated, the explanation is noise and stays out.
	conv.Feedback = conv.Feedback[:1]
	if got := reviewPrompt(session.Session{Owner: "owner", Repo: "repo", PRNumber: 12},
		"abcdef1234567890", conv, nil); strings.Contains(got, "OUTDATED") {
		t.Fatalf("no comment is outdated, so the prompt should not mention it:\n%s", got)
	}
}

func TestReviewPromptWithoutContextKeepsInstructions(t *testing.T) {
	got := reviewPrompt(session.Session{Owner: "owner", Repo: "repo", PRNumber: 3},
		"abcdef1234567890", session.PRConversation{}, nil)
	if !strings.Contains(got, "Produce only valid JSON") || strings.Contains(got, "Discussion on the pull request") {
		t.Fatalf("prompt for a PR with no discussion is wrong:\n%s", got)
	}
}

func TestReviewPromptBoundsLongDiscussion(t *testing.T) {
	conv := session.PRConversation{Body: strings.Repeat("b", reviewContextBodyLimit*2)}
	for i := range reviewContextCommentCount + 5 {
		conv.Feedback = append(conv.Feedback, session.Feedback{
			Kind: session.KindComment, Author: "alice",
			Body: fmt.Sprintf("comment %d ", i) + strings.Repeat("x", reviewContextCommentLimit*2),
		})
	}
	got := reviewPrompt(session.Session{Owner: "owner", Repo: "repo", PRNumber: 1},
		"abcdef1234567890", conv, nil)

	if strings.Contains(got, strings.Repeat("b", reviewContextBodyLimit+1)) {
		t.Fatal("long description was not truncated")
	}
	if strings.Contains(got, strings.Repeat("x", reviewContextCommentLimit+1)) {
		t.Fatal("long comment body was not truncated")
	}
	if !strings.Contains(got, "(5 older comments omitted)") {
		t.Fatalf("oldest comments should be dropped with a note:\n%s", got)
	}
	if strings.Contains(got, "comment 0 ") || !strings.Contains(got, "comment 44 ") {
		t.Fatal("the most recent comments should be the ones kept")
	}
}

// --- issue-driven sessions -------------------------------------------------
