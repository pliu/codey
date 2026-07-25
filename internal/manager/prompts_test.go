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
	if !strings.Contains(withStale, "- bob (inline, retry.go:12, OUTDATED): name this") {
		t.Fatalf("an outdated inline comment should be tagged:\n%s", withStale)
	}
	if !strings.Contains(withStale, "OUTDATED marks an inline comment whose code has changed since") {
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
		"- carol (inline, retry.go:40): cap this",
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

	if !strings.Contains(got, "- carol (inline, retry.go:40): cap this") {
		t.Fatalf("a current inline comment should render unmarked:\n%s", got)
	}
	if !strings.Contains(got, "- dave (inline, retry.go:12, OUTDATED): name this") {
		t.Fatalf("an outdated inline comment should be tagged:\n%s", got)
	}
	if !strings.Contains(got, outdatedLegend) {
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

// codey posts under the same account the repository's humans use, so every
// body below is authored by "pliu" and only the marker says which are codey's.
func TestPromptsStripCodeyMarkersAndTagAuthorship(t *testing.T) {
	reviewSession := session.Session{ID: "abc123", ReviewTriggerCommentID: 77}

	// A codey review posted on a watched PR is feedback the implement session
	// must address, so it reaches the prompt carrying its session marker — as do
	// that review's inline comments.
	work := workPrompt([]session.Feedback{
		{
			Kind: session.KindReview, Author: "pliu", State: "COMMENTED",
			Body:      "Looks good overall.\n\n" + reviewMarker(reviewSession) + "\n_Review by `claude`._",
			CreatedAt: time.Now(),
		},
		{
			Kind: session.KindReviewComment, Author: "pliu", Path: "retry.go", Line: 40,
			Body:      "cap this\n\n" + reviewMarker(reviewSession),
			CreatedAt: time.Now(),
		},
		{Kind: session.KindComment, Author: "pliu", Body: "and rename it", CreatedAt: time.Now()},
	}, nil, "old", "new")
	if strings.Contains(work, "<!--") {
		t.Fatalf("work prompt should not quote codey's hidden marker:\n%s", work)
	}
	for _, want := range []string{
		"- pliu (codey, review, COMMENTED): Looks good overall.\n\n_Review by `claude`._",
		"- pliu (codey, inline, retry.go:40): cap this",
		// A comment the human actually wrote stays untagged.
		"- pliu: and rename it",
		codeyAuthorLegend,
	} {
		if !strings.Contains(work, want) {
			t.Fatalf("work prompt missing %q:\n%s", want, work)
		}
	}

	answers := issueFeedbackPrompt([]session.Feedback{{
		Kind: session.KindComment, Author: "alice",
		Body: "Answering " + commentMarker + " your question",
	}})
	if strings.Contains(answers, "<!--") {
		t.Fatalf("issue feedback prompt should not quote codey's hidden marker:\n%s", answers)
	}
	if !strings.Contains(answers, "- alice (codey): Answering  your question") {
		t.Fatalf("issue feedback prompt lost the answer:\n%s", answers)
	}

	// The review prompt quotes codey's own output wholesale: the PR description
	// it wrote, its replies, and the comments it left on a linked issue.
	conv := session.PRConversation{
		Author: "pliu",
		Body:   "Retries now back off.\n\nCloses #7\n\n" + commentMarker + "\n_Opened by codey session `abc123`._",
		Feedback: []session.Feedback{
			{Kind: session.KindComment, Author: "pliu", Body: "Addressed.\n\n" + commentMarker + "\n_Reply by `claude`._"},
			{Kind: session.KindComment, Author: "pliu", Body: "still not capped"},
		},
	}
	linked := []session.IssueConversation{{
		Owner: "owner", Repo: "repo", Number: 7, State: "open", Author: "erin",
		Body:     "We retry immediately.",
		Comments: []session.Feedback{{Kind: session.KindComment, Author: "pliu", Body: "Which cap?\n\n" + commentMarker}},
	}}
	review := reviewPrompt(session.Session{Owner: "owner", Repo: "repo", PRNumber: 12},
		"abcdef1234567890", conv, linked)
	if strings.Contains(review, "<!--") {
		t.Fatalf("review prompt should not quote codey's hidden markers:\n%s", review)
	}
	for _, want := range []string{
		"Opened by: pliu (codey)",
		"Retries now back off.\n\nCloses #7\n\n_Opened by codey session `abc123`._",
		"- pliu (codey): Addressed.\n\n_Reply by `claude`._",
		"- pliu: still not capped",
		"Opened by: erin\n",
		"- pliu (codey): Which cap?",
		codeyAuthorLegend,
	} {
		if !strings.Contains(review, want) {
			t.Fatalf("review prompt missing %q:\n%s", want, review)
		}
	}
}

// Without codey's own output in the discussion, the tag and its explanation are
// noise and stay out.
func TestPromptsOmitCodeyTagWhenAbsent(t *testing.T) {
	work := workPrompt([]session.Feedback{
		{Kind: session.KindComment, Author: "pliu", Body: "fix the typo", CreatedAt: time.Now()},
	}, nil, "old", "new")
	if strings.Contains(work, codeyTag) || strings.Contains(work, codeyAuthorLegend) {
		t.Fatalf("nothing is codey's, so the prompt should not tag anything:\n%s", work)
	}

	review := reviewPrompt(session.Session{Owner: "owner", Repo: "repo", PRNumber: 12},
		"abcdef1234567890",
		session.PRConversation{Author: "pliu", Body: "Retries now back off.", Feedback: []session.Feedback{
			{Kind: session.KindComment, Author: "pliu", Body: "why exponential?"},
		}},
		[]session.IssueConversation{{
			Owner: "owner", Repo: "repo", Number: 7, State: "open", Author: "erin",
			Body:     "We retry immediately.",
			Comments: []session.Feedback{{Kind: session.KindComment, Author: "frank", Body: "cap at one minute"}},
		}})
	if strings.Contains(review, codeyAuthorLegend) {
		t.Fatalf("nothing is codey's, so the review prompt should not explain the tag:\n%s", review)
	}
	if !strings.Contains(review, "Opened by: pliu\n") {
		t.Fatalf("an untagged author should render bare:\n%s", review)
	}
}

func TestStripCodeyMarkers(t *testing.T) {
	for _, tt := range []struct {
		name, in, want string
	}{
		{"no marker is untouched", "plain body", "plain body"},
		{"unrelated html comment stays", "a <!-- note --> b", "a <!-- note --> b"},
		{"marker-shaped word is not a marker", "<!-- codeyish -->", "<!-- codeyish -->"},
		{"comment marker", "done\n\n<!-- codey -->\n_Reply by `claude`._", "done\n\n_Reply by `claude`._"},
		{"review marker", "ok\n\n<!-- codey review session: x trigger_comment: 1 -->", "ok\n\n"},
		{"body that is only a marker", "<!-- codey -->", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := stripCodeyMarkers(tt.in); got != tt.want {
				t.Fatalf("stripCodeyMarkers(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// --- issue-driven sessions -------------------------------------------------
