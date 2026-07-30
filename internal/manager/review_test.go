package manager

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
	"github.com/pliu/codey/internal/store"
)

func TestPRReviewTriggerClaimsOldCommentOnce(t *testing.T) {
	// Any trigger comment still in the event feed's retention window is
	// claimed on the first poll, and repeated scans of the same feed must not
	// create a second session for it.
	dir := t.TempDir()
	bare := seedOrigin(t, dir)
	head := seedPullRef(t, bare, 1)
	old := time.Now().UTC().Add(-24 * time.Hour)
	fake := &fakeProvider{
		bare:    bare,
		state:   hosting.PROpen,
		headSHA: head,
		prCommentEvents: []session.PRComment{{
			PR:      session.PullRequest{Owner: "owner", Repo: "repo", Number: 1, HTMLURL: "http://fake/pr/1"},
			Comment: session.Comment{ID: 777, Author: "codey-bot", Body: "/codey review", CreatedAt: old},
		}},
		diffLines: map[string]map[int]bool{"README.md": {1: true}},
	}
	m, st := newTestManager(t, fake)
	m.cfg.PRReviewTrigger = "/codey review"
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		return &agent.Result{SessionID: "rev-old", Result: `{"event":"COMMENT","summary":"ok","comments":[]}`}, nil
	}

	m.PollOnce()
	waitForReviewTriggerStatus(t, st, 777, session.StatusReviewed)

	// The feed returns the same comment again; it must not be claimed twice.
	m.PollOnce()
	n := 0
	list, _ := st.List()
	for _, s := range list {
		if s.ReviewTriggerCommentID == 777 {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("expected one session for comment 777, got %d", n)
	}
}

func TestPRReviewTriggerClaimsCommentDeliveredLateByEventFeed(t *testing.T) {
	// The event feed can trail comment creation. A comment absent from one
	// scan is claimed as soon as its event shows up in a later one.
	dir := t.TempDir()
	bare := seedOrigin(t, dir)
	head := seedPullRef(t, bare, 1)
	posted := time.Now().UTC().Add(-30 * time.Minute)
	fake := &fakeProvider{
		bare:      bare,
		state:     hosting.PROpen,
		headSHA:   head,
		diffLines: map[string]map[int]bool{"README.md": {1: true}},
	}
	m, st := newTestManager(t, fake)
	m.cfg.PRReviewTrigger = "/codey review"
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		return &agent.Result{SessionID: "rev-late", Result: `{"event":"COMMENT","summary":"ok","comments":[]}`}, nil
	}

	// Comment exists but its event has not been delivered yet: feed is empty.
	m.PollOnce()
	if list, _ := st.List(); len(list) != 0 {
		t.Fatalf("nothing should be claimed from an empty feed: %+v", list)
	}

	// The event feed catches up.
	fake.prCommentEvents = []session.PRComment{{
		PR:      session.PullRequest{Owner: "owner", Repo: "repo", Number: 1, HTMLURL: "http://fake/pr/1"},
		Comment: session.Comment{ID: 888, Author: "codey-bot", Body: "/codey review claude", CreatedAt: posted},
	}}
	m.PollOnce()
	// Wait for completion so temp-dir cleanup doesn't race the clone.
	waitForReviewTriggerStatus(t, st, 888, session.StatusReviewed)
}

func TestPRReviewTriggerUsesNamedAgentAndPostsStructuredReviewOnce(t *testing.T) {
	dir := t.TempDir()
	bare := seedOrigin(t, dir)
	head := seedPullRef(t, bare, 1)
	now := time.Now().UTC()
	fake := &fakeProvider{
		bare:    bare,
		state:   hosting.PROpen,
		headSHA: head,
		prCommentEvents: []session.PRComment{{
			PR:      session.PullRequest{Owner: "owner", Repo: "repo", Number: 1, HTMLURL: "http://fake/pr/1"},
			Comment: session.Comment{ID: 101, Author: "codey-bot", Body: "/codey review codex", CreatedAt: now},
		}},
		diffLines: map[string]map[int]bool{"README.md": {1: true}},
	}
	m, st := newTestManager(t, fake)
	m.cfg.PRReviewTrigger = "/codey review"
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		if !strings.Contains(prompt, "Produce only valid JSON") {
			t.Fatalf("review prompt should require JSON:\n%s", prompt)
		}
		return &agent.Result{SessionID: "review-1", Result: `{
			"event": "COMMENT",
			"summary": "Looks mostly good.",
			"comments": [
				{"path":"README.md","line":1,"body":"Consider a clearer heading."},
				{"path":"README.md","line":999,"body":"This cannot be placed."}
			]
		}`}, nil
	}

	m.PollOnce()
	reviewSession := waitSession(t, st, "the review session to complete", func(s session.Session) bool {
		return s.Mode == session.ModeReview && s.Status == session.StatusReviewed
	})
	if reviewSession.Status != session.StatusReviewed {
		t.Fatalf("review session not completed: %+v", reviewSession)
	}
	if reviewSession.ReviewTriggerCommentID != 101 {
		t.Fatalf("trigger comment id not stored: %+v", reviewSession)
	}
	if reviewSession.Agent != "codex" || reviewSession.AgentAutoSelected {
		t.Fatalf("named review agent was not pinned: %+v", reviewSession)
	}
	if len(fake.postedReviews) != 1 {
		t.Fatalf("expected one posted review, got %d", len(fake.postedReviews))
	}
	got := fake.postedReviews[0]
	if got.Event != "COMMENT" || !strings.Contains(got.Body, reviewMarker(reviewSession)) {
		t.Fatalf("review missing event/marker: %+v", got)
	}
	if !strings.Contains(got.Body, "Review by `codex`") {
		t.Fatalf("review body should name the selected agent: %q", got.Body)
	}
	if len(got.Comments) != 1 || got.Comments[0].Path != "README.md" || got.Comments[0].Line != 1 {
		t.Fatalf("valid inline comment not preserved: %+v", got.Comments)
	}
	// Inline comments carry the session marker too, so a session that later
	// quotes one can tell it was codey's and not the account holder's.
	if !strings.Contains(got.Comments[0].Body, reviewMarker(reviewSession)) {
		t.Fatalf("inline comment missing the session marker: %q", got.Comments[0].Body)
	}
	if !strings.HasPrefix(got.Comments[0].Body, "Consider a clearer heading.") {
		t.Fatalf("inline comment body should lead with the agent's text: %q", got.Comments[0].Body)
	}
	if !strings.Contains(got.Body, "Unplaced inline comments") || !strings.Contains(got.Body, "This cannot be placed") {
		t.Fatalf("invalid inline comment not folded into body:\n%s", got.Body)
	}

	m.PollOnce()
	if len(fake.postedReviews) != 1 {
		t.Fatalf("same trigger comment should not post another review, got %d", len(fake.postedReviews))
	}
}

func TestReviewPostRetryDoesNotRerunAgent(t *testing.T) {
	dir := t.TempDir()
	bare := seedOrigin(t, dir)
	head := seedPullRef(t, bare, 1)
	fake := &fakeProvider{
		bare: bare, state: hosting.PROpen, headSHA: head,
		postReviewErrs: []error{fmt.Errorf("temporary GitHub failure")},
		prCommentEvents: []session.PRComment{{
			PR:      session.PullRequest{Owner: "owner", Repo: "repo", Number: 1, HTMLURL: "http://fake/pr/1"},
			Comment: session.Comment{ID: 303, Author: "codey-bot", Body: "/codey review", CreatedAt: time.Now().UTC()},
		}},
		diffLines: map[string]map[int]bool{"README.md": {1: true}},
	}
	m, st := newTestManager(t, fake)
	m.cfg.PRReviewTrigger = "/codey review"
	m.cfg.MaxConsecutiveErrors = 1
	var calls atomic.Int32
	m.runAgentOverride = func(context.Context, string, string, string) (*agent.Result, error) {
		calls.Add(1)
		return &agent.Result{SessionID: "review-1", Result: `{"event":"COMMENT","summary":"Looks good.","comments":[]}`}, nil
	}

	m.PollOnce()
	reviewSession := waitForReviewTriggerStatus(t, st, 303, session.StatusError)
	if reviewSession.PendingDelivery == nil || reviewSession.PendingDelivery.Kind != session.PendingReview {
		t.Fatalf("review delivery not preserved: %+v", reviewSession.PendingDelivery)
	}
	if err := m.Rerun(reviewSession.ID); err != nil {
		t.Fatal(err)
	}
	cur := waitStatus(t, st, reviewSession.ID, session.StatusReviewed)
	if calls.Load() != 1 {
		t.Fatalf("agent ran %d times, want 1", calls.Load())
	}
	if fake.postReviewAttempts != 2 || len(fake.postedReviews) != 1 {
		t.Fatalf("review attempts=%d successful reviews=%d, want 2 and 1", fake.postReviewAttempts, len(fake.postedReviews))
	}
	if cur.PendingDelivery != nil {
		t.Fatalf("pending delivery not cleared: %+v", cur.PendingDelivery)
	}
	runs, err := st.ListAgentRuns(reviewSession.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 {
		t.Fatalf("agent runs=%d, want 1", len(runs))
	}
}

func waitForReviewTriggerStatus(t *testing.T, st store.Store, triggerID int64, want session.Status) session.Session {
	t.Helper()
	return waitSession(t, st, fmt.Sprintf("review trigger %d to reach status %q", triggerID, want),
		func(s session.Session) bool {
			return s.Mode == session.ModeReview && s.ReviewTriggerCommentID == triggerID && s.Status == want
		})
}

func TestParseReviewTrigger(t *testing.T) {
	const trigger = "/codey review"
	tests := []struct {
		name      string
		body      string
		wantAgent string
		wantMatch bool
	}{
		{name: "bare trigger", body: "/codey review", wantMatch: true},
		{name: "named agent", body: "/codey review codex", wantAgent: "codex", wantMatch: true},
		{name: "surrounding whitespace", body: "  /codey review\tclaude  ", wantAgent: "claude", wantMatch: true},
		{name: "trigger prefix only", body: "/codey reviewer", wantMatch: false},
		{name: "unrelated comment", body: "please /codey review", wantMatch: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotAgent, gotMatch := parseReviewTrigger(tt.body, trigger)
			if gotAgent != tt.wantAgent || gotMatch != tt.wantMatch {
				t.Fatalf("parseReviewTrigger(%q, %q) = (%q, %v), want (%q, %v)",
					tt.body, trigger, gotAgent, gotMatch, tt.wantAgent, tt.wantMatch)
			}
		})
	}
}

func TestLinkedIssueRefs(t *testing.T) {
	self := issueRef{owner: "owner", repo: "repo", number: 12}
	tests := []struct {
		name string
		body string
		want []issueRef
	}{
		{
			name: "closing keyword in the same repo",
			body: "Implements the fix.\n\nCloses #7",
			want: []issueRef{{"owner", "repo", 7}},
		},
		{
			name: "cross-repo and URL references",
			body: "See other/proj#3 and https://github.com/third/party/issues/99",
			want: []issueRef{{"other", "proj", 3}, {"third", "party", 99}},
		},
		{
			name: "the pull request itself and duplicates are skipped",
			body: "Follow-up to #12, relates to #7 and again #7",
			want: []issueRef{{"owner", "repo", 7}},
		},
		{
			name: "references inside words are not matched",
			body: "the fragment in path/to/file.go#7 stays out, but #9 counts",
			want: []issueRef{{"owner", "repo", 9}},
		},
		{
			name: "no references",
			body: "Just a description with a color #ffffff and a number 42.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := linkedIssueRefs(tt.body, self)
			if len(got) != len(tt.want) {
				t.Fatalf("linkedIssueRefs = %+v, want %+v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("linkedIssueRefs = %+v, want %+v", got, tt.want)
				}
			}
		})
	}
}

func TestLinkedIssueRefsCapped(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= reviewLinkedIssueLimit+3; i++ {
		fmt.Fprintf(&b, "closes #%d ", i)
	}
	if got := linkedIssueRefs(b.String(), issueRef{owner: "o", repo: "r", number: 100}); len(got) != reviewLinkedIssueLimit {
		t.Fatalf("linkedIssueRefs returned %d refs, want the %d-ref cap", len(got), reviewLinkedIssueLimit)
	}
}

func TestReviewPromptCarriesPRAndLinkedIssueDiscussion(t *testing.T) {
	dir := t.TempDir()
	bare := seedOrigin(t, dir)
	head := seedPullRef(t, bare, 1)
	fake := &fakeProvider{
		bare:    bare,
		state:   hosting.PROpen,
		headSHA: head,
		prCommentEvents: []session.PRComment{{
			PR:      session.PullRequest{Owner: "owner", Repo: "repo", Number: 1, HTMLURL: "http://fake/pr/1"},
			Comment: session.Comment{ID: 404, Author: "codey-bot", Body: "/codey review", CreatedAt: time.Now().UTC()},
		}},
		diffLines: map[string]map[int]bool{"README.md": {1: true}},
		prConversation: session.PRConversation{
			Author: "alice",
			Body:   "Explains the seed better.\n\nCloses #7 and follows up on #2",
			Feedback: []session.Feedback{
				{Kind: session.KindComment, Author: "bob", Body: "please mention the defaults"},
				{Kind: session.KindComment, Author: "codey-bot", Body: "/codey review claude"},
				{Kind: session.KindComment, Author: "codey-bot", Body: "/codey review"},
			},
		},
		issueConversations: map[int]session.IssueConversation{
			7: {
				Owner: "owner", Repo: "repo", Number: 7, State: hosting.IssueOpen, Author: "carol", Body: "New users can't tell what the seed does.",
				Comments: []session.Feedback{{Kind: session.KindComment, Author: "dave", Body: "an example would help"}},
			},
		},
	}
	m, st := newTestManager(t, fake)
	m.cfg.PRReviewTrigger = "/codey review"
	var prompt string
	m.runAgentOverride = func(ctx context.Context, workdir, p, resume string) (*agent.Result, error) {
		prompt = p
		return &agent.Result{SessionID: "rev-ctx", Result: `{"summary":"ok","comments":[]}`}, nil
	}

	m.PollOnce()
	waitForReviewTriggerStatus(t, st, 404, session.StatusReviewed)

	for _, want := range []string{
		"Explains the seed better.",
		"<comment 1 by bob>\nplease mention the defaults\n</comment 1>",
		"Linked issue #7 (open)",
		"New users can't tell what the seed does.",
		"<comment 1 by dave>\nan example would help\n</comment 1>",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("review prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "/codey review") {
		t.Fatalf("review prompt should omit current and prior trigger comments:\n%s", prompt)
	}
	// The PR's own number is skipped, and #2 is resolved but contributes
	// nothing because the provider reports it as not an issue.
	wantRefs := []string{"owner/repo#7", "owner/repo#2"}
	if !slices.Equal(fake.issueConversationRefs, wantRefs) {
		t.Fatalf("resolved references = %v, want %v", fake.issueConversationRefs, wantRefs)
	}
}

func TestParseReviewResultAlwaysComment(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{name: "no event field", raw: `{"summary":"Looks fine.","comments":[]}`},
		{name: "explicit comment", raw: `{"event":"COMMENT","summary":"Looks fine.","comments":[]}`},
		{name: "request changes ignored", raw: `{"event":"REQUEST_CHANGES","summary":"Please fix.","comments":[]}`},
		{name: "approve ignored", raw: `{"event":"APPROVE","summary":"LGTM","comments":[]}`},
		{name: "lowercase approve ignored", raw: `{"event":"approve","summary":"LGTM","comments":[]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseReviewResult(tt.raw)
			if err != nil {
				t.Fatalf("parseReviewResult: %v", err)
			}
			if got.Event != "COMMENT" {
				t.Fatalf("Event = %q, want COMMENT", got.Event)
			}
		})
	}
}

func TestParseReviewResultRecoversWrappedJSON(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{
			name: "explanation before JSON",
			raw:  `After reviewing the changes, here is the result: {"summary":"Looks fine.","comments":[]}`,
		},
		{
			name: "markdown fence",
			raw:  "```json\n{\"summary\":\"Looks fine.\",\"comments\":[]}\n```",
		},
		{
			name: "braces inside string",
			raw:  `Review: {"summary":"Use {} for an empty value.","comments":[]} Thanks.`,
		},
		{
			name: "unrelated object before review",
			raw:  `Metadata {"status":"done"}; review {"summary":"Looks fine.","comments":[]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseReviewResult(tt.raw)
			if err != nil {
				t.Fatalf("parseReviewResult: %v", err)
			}
			if got.Event != "COMMENT" || got.Body == "" {
				t.Fatalf("parsed review = %+v", got)
			}
		})
	}
}

func TestParseReviewResultRejectsNonReviewOutput(t *testing.T) {
	for _, raw := range []string{
		"After reviewing the changes, everything looks fine.",
		`Agent metadata: {"status":"done"}`,
		`Review: {"summary":"unterminated}`,
	} {
		if _, err := parseReviewResult(raw); err == nil {
			t.Fatalf("parseReviewResult(%q) unexpectedly succeeded", raw)
		}
	}
}

func TestValidateReviewAlwaysComment(t *testing.T) {
	diffLines := map[string]map[int]bool{
		"a.go": {10: true},
	}
	for _, event := range []string{"", "COMMENT", "REQUEST_CHANGES", "APPROVE", "approve", "bogus"} {
		t.Run(event, func(t *testing.T) {
			got := validateReview(session.Review{
				Event: event,
				Body:  "summary",
				Comments: []session.ReviewComment{
					{Path: "a.go", Line: 10, Body: "nits"},
				},
			}, diffLines)
			if got.Event != "COMMENT" {
				t.Fatalf("Event = %q, want COMMENT", got.Event)
			}
			if len(got.Comments) != 1 {
				t.Fatalf("valid comment dropped: %+v", got.Comments)
			}
		})
	}
}

func TestCreateReviewSessionAPI(t *testing.T) {
	dir := t.TempDir()
	bare := seedOrigin(t, dir)
	head := seedPullRef(t, bare, 7)
	fake := &fakeProvider{
		bare:      bare,
		plain:     "https://github.com/owner/repo.git",
		state:     hosting.PROpen,
		headSHA:   head,
		diffLines: map[string]map[int]bool{"README.md": {1: true}},
	}
	m, st := newTestManager(t, fake)
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		return &agent.Result{SessionID: "api-review", Result: `{"event":"COMMENT","summary":"LGTM","comments":[]}`}, nil
	}

	s, err := m.CreateReviewSession(context.Background(), CreateReviewParams{
		RepoURL:  "owner/repo",
		PRNumber: 7,
		Agent:    "codex",
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.Mode != session.ModeReview || s.PRNumber != 7 || s.Agent != "codex" || s.AgentAutoSelected {
		t.Fatalf("created session = %+v", s)
	}
	if s.ReviewTriggerCommentID != 0 {
		t.Fatalf("API reviews must not claim a trigger comment: %+v", s)
	}
	if s.PRURL != "https://github.com/owner/repo/pull/7" {
		t.Fatalf("PRURL = %q", s.PRURL)
	}
	if s.LastHeadSHA != head {
		t.Fatalf("LastHeadSHA = %q, want %q", s.LastHeadSHA, head)
	}

	done := waitStatus(t, st, s.ID, session.StatusReviewed)
	if done.Status != session.StatusReviewed {
		t.Fatalf("status = %q", done.Status)
	}
	if len(fake.postedReviews) != 1 {
		t.Fatalf("posted reviews = %d", len(fake.postedReviews))
	}
}

func TestCreateReviewSessionAPIValidation(t *testing.T) {
	fake := &fakeProvider{state: hosting.PRClosed, headSHA: "dead"}
	m, _ := newTestManager(t, fake)
	ctx := context.Background()

	if _, err := m.CreateReviewSession(ctx, CreateReviewParams{RepoURL: "owner/repo"}); err == nil {
		t.Fatal("missing pr_number should fail")
	}
	if _, err := m.CreateReviewSession(ctx, CreateReviewParams{RepoURL: "owner/repo", PRNumber: 1}); err == nil {
		t.Fatal("closed PR should fail")
	}
	fake.state = hosting.PROpen
	if _, err := m.CreateReviewSession(ctx, CreateReviewParams{
		RepoURL: "owner/repo", PRNumber: 1, Agent: "nope",
	}); err == nil {
		t.Fatal("unknown agent should fail")
	}
	if _, err := m.CreateReviewSession(ctx, CreateReviewParams{
		RepoURL: "owner/repo", PRNumber: 1, WebhookURL: "not-a-url",
	}); err == nil {
		t.Fatal("invalid webhook should fail")
	}

	fake.prInfoErr = fmt.Errorf("get PR #1: %w: 404", hosting.ErrNotFound)
	_, err := m.CreateReviewSession(ctx, CreateReviewParams{RepoURL: "owner/repo", PRNumber: 1})
	if !errors.Is(err, hosting.ErrNotFound) {
		t.Fatalf("missing PR: err=%v, want ErrNotFound", err)
	}
	if IsUpstream(err) {
		t.Fatal("missing PR must not be classified as upstream")
	}

	fake.prInfoErr = errors.New("github 502: bad gateway")
	_, err = m.CreateReviewSession(ctx, CreateReviewParams{RepoURL: "owner/repo", PRNumber: 1})
	if !IsUpstream(err) {
		t.Fatalf("provider failure: err=%v, want UpstreamError", err)
	}
}

// Trigger discovery rescans the same comments on every tick, so the two
// outcomes it must treat as "nothing to do" rather than as errors — a pull
// request that is no longer open, and a comment another session already claimed
// — are what keep it from logging noise or reviewing twice.
func TestReviewTriggerSkipsClosedPRAndClaimedComment(t *testing.T) {
	fake := &fakeProvider{state: hosting.PRClosed, headSHA: "head"}
	m, st := newTestManager(t, fake)
	ctx := context.Background()
	pr := session.PullRequest{Owner: "owner", Repo: "repo", Number: 1, HTMLURL: "http://fake/pr/1"}
	cm := session.Comment{ID: 101, Author: "codey-bot"}

	if _, err := m.claimReviewTrigger(ctx, fake, pr, cm, ""); !skippedTrigger(err) {
		t.Fatalf("closed PR: err=%v, want a skipped trigger", err)
	}
	if sessions, err := st.List(); err != nil || len(sessions) != 0 {
		t.Fatalf("closed PR must not create a session: %v (err=%v)", sessions, err)
	}

	fake.state = hosting.PROpen
	if _, err := m.claimReviewTrigger(ctx, fake, pr, cm, ""); err != nil {
		t.Fatal(err)
	}
	_, err := m.claimReviewTrigger(ctx, fake, pr, cm, "")
	if !errors.Is(err, errTriggerClaimed) || !skippedTrigger(err) {
		t.Fatalf("second claim: err=%v, want errTriggerClaimed", err)
	}
	sessions, err := st.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("one comment must claim one session, got %d", len(sessions))
	}
}

func TestCreateReviewSessionAgentSelection(t *testing.T) {
	tests := []struct {
		name          string
		requested     string
		paused        string
		wantAgent     string
		wantAutomatic bool
	}{
		{
			name:          "bare trigger selects a non-throttled agent",
			paused:        "claude",
			wantAgent:     "codex",
			wantAutomatic: true,
		},
		{
			name:          "configured agent is pinned even when throttled",
			requested:     "codex",
			paused:        "codex",
			wantAgent:     "codex",
			wantAutomatic: false,
		},
		{
			name:          "unknown agent falls back to a non-throttled agent",
			requested:     "missing",
			paused:        "claude",
			wantAgent:     "codex",
			wantAutomatic: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeProvider{state: hosting.PROpen, headSHA: "head"}
			m, _ := newTestManager(t, fake)
			m.gateFor(tt.paused).pause(time.Now().Add(time.Minute))

			s, err := m.claimReviewTrigger(context.Background(), fake, session.PullRequest{
				Owner: "owner", Repo: "repo", Number: 1, HTMLURL: "http://fake/pr/1",
			}, session.Comment{ID: 101, Author: "codey-bot"}, tt.requested)
			if err != nil {
				t.Fatal(err)
			}
			if s.ReviewTriggerCommentID != 101 {
				t.Fatalf("review trigger was not claimed: %+v", s)
			}
			if s.Agent != tt.wantAgent || s.AgentAutoSelected != tt.wantAutomatic {
				t.Fatalf("agent selection = (%q, automatic=%v), want (%q, automatic=%v)",
					s.Agent, s.AgentAutoSelected, tt.wantAgent, tt.wantAutomatic)
			}
		})
	}
}

func TestPRReviewRecoveryUsesExistingMarker(t *testing.T) {
	dir := t.TempDir()
	bare := seedOrigin(t, dir)
	head := seedPullRef(t, bare, 1)
	fake := &fakeProvider{bare: bare, state: hosting.PROpen, headSHA: head}
	m, st := newTestManager(t, fake)
	now := time.Now().UTC()
	s := session.Session{
		ID:                     "review-recover",
		Mode:                   session.ModeReview,
		RepoURL:                "owner/repo",
		Provider:               fake.Name(),
		Agent:                  "claude",
		Owner:                  "owner",
		Repo:                   "repo",
		Workspace:              filepath.Join(m.cfg.WorkspaceDir, "review-recover"),
		PRNumber:               1,
		PRURL:                  "http://fake/pr/1",
		ReviewTriggerCommentID: 202,
		Status:                 session.StatusWorking,
		LastHeadSHA:            head,
		CreatedAt:              now,
		UpdatedAt:              now,
	}
	fake.existingReviewMarkers = []string{reviewMarker(s)}
	if err := st.Put(s); err != nil {
		t.Fatal(err)
	}

	if err := m.RecoverOnStartup(); err != nil {
		t.Fatal(err)
	}
	cur := waitStatus(t, st, s.ID, session.StatusReviewed)
	if cur.Status != session.StatusReviewed {
		t.Fatalf("not recovered: %+v", cur)
	}
	if len(fake.postedReviews) != 0 {
		t.Fatalf("existing marker should avoid duplicate post, got %d reviews", len(fake.postedReviews))
	}
}
