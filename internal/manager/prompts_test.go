package manager

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/pliu/codey/internal/gitops"
	"github.com/pliu/codey/internal/session"
)

// The sessions the prompts under test are built from: one watching a pull
// request it opened, one still working a labeled issue.
var (
	prSession = session.Session{
		ID: "abc123", Owner: "owner", Repo: "repo",
		Branch: "codey/abc123", BaseBranch: "main", PRNumber: 12,
	}
	issueSession = session.Session{
		ID: "abc123", Owner: "owner", Repo: "repo",
		Branch: "codey/abc123", BaseBranch: "main", IssueNumber: 7,
		Prompt: "Crash on empty config\n\nIt panics with no config file.",
	}
)

// Every initial prompt has to say where the agent is: which repository, which
// branch, and what that branch will be merged into. Without the base, an agent
// cannot diff its own work against what reviewers will see.
func TestInitialPromptsDescribeTheCheckout(t *testing.T) {
	s := issueSession
	s.Prompt = "Implement retry backoff"
	for name, got := range map[string]string{
		"implement": implementPrompt(s),
		"issue":     issuePrompt(s),
	} {
		if !strings.Contains(got, "checkout of owner/repo, on branch codey/abc123, branched from main") {
			t.Fatalf("%s prompt does not describe the checkout:\n%s", name, got)
		}
		if !strings.Contains(got, "Implement retry backoff") {
			t.Fatalf("%s prompt lost the task:\n%s", name, got)
		}
	}

	// A brand-new repository has no base branch resolved yet; the line degrades
	// to naming the repo and branch rather than claiming a base of "".
	fresh := session.Session{Owner: "owner", Repo: "new", Branch: "codey/abc123"}
	if got := implementPrompt(fresh); !strings.Contains(got, "checkout of owner/new, on branch codey/abc123.") {
		t.Fatalf("prompt without a base branch is wrong:\n%s", got)
	}
}

// An issue prompt names the issue it is resolving, so the agent can look it up
// and knows which discussion its questions will land in.
func TestIssuePromptIdentifiesTheIssue(t *testing.T) {
	got := issuePrompt(issueSession)
	if !strings.Contains(got, "resolve issue owner/repo#7:") {
		t.Fatalf("issue prompt should identify the issue:\n%s", got)
	}
	if !strings.Contains(got, "Crash on empty config") {
		t.Fatalf("issue prompt should carry the issue title:\n%s", got)
	}
}

// A resumed turn runs in a workspace that was deleted and re-cloned since the
// agent last saw it, so both resumed prompts say so rather than letting the
// conversation assume its old checkout is still there.
func TestResumedPromptsAnnounceTheReclonedWorkspace(t *testing.T) {
	const want = "re-cloned since your last turn"
	work := workPrompt(prSession, []session.Feedback{
		{Kind: session.KindComment, Author: "alice", Body: "fix the typo"},
	}, nil, "old", "new")
	if !strings.Contains(work, want) || !strings.Contains(work, "head of branch codey/abc123") {
		t.Fatalf("work prompt should describe the fresh checkout:\n%s", work)
	}
	if !strings.Contains(work, "pull request owner/repo#12") {
		t.Fatalf("work prompt should identify the pull request:\n%s", work)
	}

	answers := issueFeedbackPrompt(issueSession, []session.Feedback{
		{Kind: session.KindComment, Author: "alice", Body: "yes, panic is fine"},
	})
	if !strings.Contains(answers, want) {
		t.Fatalf("issue feedback prompt should describe the fresh checkout:\n%s", answers)
	}
	if !strings.Contains(answers, "comments on issue owner/repo#7") {
		t.Fatalf("issue feedback prompt should identify the issue:\n%s", answers)
	}
}

func TestWorkPromptSections(t *testing.T) {
	fb := []session.Feedback{{Kind: "comment", Author: "alice", Body: "fix the typo", CreatedAt: time.Now()}}
	commits := []session.Commit{{SHA: "abcdef1234567890", Author: "Bob", Subject: "tweak config"}}

	onlyComments := workPrompt(prSession, fb, nil, "old", "new")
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
	withStale := workPrompt(prSession, stale, nil, "old", "new")
	if !strings.Contains(withStale, "- bob (inline, retry.go:12, OUTDATED): name this") {
		t.Fatalf("an outdated inline comment should be tagged:\n%s", withStale)
	}
	if !strings.Contains(withStale, "OUTDATED marks an inline comment whose code has changed since") {
		t.Fatalf("the prompt should explain what OUTDATED means:\n%s", withStale)
	}

	onlyCommits := workPrompt(prSession, nil, commits, "oldsha1234", "newsha1234")
	if !strings.Contains(onlyCommits, "tweak config") || strings.Contains(onlyCommits, "New comments") {
		t.Fatalf("commits-only prompt wrong:\n%s", onlyCommits)
	}
	if !strings.Contains(onlyCommits, "Do NOT modify the new code") {
		t.Fatal("review prompt must forbid modifying external commits")
	}

	both := workPrompt(prSession, fb, commits, "old", "new")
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
	conv.Title = "Back off between retries"
	conv.BaseRef = "main"
	linked := []session.IssueConversation{{
		Owner: "owner", Repo: "repo", Number: 7,
		Author: "erin", State: "open", Body: "We retry immediately and get rate limited.",
		Comments: []session.Feedback{{Kind: session.KindComment, Author: "frank", Body: "cap at one minute"}},
	}}

	got := reviewPrompt(s, "abcdef1234567890", conv, linked)

	for _, want := range []string{
		"owner/repo#12 at head commit abcdef1",
		"Title: Back off between retries",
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

// The reviewed change sits on a local branch the agent has no way to guess, and
// its diff is only the same as GitHub's - and its line numbers only placeable -
// when taken against the base the pull request targets.
func TestReviewPromptLocatesTheChange(t *testing.T) {
	s := session.Session{Owner: "owner", Repo: "repo", PRNumber: 12}
	got := reviewPrompt(s, "abcdef1234567890",
		session.PRConversation{BaseRef: "develop"}, nil)

	for _, want := range []string{
		"local branch " + gitops.PullRequestBranch(12),
		"git diff origin/develop...HEAD",
		"do not modify the repository",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("review prompt missing %q:\n%s", want, got)
		}
	}

	// A provider that doesn't report the base still gets the branch, without a
	// diff command against a base that isn't known.
	bare := reviewPrompt(s, "abcdef1234567890", session.PRConversation{}, nil)
	if !strings.Contains(bare, "local branch "+gitops.PullRequestBranch(12)) {
		t.Fatalf("review prompt should always name the checked-out branch:\n%s", bare)
	}
	if strings.Contains(bare, "git diff origin/") {
		t.Fatalf("without a base ref there is no diff command to give:\n%s", bare)
	}
}

// A pull request may link several issues, which are background rather than the
// change under review, so they are quoted on a tighter budget than the pull
// request's own discussion.
func TestReviewPromptQuotesLinkedIssuesMoreTightly(t *testing.T) {
	iss := session.IssueConversation{
		Owner: "owner", Repo: "repo", Number: 7, State: "open",
		Body: strings.Repeat("b", prQuoteLimits.body),
	}
	for i := range prQuoteLimits.count {
		iss.Comments = append(iss.Comments, session.Feedback{
			Kind: session.KindComment, Author: "alice",
			Body: fmt.Sprintf("comment %d ", i) + strings.Repeat("x", prQuoteLimits.comment),
		})
	}
	got := reviewPrompt(session.Session{Owner: "owner", Repo: "repo", PRNumber: 12},
		"abcdef1234567890", session.PRConversation{}, []session.IssueConversation{iss})

	if strings.Contains(got, strings.Repeat("b", issueQuoteLimits.body+1)) {
		t.Fatal("a linked issue's description should be truncated to the issue budget")
	}
	if strings.Contains(got, strings.Repeat("x", issueQuoteLimits.comment+1)) {
		t.Fatal("a linked issue's comments should be truncated to the issue budget")
	}
	if !strings.Contains(got, fmt.Sprintf("(%d older comments omitted)", prQuoteLimits.count-issueQuoteLimits.count)) {
		t.Fatalf("older linked-issue comments should be dropped with a note:\n%s", got)
	}
	if strings.Contains(got, "comment 0 ") || !strings.Contains(got, fmt.Sprintf("comment %d ", prQuoteLimits.count-1)) {
		t.Fatal("the most recent linked-issue comments should be the ones kept")
	}
}

func TestReviewPromptBoundsLongDiscussion(t *testing.T) {
	conv := session.PRConversation{Body: strings.Repeat("b", prQuoteLimits.body*2)}
	for i := range prQuoteLimits.count + 5 {
		conv.Feedback = append(conv.Feedback, session.Feedback{
			Kind: session.KindComment, Author: "alice",
			Body: fmt.Sprintf("comment %d ", i) + strings.Repeat("x", prQuoteLimits.comment*2),
		})
	}
	got := reviewPrompt(session.Session{Owner: "owner", Repo: "repo", PRNumber: 1},
		"abcdef1234567890", conv, nil)

	if strings.Contains(got, strings.Repeat("b", prQuoteLimits.body+1)) {
		t.Fatal("long description was not truncated")
	}
	if strings.Contains(got, strings.Repeat("x", prQuoteLimits.comment+1)) {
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
	work := workPrompt(prSession, []session.Feedback{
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
		// The tag says "review", so the kind is not repeated.
		"- pliu (codey review, COMMENTED): Looks good overall.\n\n_Review by `claude`._",
		"- pliu (codey review, inline, retry.go:40): cap this",
		// A comment the human actually wrote stays untagged.
		"- pliu: and rename it",
		codeyTagDescriptions[codeyReviewTag].toSession,
	} {
		if !strings.Contains(work, want) {
			t.Fatalf("work prompt missing %q:\n%s", want, work)
		}
	}
	// Only the review agent posted here, so the session tag goes unexplained.
	if strings.Contains(work, codeyTagDescriptions[codeySessionTag].toSession) {
		t.Fatalf("work prompt should explain only the tag it used:\n%s", work)
	}

	answers := issueFeedbackPrompt(issueSession, []session.Feedback{{
		Kind: session.KindComment, Author: "alice",
		Body: "Answering " + commentMarker + " your question",
	}})
	if strings.Contains(answers, "<!--") {
		t.Fatalf("issue feedback prompt should not quote codey's hidden marker:\n%s", answers)
	}
	if !strings.Contains(answers, "- alice (codey session): Answering  your question") {
		t.Fatalf("issue feedback prompt lost the answer:\n%s", answers)
	}

	// A review prompt is where all three parties show up at once: the PR the
	// session opened, its replies, an earlier review agent's review, and the
	// human's own comments — every one of them authored by "pliu".
	conv := session.PRConversation{
		Author: "pliu",
		Body:   "Retries now back off.\n\nCloses #7\n\n" + commentMarker + "\n_Opened by codey session `abc123`._",
		Feedback: []session.Feedback{
			{Kind: session.KindComment, Author: "pliu", Body: "Addressed.\n\n" + commentMarker + "\n_Reply by `claude`._"},
			{Kind: session.KindComment, Author: "pliu", Body: "still not capped"},
			{
				Kind: session.KindReview, Author: "pliu", State: "COMMENTED",
				Body: "Cap looks right now.\n\n" + reviewMarker(reviewSession) + "\n_Review by `claude`._",
			},
			{
				Kind: session.KindReviewComment, Author: "pliu", Path: "retry.go", Line: 40,
				Body: "off by one\n\n" + reviewMarker(reviewSession),
			},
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
		"Opened by: pliu (codey session)",
		"Retries now back off.\n\nCloses #7\n\n_Opened by codey session `abc123`._",
		"- pliu (codey session): Addressed.\n\n_Reply by `claude`._",
		"- pliu: still not capped",
		"- pliu (codey review, COMMENTED): Cap looks right now.",
		"- pliu (codey review, inline, retry.go:40): off by one",
		"Opened by: erin\n",
		"- pliu (codey session): Which cap?",
		// Both actors posted, so both tags are explained, session first.
		codeyTagDescriptions[codeySessionTag].toOutsider + "; " + codeyTagDescriptions[codeyReviewTag].toOutsider,
		"not a second opinion to defer to",
	} {
		if !strings.Contains(review, want) {
			t.Fatalf("review prompt missing %q:\n%s", want, review)
		}
	}
}

// A discussion with no earlier review explains only the session tag, and drops
// the advice about not deferring to a review that isn't there.
func TestReviewPromptExplainsOnlyTheTagsItUses(t *testing.T) {
	conv := session.PRConversation{
		Author: "pliu",
		Body:   "Retries now back off.\n\n" + commentMarker,
		Feedback: []session.Feedback{
			{Kind: session.KindComment, Author: "pliu", Body: "why exponential?"},
		},
	}
	got := reviewPrompt(session.Session{Owner: "owner", Repo: "repo", PRNumber: 12},
		"abcdef1234567890", conv, nil)

	if !strings.Contains(got, codeyTagDescriptions[codeySessionTag].toOutsider) {
		t.Fatalf("the session tag should be explained:\n%s", got)
	}
	if strings.Contains(got, codeyTagDescriptions[codeyReviewTag].toOutsider) {
		t.Fatalf("no review is quoted, so its tag should not be explained:\n%s", got)
	}
	if strings.Contains(got, "not a second opinion to defer to") {
		t.Fatalf("no review is quoted, so the advice about one should be dropped:\n%s", got)
	}
}

// The same tag means something different depending on who is reading: a
// resumed session is being shown its own words, a review agent someone else's.
func TestCodeyLegendSpeaksToItsReader(t *testing.T) {
	body := "Addressed.\n\n" + commentMarker + "\n_Reply by `claude`._"

	work := workPrompt(prSession, []session.Feedback{
		{Kind: session.KindComment, Author: "pliu", Body: body, CreatedAt: time.Now()},
	}, nil, "old", "new")
	if !strings.Contains(work, "`codey session` is you") {
		t.Fatalf("the session's own prompt should tell it the tag is itself:\n%s", work)
	}

	answers := issueFeedbackPrompt(issueSession, []session.Feedback{{Kind: session.KindComment, Author: "pliu", Body: body}})
	if !strings.Contains(answers, "`codey session` is you") {
		t.Fatalf("an issue session's prompt should tell it the tag is itself:\n%s", answers)
	}

	review := reviewPrompt(session.Session{Owner: "owner", Repo: "repo", PRNumber: 12},
		"abcdef1234567890",
		session.PRConversation{Author: "pliu", Body: "Retries now back off.", Feedback: []session.Feedback{
			{Kind: session.KindComment, Author: "pliu", Body: body},
		}}, nil)
	if strings.Contains(review, "`codey session` is you") {
		t.Fatalf("a review agent is not the session it is reading:\n%s", review)
	}
	if !strings.Contains(review, codeyTagDescriptions[codeySessionTag].toOutsider) {
		t.Fatalf("a review agent should get the third-person description:\n%s", review)
	}
}

func TestCodeyAuthor(t *testing.T) {
	s := session.Session{ID: "abc123", ReviewTriggerCommentID: 77}
	for _, tt := range []struct {
		name, body, want string
	}{
		{"a human comment", "please cap this", ""},
		{"an unrelated html comment", "a <!-- note --> b", ""},
		{"a session reply", "done\n\n" + commentMarker + "\n_Reply by `claude`._", codeySessionTag},
		{"a review summary", "ok\n\n" + reviewMarker(s) + "\n_Review by `claude`._", codeyReviewTag},
		{"a review's inline comment", "cap this\n\n" + reviewMarker(s), codeyReviewTag},
		// commentMarker is on everything a session posts and never on a review,
		// so it decides when a body somehow carries both.
		{"both markers", "quoted\n\n" + reviewMarker(s) + "\n\n" + commentMarker, codeySessionTag},
		{"an unrecognized codey marker", "hm\n\n<!-- codey future thing -->", codeySessionTag},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := codeyAuthor(tt.body); got != tt.want {
				t.Fatalf("codeyAuthor(%q) = %q, want %q", tt.body, got, tt.want)
			}
		})
	}
}

// Without codey's own output in the discussion, the tag and its explanation are
// noise and stay out.
func TestPromptsOmitCodeyTagWhenAbsent(t *testing.T) {
	work := workPrompt(prSession, []session.Feedback{
		{Kind: session.KindComment, Author: "pliu", Body: "fix the typo", CreatedAt: time.Now()},
	}, nil, "old", "new")
	if strings.Contains(work, codeySessionTag) || strings.Contains(work, codeyReviewTag) {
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
	if strings.Contains(review, codeySessionTag) || strings.Contains(review, codeyReviewTag) {
		t.Fatalf("nothing is codey's, so the review prompt should not explain a tag:\n%s", review)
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

// The issue's title is usually where the request lives, so it belongs in the
// task the agent is given (and, through it, in the commit and PR title).
func TestIssueTask(t *testing.T) {
	for _, tt := range []struct {
		name, title, description, want string
	}{
		{"title and description", "Crash on empty config", "It panics.", "Crash on empty config\n\nIt panics."},
		{"description only", "", "It panics.", "It panics."},
		{"title only", "Crash on empty config", "", "Crash on empty config"},
		{"surrounding whitespace", "  Crash  \n", "\n It panics. ", "Crash\n\nIt panics."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := issueTask(tt.title, tt.description); got != tt.want {
				t.Fatalf("issueTask(%q, %q) = %q, want %q", tt.title, tt.description, got, tt.want)
			}
		})
	}
}
