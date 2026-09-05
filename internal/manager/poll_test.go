package manager

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/gitops"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
	"github.com/pliu/codey/internal/store"
)

func TestFeedbackAddressedAndPushed(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	commentAt := time.Now().UTC().Add(time.Second)
	fake.feedback = []session.Feedback{
		{Kind: "comment", Author: "alice", Body: "please rename the file", CreatedAt: commentAt},
	}
	var gotPrompt, gotResume string
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		gotPrompt, gotResume = prompt, resume
		if err := os.WriteFile(filepath.Join(workdir, "feature.txt"), []byte("v2\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-1", Result: "Renamed as requested.", CostUSD: 0.02}, nil
	}

	pollAndWait(t, m)
	s2 := waitStatus(t, st, s.ID, session.StatusWatching)

	if gotResume != "cs-1" {
		t.Fatalf("work unit should resume the claude session, got resume=%q", gotResume)
	}
	if !strings.Contains(gotPrompt, "please rename the file") {
		t.Fatalf("prompt missing the comment:\n%s", gotPrompt)
	}
	if len(fake.posted) != 1 || !strings.Contains(fake.posted[0], "Renamed as requested.") {
		t.Fatalf("reply not posted: %v", fake.posted)
	}
	if !strings.Contains(fake.posted[0], commentMarker) {
		t.Fatal("reply should carry the codey marker")
	}
	if !strings.Contains(fake.posted[0], "Reply by `claude`") {
		t.Fatalf("reply should name the agent that made it: %q", fake.posted[0])
	}
	if s2.LastHeadSHA == s.LastHeadSHA {
		t.Fatal("head cursor should advance after pushing changes")
	}
	if got := gitOut(t, fake.bare, "rev-parse", s.Branch); got != s2.LastHeadSHA {
		t.Fatalf("pushed sha mismatch: origin=%s cursor=%s", got, s2.LastHeadSHA)
	}
	if !s2.LastCheckedAt.After(commentAt) {
		t.Fatal("comment cursor should advance past the handled comment")
	}
	runs, err := st.ListAgentRuns(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("agent runs = %+v, want initial + feedback", runs)
	}
	if runs[1].Kind != "feedback" || runs[1].CostUSD != 0.02 {
		t.Fatalf("feedback agent run = %+v", runs[1])
	}

	// Same feedback again: now filtered by the cursor, no new work.
	called := false
	m.runAgentOverride = func(context.Context, string, string, string) (*agent.Result, error) {
		called = true
		return nil, nil
	}
	fake.headSHA = s2.LastHeadSHA
	pollAndWait(t, m)
	if called {
		t.Fatal("already-handled feedback must not trigger another work unit")
	}
}

func TestFeedbackCommentRetryDoesNotRerunAgent(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	fake.feedback = []session.Feedback{{
		Kind: session.KindComment, Author: "alice", Body: "please update this",
		CreatedAt: time.Now().UTC().Add(time.Second),
	}}
	fake.postCommentErrs = []error{fmt.Errorf("temporary GitHub failure")}
	var calls atomic.Int32
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		calls.Add(1)
		if err := os.WriteFile(filepath.Join(workdir, "feature.txt"), []byte("v2\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-1", Result: "Updated."}, nil
	}

	pollAndWait(t, m)
	pending := waitStatus(t, st, s.ID, session.StatusWorking)
	if pending.PendingDelivery == nil || pending.PendingDelivery.Kind != session.PendingComment {
		t.Fatalf("comment delivery not preserved: %+v", pending.PendingDelivery)
	}
	pollAndWait(t, m)
	cur := waitStatus(t, st, s.ID, session.StatusWatching)
	if calls.Load() != 1 {
		t.Fatalf("agent ran %d times, want 1", calls.Load())
	}
	if fake.postCommentAttempts != 2 || len(fake.posted) != 1 {
		t.Fatalf("comment attempts=%d successful comments=%d, want 2 and 1", fake.postCommentAttempts, len(fake.posted))
	}
	if cur.PendingDelivery != nil {
		t.Fatalf("pending delivery not cleared: %+v", cur.PendingDelivery)
	}
	runs, err := st.ListAgentRuns(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("agent runs=%d, want initial + one feedback run", len(runs))
	}
}

func TestNonRetryablePushErrorNotifiesAndAdvancesCursor(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, rec := newTestManagerN(t, fake)
	s := startSession(t, m, st)
	rejectPushesWithWorkflowScopeError(t, fake.bare)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	commentAt := time.Now().UTC().Add(time.Second)
	fake.feedback = []session.Feedback{
		{Kind: session.KindComment, Author: "alice", Body: "please add CI", CreatedAt: commentAt},
	}
	var calls atomic.Int32
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		calls.Add(1)
		path := filepath.Join(workdir, ".github", "workflows")
		if err := os.MkdirAll(path, 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(path, "ci.yml"), []byte("name: CI\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-1", Result: "Added CI."}, nil
	}

	pollAndWait(t, m)
	cur := waitStatus(t, st, s.ID, session.StatusWatching)

	if len(fake.posted) != 0 {
		t.Fatalf("push errors notify via the event channel only, but a PR comment was posted: %v", fake.posted)
	}
	if !cur.LastCheckedAt.After(commentAt) {
		t.Fatal("comment cursor should advance past the handled feedback")
	}
	if cur.LastHeadSHA != s.LastHeadSHA {
		t.Fatalf("head cursor = %s, want original head %s", cur.LastHeadSHA, s.LastHeadSHA)
	}
	if !strings.Contains(cur.Error, "refusing to allow") {
		t.Fatalf("session error should retain the push failure, got %q", cur.Error)
	}
	if !slices.Contains(rec.types(), session.EventError) {
		t.Fatalf("expected an error notification event, got %v", rec.types())
	}
	rec.mu.Lock()
	var errMessage string
	for _, e := range rec.events {
		if e.Type == session.EventError {
			errMessage = e.Message
		}
	}
	rec.mu.Unlock()
	if !strings.Contains(errMessage, "without `workflow` scope") {
		t.Fatalf("error event should carry the git error detail, got %q", errMessage)
	}

	pollAndWait(t, m)
	if calls.Load() != 1 {
		t.Fatalf("same feedback should not be retried after non-retryable push rejection, agent ran %d times", calls.Load())
	}
}

func TestRetryablePushErrorRetriesWithoutRegenerating(t *testing.T) {
	oldInitial, oldMax := retryablePushInitialBackoff, retryablePushMaxBackoff
	retryablePushInitialBackoff = 300 * time.Millisecond
	retryablePushMaxBackoff = 300 * time.Millisecond
	t.Cleanup(func() {
		retryablePushInitialBackoff = oldInitial
		retryablePushMaxBackoff = oldMax
	})

	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, rec := newTestManagerN(t, fake)
	s := startSession(t, m, st)
	rejectPushesWithMessageForAttempts(t, fake.bare, "fatal: unable to access 'https://github.com/owner/repo.git/': Could not resolve host: github.com", 1)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	commentAt := time.Now().UTC().Add(time.Second)
	fake.feedback = []session.Feedback{
		{Kind: session.KindComment, Author: "alice", Body: "please add CI", CreatedAt: commentAt},
	}
	var calls atomic.Int32
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		calls.Add(1)
		if err := os.WriteFile(filepath.Join(workdir, "retry.txt"), []byte(fmt.Sprintf("attempt %d\n", calls.Load())), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-1", Result: "Updated."}, nil
	}

	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		m.PollOnce()
	}()
	waitCond(t, "the feedback push to be persisted before its retry", func() bool {
		countRaw, readErr := os.ReadFile(filepath.Join(fake.bare, "hooks", "pre-receive.count"))
		cur, ok, getErr := st.Get(s.ID)
		if getErr != nil {
			t.Fatal(getErr)
		}
		return readErr == nil && strings.TrimSpace(string(countRaw)) == "1" &&
			ok && cur.PendingDelivery != nil && cur.PendingDelivery.Push
	})
	select {
	case <-pollDone:
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for retryable push")
	}
	cur := waitStatus(t, st, s.ID, session.StatusWatching)

	if calls.Load() != 1 {
		t.Fatalf("agent should not rerun for retryable push retry, ran %d times", calls.Load())
	}
	if countRaw, err := os.ReadFile(filepath.Join(fake.bare, "hooks", "pre-receive.count")); err != nil {
		t.Fatal(err)
	} else if strings.TrimSpace(string(countRaw)) != "2" {
		t.Fatalf("expected two push attempts, got %q", strings.TrimSpace(string(countRaw)))
	}
	if len(fake.posted) != 1 || !strings.Contains(fake.posted[0], "Updated.") {
		t.Fatalf("retryable push should eventually post the agent reply, got %v", fake.posted)
	}
	if !cur.LastCheckedAt.After(commentAt) {
		t.Fatal("comment cursor should advance after retryable push eventually succeeds")
	}
	if cur.LastHeadSHA == s.LastHeadSHA {
		t.Fatal("head cursor should advance after retryable push eventually succeeds")
	}
	if cur.Error != "" {
		t.Fatalf("retryable push error should not remain on the session after success, got %q", cur.Error)
	}
	if slices.Contains(rec.types(), session.EventError) {
		t.Fatalf("retryable push error should not emit error event, got %v", rec.types())
	}
}

func TestCloseDuringWorkUnitReplyStaysClosed(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	fake.feedback = []session.Feedback{
		{Kind: session.KindComment, Author: "alice", Body: "please update this", CreatedAt: time.Now().UTC().Add(time.Second)},
	}
	fake.postCommentStarted = make(chan struct{}, 1)
	fake.continuePostComment = make(chan struct{})
	m.runAgentOverride = agentStub("Updated.", map[string]string{"feature.txt": "v2\n"})

	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		m.PollOnce()
	}()
	select {
	case <-fake.postCommentStarted:
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for work unit to start posting its reply")
	}

	if err := m.CloseSession(s.ID); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	waitStatus(t, st, s.ID, session.StatusClosed)

	close(fake.continuePostComment)
	select {
	case <-pollDone:
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for poll to finish")
	}

	cur, _, err := st.Get(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Status != session.StatusClosed {
		t.Fatalf("status = %q, want closed", cur.Status)
	}
	if len(fake.deletedBranches) != 0 {
		t.Fatalf("manual session closure must leave an open PR branch intact, deleted=%v", fake.deletedBranches)
	}
}

// rewindCursor moves a session's comment cursor into the past so tests can
// place feedback at arbitrary ages relative to now (the cursor is otherwise
// pinned to creation time, which would filter out backdated comments).
func rewindCursor(t *testing.T, st store.Store, id string, d time.Duration) session.Session {
	t.Helper()
	if err := st.Update(id, func(x *session.Session) {
		x.LastCheckedAt = time.Now().UTC().Add(-d)
	}); err != nil {
		t.Fatal(err)
	}
	s, _, err := st.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestReviewCommentsBatchedUntilQuiet(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)
	s = rewindCursor(t, st, s.ID, time.Hour)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	called := false
	m.runAgentOverride = func(ctx context.Context, wd, p, r string) (*agent.Result, error) {
		called = true
		return &agent.Result{SessionID: "cs-1", Result: "Addressed review."}, nil
	}

	// A recent inline comment is held, not run immediately.
	fake.feedback = []session.Feedback{
		{Kind: "review_comment", Author: "alice", Body: "nit: rename", CreatedAt: time.Now().UTC().Add(-2 * time.Minute)},
	}
	pollAndWait(t, m)
	if called {
		t.Fatal("a recent inline comment should be batched, not run immediately")
	}
	if len(fake.posted) != 0 {
		t.Fatalf("no reply expected while batching, got %v", fake.posted)
	}
	if s2, _, _ := st.Get(s.ID); !s2.LastCheckedAt.Equal(s.LastCheckedAt) {
		t.Fatal("comment cursor must not advance while batching")
	}

	// Once the window has elapsed since the newest inline comment, it runs.
	fake.feedback = []session.Feedback{
		{Kind: "review_comment", Author: "alice", Body: "nit: rename", CreatedAt: time.Now().UTC().Add(-(reviewCommentBatchWindow + time.Minute))},
	}
	pollAndWait(t, m)
	waitStatus(t, st, s.ID, session.StatusWatching)
	if !called {
		t.Fatal("an inline comment older than the batch window should run")
	}
	if len(fake.posted) != 1 || !strings.Contains(fake.posted[0], "Addressed review.") {
		t.Fatalf("expected one reply after the window elapsed, got %v", fake.posted)
	}
}

// TestPRClosedDuringReviewCommentBatchClosesSession: while holding for the
// inline-comment batch window, a PR close must end the session without ever
// launching a work unit (merge/close is re-checked on every poll before the hold).
func TestPRClosedDuringReviewCommentBatchClosesSession(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)
	s = rewindCursor(t, st, s.ID, time.Hour)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	called := false
	m.runAgentOverride = func(ctx context.Context, wd, p, r string) (*agent.Result, error) {
		called = true
		return &agent.Result{SessionID: "cs-1", Result: "should not run"}, nil
	}

	// Recent inline comment: session holds, does not work.
	fake.feedback = []session.Feedback{
		{Kind: session.KindReviewComment, Author: "alice", Body: "nit: rename", CreatedAt: time.Now().UTC().Add(-2 * time.Minute)},
	}
	pollAndWait(t, m)
	if called {
		t.Fatal("a recent inline comment should be batched, not run immediately")
	}
	if cur, _, _ := st.Get(s.ID); cur.Status != session.StatusWatching {
		t.Fatalf("status = %q while batching, want watching", cur.Status)
	}

	// PR closed during the hold: next poll must finish the session, not address comments.
	fake.state = hosting.PRClosed
	// Even if the batch window has already elapsed, a closed PR wins.
	fake.feedback = []session.Feedback{
		{Kind: session.KindReviewComment, Author: "alice", Body: "nit: rename", CreatedAt: time.Now().UTC().Add(-(reviewCommentBatchWindow + time.Minute))},
	}
	pollAndWait(t, m)
	cur := waitStatus(t, st, s.ID, session.StatusClosed)
	if called {
		t.Fatal("closed PR during batch hold must not launch a work unit")
	}
	if len(fake.posted) != 0 {
		t.Fatalf("no reply expected after PR closed during batch hold, got %v", fake.posted)
	}
	if cur.Status != session.StatusClosed {
		t.Fatalf("status = %q, want closed", cur.Status)
	}
	if !slices.Equal(fake.deletedBranches, []string{s.Branch}) {
		t.Fatalf("deleted branches = %v, want [%s]", fake.deletedBranches, s.Branch)
	}
}

// TestPRMergedDuringReviewCommentBatchClosesSession is the merge counterpart:
// merging during the batch hold ends the session without addressing comments.
func TestPRMergedDuringReviewCommentBatchClosesSession(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)
	s = rewindCursor(t, st, s.ID, time.Hour)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	called := false
	m.runAgentOverride = func(ctx context.Context, wd, p, r string) (*agent.Result, error) {
		called = true
		return &agent.Result{SessionID: "cs-1", Result: "should not run"}, nil
	}

	fake.feedback = []session.Feedback{
		{Kind: session.KindReviewComment, Author: "alice", Body: "nit: rename", CreatedAt: time.Now().UTC().Add(-2 * time.Minute)},
	}
	pollAndWait(t, m)
	if called {
		t.Fatal("a recent inline comment should be batched, not run immediately")
	}

	fake.state = hosting.PRMerged
	pollAndWait(t, m)
	waitStatus(t, st, s.ID, session.StatusMerged)
	if called {
		t.Fatal("merged PR during batch hold must not launch a work unit")
	}
	if len(fake.posted) != 0 {
		t.Fatalf("no reply expected after PR merged during batch hold, got %v", fake.posted)
	}
}

// TestReviewBatchWait covers the batch-window decision matrix directly;
// TestReviewCommentsBatchedUntilQuiet proves checkSession actually wires it in.
func TestReviewBatchWait(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	at := func(min int) time.Time { return now.Add(time.Duration(min) * time.Minute) }
	fb := func(kind string, min int) session.Feedback {
		return session.Feedback{Kind: kind, CreatedAt: at(min)}
	}
	tests := []struct {
		name     string
		feedback []session.Feedback
		wantHold bool
	}{
		{"empty", nil, false},
		{"regular comment only", []session.Feedback{fb(session.KindComment, -1)}, false},
		{"review summary only", []session.Feedback{fb(session.KindReview, -1)}, false},
		{"recent inline held", []session.Feedback{fb(session.KindReviewComment, -5)}, true},
		{"aged inline runs", []session.Feedback{fb(session.KindReviewComment, -20)}, false},
		{"regular does not bypass recent inline", []session.Feedback{fb(session.KindComment, -1), fb(session.KindReviewComment, -2)}, true},
		{"keys off newest inline", []session.Feedback{fb(session.KindReviewComment, -20), fb(session.KindReviewComment, -3)}, true},
		{"all inline aged runs", []session.Feedback{fb(session.KindReviewComment, -20), fb(session.KindReviewComment, -16)}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if hold := reviewBatchWait(tt.feedback, now) > 0; hold != tt.wantHold {
				t.Fatalf("hold = %v, want %v", hold, tt.wantHold)
			}
		})
	}
}

func TestCommentsFilteredByMarkerNotAuthor(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	at := time.Now().UTC().Add(time.Second)
	// One comment from the SAME account codey's token uses (fakeProvider's
	// SelfLogin is "codey-bot") — this must still be processed. One that
	// carries codey's marker — this must be ignored.
	fake.feedback = []session.Feedback{
		{Kind: "comment", Author: "codey-bot", Body: "please add a test", CreatedAt: at},
		{Kind: "comment", Author: "alice", Body: "earlier codey reply " + commentMarker, CreatedAt: at.Add(time.Millisecond)},
	}
	var gotPrompt string
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		gotPrompt = prompt
		return &agent.Result{SessionID: "cs-1", Result: "Added a test."}, nil
	}

	pollAndWait(t, m)
	waitStatus(t, st, s.ID, session.StatusWatching)

	if !strings.Contains(gotPrompt, "please add a test") {
		t.Fatalf("same-account comment should be processed:\n%s", gotPrompt)
	}
	if strings.Contains(gotPrompt, commentMarker) {
		t.Fatal("marker-stamped comment should be filtered out")
	}
}

func TestPRCommentUsersFilterWatchedFeedback(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	m.cfg.PRCommentUsers = stringSet("alice")
	s := startSession(t, m, st)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	at := time.Now().UTC().Add(time.Second)
	fake.feedback = []session.Feedback{
		{Kind: session.KindComment, Author: "bob", Body: "please change this", CreatedAt: at},
		{Kind: session.KindReviewComment, Author: "carol", Body: "recent inline comment", CreatedAt: at.Add(time.Second)},
	}
	called := false
	m.runAgentOverride = func(context.Context, string, string, string) (*agent.Result, error) {
		called = true
		return &agent.Result{SessionID: "cs-1", Result: "should not run"}, nil
	}

	pollAndWait(t, m)
	cur := waitStatus(t, st, s.ID, session.StatusWatching)
	if called {
		t.Fatal("feedback from users outside PR_COMMENT_USERS started a work unit")
	}
	if !cur.LastCheckedAt.After(at.Add(time.Second)) {
		t.Fatalf("cursor did not consume ignored feedback: got %v", cur.LastCheckedAt)
	}

	allowedAt := cur.LastCheckedAt.Add(time.Second)
	fake.feedback = append(fake.feedback, session.Feedback{
		Kind: session.KindComment, Author: "Alice", Body: "allowed request", CreatedAt: allowedAt,
	})
	var gotPrompt string
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		gotPrompt = prompt
		return &agent.Result{SessionID: "cs-1", Result: "Handled."}, nil
	}

	pollAndWait(t, m)
	waitStatus(t, st, s.ID, session.StatusWatching)
	if !strings.Contains(gotPrompt, "allowed request") {
		t.Fatalf("allowed user's comment did not start a work unit:\n%s", gotPrompt)
	}
	if strings.Contains(gotPrompt, "please change this") || strings.Contains(gotPrompt, "recent inline comment") {
		t.Fatalf("disallowed feedback leaked into prompt:\n%s", gotPrompt)
	}
}

func TestReviewTriggerOnlyCommentDoesNotStartImplementWork(t *testing.T) {
	dir := t.TempDir()
	bare := seedOrigin(t, dir)
	fake := &fakeProvider{bare: bare}
	m, st := newTestManager(t, fake)
	m.cfg.PRReviewTrigger = "/codey review"
	s := startSession(t, m, st)
	// Review sessions clone pull/N/head; point it at the implement branch tip.
	_ = seedPullRef(t, bare, s.PRNumber)
	before := s.LastCheckedAt

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	at := time.Now().UTC().Add(time.Second)
	// Implement feedback path sees only the review trigger.
	fake.feedback = []session.Feedback{
		{Kind: session.KindComment, Author: "alice", Body: "/codey review", CreatedAt: at},
	}
	// Review-trigger discovery (separate from implement feedback).
	fake.prCommentEvents = []session.PRComment{{
		PR:      session.PullRequest{Owner: "owner", Repo: "repo", Number: s.PRNumber, HTMLURL: s.PRURL},
		Comment: session.Comment{ID: 501, Author: "codey-bot", Body: "/codey review", CreatedAt: at},
	}}
	fake.diffLines = map[string]map[int]bool{"feature.txt": {1: true}}

	// Review agent returns structured JSON; implement agent must not run.
	implementRan := false
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		if strings.Contains(prompt, "Produce only valid JSON") {
			return &agent.Result{SessionID: "rev-1", Result: `{"event":"COMMENT","summary":"LGTM","comments":[]}`}, nil
		}
		implementRan = true
		return &agent.Result{SessionID: "cs-1", Result: "should not run"}, nil
	}

	// One poll should: claim review session + skip implement work unit +
	// advance implement cursor past the trigger-only comments.
	m.PollOnce()
	cur := waitStatus(t, st, s.ID, session.StatusWatching)
	if implementRan {
		t.Fatal("review-trigger-only comments must not start implement work")
	}
	if !cur.LastCheckedAt.After(before) {
		t.Fatalf("implement cursor should advance past trigger-only comments: before=%v after=%v", before, cur.LastCheckedAt)
	}
	if !cur.LastCheckedAt.After(at) {
		t.Fatalf("implement cursor should pass the trigger timestamp %v, got %v", at, cur.LastCheckedAt)
	}

	// Drive the review task to completion (async via startReview).
	pollUntil(t, m, "the triggered review session to complete", func() bool {
		list, _ := st.List()
		return slices.ContainsFunc(list, func(x session.Session) bool {
			return x.Mode == session.ModeReview && x.ReviewTriggerCommentID == 501 &&
				x.Status == session.StatusReviewed
		})
	})
	if len(fake.postedReviews) != 1 {
		t.Fatalf("expected one posted review, got %d", len(fake.postedReviews))
	}
	// Implement session still watching; it never ran a work unit.
	cur, _, _ = st.Get(s.ID)
	if cur.Status != session.StatusWatching {
		t.Fatalf("implement session status = %s", cur.Status)
	}
	if implementRan {
		t.Fatal("implement work unit ran while completing the review session")
	}
}

func TestReviewTriggerInMiddleDoesNotDropEarlierComments(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	m.cfg.PRReviewTrigger = "/codey review"
	s := startSession(t, m, st)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	at := time.Now().UTC().Add(time.Second)
	// Real comment, then trigger, then another real comment — all in one poll.
	fake.feedback = []session.Feedback{
		{Kind: session.KindComment, Author: "alice", Body: "please fix the typo in foo", CreatedAt: at},
		{Kind: session.KindComment, Author: "bob", Body: "/codey review", CreatedAt: at.Add(time.Second)},
		{Kind: session.KindComment, Author: "carol", Body: "and add a unit test", CreatedAt: at.Add(2 * time.Second)},
	}
	var gotPrompt string
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		gotPrompt = prompt
		return &agent.Result{SessionID: "cs-1", Result: "Fixed and tested."}, nil
	}

	pollAndWait(t, m)
	cur := waitStatus(t, st, s.ID, session.StatusWatching)

	if !strings.Contains(gotPrompt, "please fix the typo in foo") {
		t.Fatalf("earlier real comment lost from prompt:\n%s", gotPrompt)
	}
	if !strings.Contains(gotPrompt, "and add a unit test") {
		t.Fatalf("later real comment lost from prompt:\n%s", gotPrompt)
	}
	if strings.Contains(gotPrompt, "/codey review") {
		t.Fatalf("review trigger must be stripped from prompt:\n%s", gotPrompt)
	}
	// After a successful work unit, cursor may pass the whole batch (including the middle trigger).
	if !cur.LastCheckedAt.After(at.Add(2 * time.Second)) {
		t.Fatalf("cursor should pass latest real comment, got %v", cur.LastCheckedAt)
	}
}

func TestReviewTriggerStrippedFromMixedFeedbackPrompt(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	m.cfg.PRReviewTrigger = "/codey review"
	s := startSession(t, m, st)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	at := time.Now().UTC().Add(time.Second)
	fake.feedback = []session.Feedback{
		{Kind: session.KindComment, Author: "alice", Body: "please rename the helper", CreatedAt: at},
		{Kind: session.KindComment, Author: "bob", Body: "/codey review", CreatedAt: at.Add(time.Second)},
		{Kind: session.KindComment, Author: "carol", Body: "/codey review codex", CreatedAt: at.Add(2 * time.Second)},
	}
	var gotPrompt string
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		gotPrompt = prompt
		return &agent.Result{SessionID: "cs-1", Result: "Renamed."}, nil
	}

	pollAndWait(t, m)
	cur := waitStatus(t, st, s.ID, session.StatusWatching)

	if !strings.Contains(gotPrompt, "please rename the helper") {
		t.Fatalf("real feedback missing from prompt:\n%s", gotPrompt)
	}
	if strings.Contains(gotPrompt, "/codey review") {
		t.Fatalf("review trigger comments must be stripped from prompt:\n%s", gotPrompt)
	}
	// Cursor must advance past the trailing trigger comments too (same successful batch).
	if !cur.LastCheckedAt.After(at.Add(2 * time.Second)) {
		t.Fatalf("cursor should pass latest trigger comment, got %v", cur.LastCheckedAt)
	}
}

func TestWithoutReviewTriggers(t *testing.T) {
	in := []session.Feedback{
		{Kind: session.KindComment, Body: "fix the bug"},
		{Kind: session.KindComment, Body: "/codey review"},
		{Kind: session.KindComment, Body: "/codey review grok"},
		{Kind: session.KindReviewComment, Body: "/codey review", Path: "a.go", Line: 1},
		{Kind: session.KindComment, Body: "/codey reviewer"}, // not a match (no space after trigger)
	}
	// Only the two top-level triggers go: an inline comment is not a trigger
	// wherever it points, and "/codey reviewer" is a different command.
	if got := withoutReviewTriggers(in, "/codey review"); len(got) != 3 {
		t.Fatalf("kept %d of %d comments, want 3: %+v", len(got), len(in), got)
	}
	// Default trigger when config is empty.
	bare := []session.Feedback{{Kind: session.KindComment, Body: "/codey review"}}
	if got := withoutReviewTriggers(bare, ""); len(got) != 0 {
		t.Fatalf("empty config should still strip /codey review, got %+v", got)
	}
}

func TestFeedbackAuthors(t *testing.T) {
	feedback := []session.Feedback{
		{Author: "alice"},
		{Author: "Bob"},
		{Author: "ALICE"},
		{Author: "carol"},
		{Author: "bob"},
	}
	if got, want := feedbackAuthors(feedback), []string{"alice", "Bob", "carol"}; !slices.Equal(got, want) {
		t.Fatalf("feedbackAuthors() = %v, want %v", got, want)
	}
}

func TestExternalCommitsReviewedNotModified(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)

	// Alice pushes a commit to the PR branch.
	other := filepath.Join(t.TempDir(), "alice")
	gitT(t, "", "clone", "--branch", s.Branch, fake.bare, other)
	if err := os.WriteFile(filepath.Join(other, "extra.txt"), []byte("alice was here\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, other, "add", "-A")
	gitT(t, other, "-c", "user.name=Alice", "-c", "user.email=alice@example.com", "commit", "-m", "Add extra file")
	gitT(t, other, "push", "origin", s.Branch)
	aliceSHA := gitOut(t, other, "rev-parse", "HEAD")

	fake.state = hosting.PROpen
	fake.headSHA = aliceSHA
	fake.commits = []session.Commit{
		{SHA: aliceSHA, Author: "Alice", Committer: "Alice", Subject: "Add extra file"},
	}
	var gotPrompt string
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		gotPrompt = prompt
		// Review only: no file modifications.
		return &agent.Result{SessionID: "cs-1", Result: "Looks fine; one suggestion about naming."}, nil
	}

	pollAndWait(t, m)
	s2 := waitStatus(t, st, s.ID, session.StatusWatching)

	if !strings.Contains(gotPrompt, "Add extra file") || !strings.Contains(gotPrompt, "Review") {
		t.Fatalf("prompt should ask for a review of the new commits:\n%s", gotPrompt)
	}
	if len(fake.posted) != 1 || !strings.Contains(fake.posted[0], "one suggestion") {
		t.Fatalf("review not posted: %v", fake.posted)
	}
	if s2.LastHeadSHA != aliceSHA {
		t.Fatalf("head cursor should advance to the reviewed sha, got %s", s2.LastHeadSHA)
	}
	// Review must not push anything: origin head is still Alice's commit.
	if got := gitOut(t, fake.bare, "rev-parse", s.Branch); got != aliceSHA {
		t.Fatalf("review must not modify the branch: origin=%s", got)
	}
}

func TestOwnCommitsNotReviewed(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)

	// Simulate a crash that lost the cursor update after our own push: the
	// head moved, but every new commit is codey's.
	fake.state = hosting.PROpen
	fake.headSHA = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	fake.commits = []session.Commit{
		{SHA: fake.headSHA, Author: gitops.CommitterName, Committer: gitops.CommitterName, Subject: "Address PR feedback"},
	}
	called := false
	m.runAgentOverride = func(context.Context, string, string, string) (*agent.Result, error) {
		called = true
		return nil, nil
	}

	pollAndWait(t, m)
	s2 := waitStatus(t, st, s.ID, session.StatusWatching)

	if called {
		t.Fatal("own commits must not trigger a review (self-trigger guard)")
	}
	if len(fake.posted) != 0 {
		t.Fatalf("nothing should be posted, got %v", fake.posted)
	}
	if s2.LastHeadSHA != fake.headSHA {
		t.Fatal("head cursor should silently advance past own commits")
	}
}

func TestMergeClosesSession(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)

	fake.state = hosting.PRMerged
	m.PollOnce()
	cur := waitStatus(t, st, s.ID, session.StatusMerged)
	if !slices.Equal(fake.deletedBranches, []string{s.Branch}) {
		t.Fatalf("deleted branches = %v, want [%s]", fake.deletedBranches, s.Branch)
	}
	if cur.BranchCleanupPending {
		t.Fatal("branch cleanup should no longer be pending after successful deletion")
	}
}

func TestBranchCleanupRetriesAfterTerminalSession(t *testing.T) {
	fake := &fakeProvider{
		bare:             seedOrigin(t, t.TempDir()),
		deleteBranchErrs: []error{fmt.Errorf("temporary provider failure")},
	}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)

	fake.state = hosting.PRMerged
	m.PollOnce()
	cur := waitStatus(t, st, s.ID, session.StatusMerged)
	if !cur.BranchCleanupPending {
		t.Fatal("failed branch deletion should remain pending")
	}
	if len(fake.deletedBranches) != 0 {
		t.Fatalf("deleted branches after failed attempt = %v, want none", fake.deletedBranches)
	}

	// Terminal sessions do not watch or run agents again, but their durable
	// cleanup is retried by the normal poll loop.
	m.PollOnce()
	cur, _, err := st.Get(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cur.BranchCleanupPending {
		t.Fatal("successful retry should clear pending branch cleanup")
	}
	if cur.BranchCleanupAttempts != 0 {
		t.Fatalf("cleanup attempts = %d after success, want 0", cur.BranchCleanupAttempts)
	}
	if !slices.Equal(fake.deletedBranches, []string{s.Branch}) {
		t.Fatalf("deleted branches = %v, want [%s]", fake.deletedBranches, s.Branch)
	}
}

func TestBranchCleanupStopsAfterMaximumAttempts(t *testing.T) {
	fake := &fakeProvider{
		bare: seedOrigin(t, t.TempDir()),
		deleteBranchErrs: []error{
			fmt.Errorf("permanent provider failure"),
			fmt.Errorf("permanent provider failure"),
			fmt.Errorf("permanent provider failure"),
			fmt.Errorf("must not be attempted"),
		},
	}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)

	fake.state = hosting.PRMerged
	m.PollOnce() // first attempt happens with the terminal transition
	for range branchCleanupMaxAttempts - 1 {
		m.PollOnce()
	}
	cur := waitStatus(t, st, s.ID, session.StatusMerged)
	if cur.BranchCleanupPending {
		t.Fatal("branch cleanup should stop pending after the maximum attempts")
	}
	if cur.BranchCleanupAttempts != branchCleanupMaxAttempts {
		t.Fatalf("cleanup attempts = %d, want %d", cur.BranchCleanupAttempts, branchCleanupMaxAttempts)
	}
	if fake.deleteBranchAttempts != branchCleanupMaxAttempts {
		t.Fatalf("provider deletion attempts = %d, want %d", fake.deleteBranchAttempts, branchCleanupMaxAttempts)
	}

	// Once cleanup gives up, later polls leave the terminal session alone.
	m.PollOnce()
	if fake.deleteBranchAttempts != branchCleanupMaxAttempts {
		t.Fatalf("provider deletion attempts after another poll = %d, want %d",
			fake.deleteBranchAttempts, branchCleanupMaxAttempts)
	}
}

func TestBranchCleanupSkipsEmptyLegacyBranch(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)
	if err := st.Update(s.ID, func(x *session.Session) { x.Branch = "" }); err != nil {
		t.Fatal(err)
	}

	fake.state = hosting.PRMerged
	m.PollOnce()
	cur := waitStatus(t, st, s.ID, session.StatusMerged)
	if cur.BranchCleanupPending {
		t.Fatal("empty branch should clear cleanup without a provider call")
	}
	if fake.deleteBranchAttempts != 0 {
		t.Fatalf("provider deletion attempts = %d, want 0", fake.deleteBranchAttempts)
	}
}

// TestPollIgnoresTransientNetworkError verifies that connectivity failures
// while polling a watched PR (e.g. the machine is offline, or GitHub returns a
// transient 5xx) never flip the session into error: it stays watching, no
// matter how many times the poll fails, and recovers once the host is reachable.
func TestPollRetriesTransientError(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)

	// Mimic the "no such host" DNS failure from the issue, wrapped like PRInfo
	// wraps it. Poll repeatedly; the session must never error.
	fake.prInfoErr = fmt.Errorf("get PR #%d: %w", s.PRNumber,
		&net.DNSError{Err: "no such host", Name: "api.github.com", IsNotFound: true})
	for range 5 {
		m.PollOnce()
	}

	cur, _, _ := st.Get(s.ID)
	if cur.Status != session.StatusWatching {
		t.Fatalf("status = %q, want watching (transient poll error must not error the session)", cur.Status)
	}

	// Connectivity restored: the next poll proceeds normally.
	fake.prInfoErr = nil
	fake.state = hosting.PRMerged
	m.PollOnce()
	waitStatus(t, st, s.ID, session.StatusMerged)
}

// TestPollFailsWhenResourceGone verifies the one exception: when the PR (or
// issue/repo) no longer exists, watching it can never succeed, so the session
// is failed and an error event is emitted.
func TestPollFailsWhenResourceGone(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, rec := newTestManagerN(t, fake)
	m.runAgentOverride = agentStub("Implemented the feature.", map[string]string{"feature.txt": "v1\n"})
	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "add a feature"})
	if err != nil {
		t.Fatal(err)
	}
	s = waitStatus(t, st, s.ID, session.StatusWatching)

	// The PR was deleted: PRInfo wraps hosting.ErrNotFound.
	fake.prInfoErr = fmt.Errorf("get PR #%d: %w: 404 Not Found", s.PRNumber, hosting.ErrNotFound)
	m.PollOnce()

	cur := waitStatus(t, st, s.ID, session.StatusError)
	if cur.Error == "" {
		t.Fatal("expected an error message recorded on the session")
	}
	if !slices.Contains(rec.types(), session.EventError) {
		t.Fatalf("expected an error event, got %v", rec.types())
	}
}

func TestRetryablePushExhaustsElapsedCapAndResumesOnLaterPoll(t *testing.T) {
	oldInitial, oldMax, oldElapsed := retryablePushInitialBackoff, retryablePushMaxBackoff, retryablePushMaxElapsed
	retryablePushInitialBackoff = 10 * time.Millisecond
	retryablePushMaxBackoff = 10 * time.Millisecond
	retryablePushMaxElapsed = 20 * time.Millisecond
	t.Cleanup(func() {
		retryablePushInitialBackoff = oldInitial
		retryablePushMaxBackoff = oldMax
		retryablePushMaxElapsed = oldElapsed
	})

	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	s := startSession(t, m, st)
	rejectPushesWithMessageForAttempts(t, fake.bare, "fatal: unable to access 'https://github.com/owner/repo.git/': Could not resolve host: github.com", 2)

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	fake.feedback = []session.Feedback{
		{Kind: session.KindComment, Author: "alice", Body: "please add CI", CreatedAt: time.Now().UTC().Add(time.Second)},
	}
	var calls atomic.Int32
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		calls.Add(1)
		if err := os.WriteFile(filepath.Join(workdir, "ci.txt"), []byte("v1\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-1", Result: "Updated."}, nil
	}

	// First poll: the agent runs, the push keeps failing past the elapsed cap,
	// and PollOnce returns with the delivery still persisted — instead of
	// blocking the poll loop until the push succeeds.
	pollAndWait(t, m)
	cur, ok, err := st.Get(s.ID)
	if err != nil || !ok {
		t.Fatalf("get session: ok=%v err=%v", ok, err)
	}
	if cur.Status != session.StatusWorking || cur.PendingDelivery == nil || !cur.PendingDelivery.Push {
		t.Fatalf("push exhaustion should leave the delivery pending, got status %q pending %+v", cur.Status, cur.PendingDelivery)
	}

	// Later polls retry only the delivery until the push goes through.
	cur = pollUntilStatus(t, m, st, s.ID, session.StatusWatching)
	if calls.Load() != 1 {
		t.Fatalf("agent should not rerun for deferred push delivery, ran %d times", calls.Load())
	}
	if len(fake.posted) != 1 || !strings.Contains(fake.posted[0], "Updated.") {
		t.Fatalf("reply not posted after deferred delivery: %v", fake.posted)
	}
}

// TestNonRetryablePushErrorOnRetryAttemptAlsoAdvancesCursor: the give-up path
// for a rejected PR reply applies whichever attempt the rejection lands on.
// Here the first delivery attempt exhausts its retry budget on a transient
// failure, leaving the delivery persisted, and the poll loop's retry is the one
// the remote rejects outright — it must end the same way as a rejection on the
// first attempt (back to watching, cursors advanced, notified), not in the
// error state.
func TestNonRetryablePushErrorOnRetryAttemptAlsoAdvancesCursor(t *testing.T) {
	oldInitial, oldMax, oldElapsed := retryablePushInitialBackoff, retryablePushMaxBackoff, retryablePushMaxElapsed
	retryablePushInitialBackoff = 10 * time.Millisecond
	retryablePushMaxBackoff = 10 * time.Millisecond
	retryablePushMaxElapsed = 20 * time.Millisecond
	t.Cleanup(func() {
		retryablePushInitialBackoff = oldInitial
		retryablePushMaxBackoff = oldMax
		retryablePushMaxElapsed = oldElapsed
	})

	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st, rec := newTestManagerN(t, fake)
	m.cfg.MaxConsecutiveErrors = 1
	s := startSession(t, m, st)
	rejectPushesWithMessage(t, fake.bare, "fatal: unable to access 'https://github.com/owner/repo.git/': Could not resolve host: github.com")

	fake.state = hosting.PROpen
	fake.headSHA = s.LastHeadSHA
	commentAt := time.Now().UTC().Add(time.Second)
	fake.feedback = []session.Feedback{
		{Kind: session.KindComment, Author: "alice", Body: "please add CI", CreatedAt: commentAt},
	}
	var calls atomic.Int32
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		calls.Add(1)
		if err := os.WriteFile(filepath.Join(workdir, "ci.txt"), []byte("v1\n"), 0o644); err != nil {
			return nil, err
		}
		return &agent.Result{SessionID: "cs-1", Result: "Updated."}, nil
	}

	// First attempt: transient failures past the elapsed cap leave the
	// delivery pending, with the head the turn was based on recorded on it.
	pollAndWait(t, m)
	cur, ok, err := st.Get(s.ID)
	if err != nil || !ok {
		t.Fatalf("get session: ok=%v err=%v", ok, err)
	}
	if cur.Status != session.StatusWorking || cur.PendingDelivery == nil || !cur.PendingDelivery.Push {
		t.Fatalf("push exhaustion should leave the delivery pending, got status %q pending %+v", cur.Status, cur.PendingDelivery)
	}
	if cur.PendingDelivery.BaseHeadSHA != s.LastHeadSHA {
		t.Fatalf("pending reply should record the head it was based on: got %q, want %q", cur.PendingDelivery.BaseHeadSHA, s.LastHeadSHA)
	}

	// The branch moved under us: the retry is rejected as non-fast-forward.
	rejectPushesWithMessage(t, fake.bare, "! [rejected]        codey/x -> codey/x (fetch first)")
	cur = pollUntilStatus(t, m, st, s.ID, session.StatusWatching)

	if calls.Load() != 1 {
		t.Fatalf("agent should not rerun for a deferred delivery, ran %d times", calls.Load())
	}
	if cur.PendingDelivery != nil || cur.ConsecutiveErrors != 0 {
		t.Fatalf("rejected delivery should be dropped, not counted as a failure: %+v", cur)
	}
	if !cur.LastCheckedAt.After(commentAt) {
		t.Fatal("comment cursor should advance past the handled feedback")
	}
	if cur.LastHeadSHA != s.LastHeadSHA {
		t.Fatalf("head cursor = %s, want the head the turn was based on %s", cur.LastHeadSHA, s.LastHeadSHA)
	}
	if !strings.Contains(cur.Error, "fetch first") {
		t.Fatalf("session error should retain the push failure, got %q", cur.Error)
	}
	if len(fake.posted) != 0 {
		t.Fatalf("a dropped reply must not be posted: %v", fake.posted)
	}
	if !slices.Contains(rec.types(), session.EventError) {
		t.Fatalf("expected an error notification event, got %v", rec.types())
	}
}
