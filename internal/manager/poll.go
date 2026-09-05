package manager

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/gitops"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
	"github.com/pliu/codey/internal/textutil"
)

// reviewCommentBatchWindow is how long codey waits after the newest inline
// review comment before working on a PR, so a burst of inline comments is
// addressed in a single run instead of one run per comment. Whenever there are
// unprocessed inline comments, the run waits out this window even if regular
// comments or commits are also pending — they're swept up with the batch.
// PRs with no pending inline comments are unaffected. See checkSession.
const reviewCommentBatchWindow = 15 * time.Minute

var retryablePushInitialBackoff = time.Second
var retryablePushMaxBackoff = time.Minute

const branchCleanupMaxAttempts = 3

// retryablePushMaxElapsed caps how long one delivery attempt keeps retrying a
// push in-process. When it runs out the error is returned to the caller, which
// leaves the pending delivery persisted and retries it on a later poll tick —
// so a long outage (or a rejection misclassified as retryable) never wedges
// the poll loop or pins a concurrency slot indefinitely.
var retryablePushMaxElapsed = 15 * time.Minute

// failPoll marks a watched session as failed and notifies. It is used only for
// terminal poll failures — the PR, issue, or repository no longer exists — so
// there is nothing left to watch. Every other poll failure is treated as
// transient and retried (see PollOnce), so a network outage or a GitHub blip
// never lands a just-waiting session in the error state.
func (m *Manager) failPoll(s session.Session, err error) {
	msg := gitops.RedactToken(err.Error())
	updated, _ := m.updateUnlessTerminal(s.ID, func(x *session.Session) {
		x.Status = session.StatusError
		x.Error = msg
	})
	if !updated {
		return
	}
	m.emit(context.Background(), s, session.EventError,
		fmt.Sprintf("Session failed: %s/%s #%d", s.Owner, s.Repo, sessionRef(s)), msg)
}

// PollOnce checks every watched session for merge/close, new comments, and
// new commits. Overlapping ticks are skipped.
func (m *Manager) PollOnce() {
	if !m.polling.CompareAndSwap(false, true) {
		return
	}
	defer m.polling.Store(false)

	ctx := context.Background()

	// Discover newly-labeled issues and spin up sessions for them.
	m.pollIssues(ctx)
	// Discover explicit top-level PR review trigger comments.
	m.pollReviewTriggers(ctx)

	sessions, err := m.store.List()
	if err != nil {
		log.Printf("poll: list sessions: %v", err)
		return
	}
	for _, s := range sessions {
		// Branch deletion is a durable terminal cleanup, independent of agent
		// work. Retry it after provider failures and across server restarts.
		if s.BranchCleanupPending {
			prov, err := m.provider(s)
			if err != nil {
				m.recordBranchCleanupFailure(s, err)
			} else {
				m.retryBranchCleanup(ctx, prov, s)
			}
			continue
		}
		action := nextSessionAction(s)
		if s.Status == session.StatusWorking {
			switch action {
			case actionResumeAgent:
				m.startPendingAgentRun(s.ID)
			case actionDeliver:
				m.startPendingDelivery(s.ID)
			case actionRunReview:
				m.startReview(s.ID)
			case actionRunInitial:
				// Freshly created, recovered after a restart, or deferred by
				// a full slot / usage-limit pause. The gate makes this a no-op
				// until the session can run.
				m.startInitial(s.ID)
			}
			continue
		}
		if s.Status != session.StatusWatching {
			continue
		}
		// Don't poll the host for sessions whose agent is paused on a usage
		// limit; the work is rediscovered (cursors don't advance) once the
		// pause lifts.
		if _, paused := m.gateFor(m.agentName(s)).paused(); paused {
			continue
		}
		// A session watches its PR once one exists; before that, an
		// issue-driven session watches the issue for answers.
		var checkErr error
		switch action {
		case actionWatchPR:
			checkErr = m.checkSession(ctx, s)
		case actionWatchIssue:
			checkErr = m.checkIssue(ctx, s)
		default:
			continue
		}
		if checkErr != nil {
			if errors.Is(checkErr, hosting.ErrNotFound) {
				// The PR, issue, or repo is gone; watching it can never succeed,
				// so fail the session and surface it.
				log.Printf("session %s: poll error, no longer exists: %v", s.ID, checkErr)
				m.failPoll(s, checkErr)
				continue
			}
			// Any other failure (network outage, rate limit, transient 5xx) is
			// not the session's fault and is assumed to clear on its own: log and
			// retry on the next tick without flipping the session into error. The
			// PR is just waiting; cursors only advance on success, so nothing is
			// lost.
			log.Printf("session %s: poll error, will retry: %v", s.ID, checkErr)
		}
	}
}

func (m *Manager) checkSession(ctx context.Context, s session.Session) error {
	prov, err := m.provider(s)
	if err != nil {
		return err
	}
	state, headSHA, err := prov.PRInfo(ctx, s.Owner, s.Repo, s.PRNumber)
	if err != nil {
		return err
	}
	switch state {
	case hosting.PRMerged:
		log.Printf("session %s: PR %s/%s#%d merged, session done", s.ID, s.Owner, s.Repo, s.PRNumber)
		if m.finishPR(s, session.StatusMerged) {
			m.retryBranchCleanup(ctx, prov, s)
		}
		return nil
	case hosting.PRClosed:
		log.Printf("session %s: PR %s/%s#%d closed without merge, session done", s.ID, s.Owner, s.Repo, s.PRNumber)
		if s.IssueNumber != 0 {
			m.releaseIssue(ctx, prov, s, fmt.Sprintf(
				"codey's pull request (#%d) was closed without merging, so I've removed the `%s` label and won't take further action on this issue.",
				s.PRNumber, m.cfg.IssueLabel))
		}
		if m.finishPR(s, session.StatusClosed) {
			m.retryBranchCleanup(ctx, prov, s)
		}
		return nil
	}

	// New comments since the cursor. We identify our own comments solely by the
	// marker we stamp into every comment we post (not by author), so the
	// authenticated account can still be explicitly allowed. What survives that
	// is the batch this tick consumes: the cursor advances past all of it once a
	// work unit succeeds, so nothing here is fetched twice, and nothing is
	// skipped that the agent has not seen.
	all, err := prov.ListFeedbackSince(ctx, s.Owner, s.Repo, s.PRNumber, s.LastCheckedAt)
	if err != nil {
		return err
	}
	batch := withoutCodeyComments(all)
	allowed, ignored := feedbackFromAllowedUsers(batch, m.cfg.PRCommentUsers)
	if len(ignored) > 0 {
		log.Printf("session %s: PR %s/%s#%d ignoring %d feedback item(s) from user(s) outside PR_COMMENT_USERS: %s",
			s.ID, s.Owner, s.Repo, s.PRNumber, len(ignored), strings.Join(feedbackAuthors(ignored), ", "))
	}
	// PR review trigger comments ("/codey review" [agent]) are handled by
	// pollReviewTriggers as one-shot review sessions. The implement session must
	// not try to "address" them: they are dropped from the batch the agent is
	// prompted with, but stay in the batch the cursor advances past, so a
	// trigger among real comments is consumed without dropping the real ones.
	promptFeedback := withoutReviewTriggers(allowed, m.cfg.PRReviewTrigger)

	// New commits since the SHA cursor, excluding our own (self-trigger
	// guard: our pushes also move the head).
	var newCommits []session.Commit
	if headSHA != s.LastHeadSHA && s.LastHeadSHA != "" {
		commits, err := prov.CompareCommits(ctx, s.Owner, s.Repo, s.LastHeadSHA, headSHA)
		if err != nil {
			return err
		}
		for _, c := range commits {
			if c.Committer == gitops.CommitterName {
				continue
			}
			newCommits = append(newCommits, c)
		}
		if len(newCommits) == 0 {
			// Only our own commits (e.g. cursor update lost in a crash after
			// a push); silently advance the cursor.
			_, _ = m.updateUnlessTerminal(s.ID, func(x *session.Session) { x.LastHeadSHA = headSHA })
			s.LastHeadSHA = headSHA
		}
	}

	if len(promptFeedback) == 0 && len(newCommits) == 0 {
		if len(batch) > 0 {
			// Trigger-only or disallowed-author-only: no implement work, but
			// consume the comments so the next poll does not keep rediscovering
			// them. Safe because this branch has no actionable feedback.
			cursor := lastCheckedAfterFeedback(s.LastCheckedAt, batch)
			_, _ = m.updateUnlessTerminal(s.ID, func(x *session.Session) {
				x.LastCheckedAt = cursor
			})
		}
		return nil
	}

	// Batch inline review comments: hold while a burst is still arriving (see
	// reviewBatchWait). Cursors only advance on a completed work unit, so
	// returning here just defers — the same feedback is re-fetched on each poll
	// until the window passes. Merge/close is checked at the top of every poll
	// (before this hold), so closing the PR during the batch window ends the
	// session on the next tick without ever launching a work unit.
	if wait := reviewBatchWait(promptFeedback, time.Now()); wait > 0 {
		log.Printf("session %s: PR %s/%s#%d holding %s after newest inline comment to batch review feedback",
			s.ID, s.Owner, s.Repo, s.PRNumber, wait.Round(time.Second))
		return nil
	}

	// Launch the work unit in a goroutine through the agent gate: when no
	// concurrency slot is free or the agent is paused for a usage limit this
	// is a no-op and the same activity is rediscovered on a later poll
	// (cursors only advance on success). Running asynchronously keeps a long
	// agent turn from blocking the poll loop; the watching→working flip in
	// runWorkUnit and launch's inflight dedup keep a later tick from
	// double-processing the same activity while the unit runs.
	m.launch(s.ID, true, isWatching, func(string) {
		m.finishWatchTask(ctx, s, "work unit", "PR work unit failed",
			m.runWorkUnit(ctx, prov, s, promptFeedback, batch, newCommits, headSHA))
	})
	return nil
}

// isWatching is the launch ready filter for watch-driven tasks; the
// watching→working flip inside the task re-guards atomically.
func isWatching(s session.Session) bool { return s.Status == session.StatusWatching }

// finishWatchTask applies the poll loop's error policy to an asynchronous
// watch-driven task (a PR work unit or an issue answer turn): usage limits
// pause the agent so the activity retries after the refresh, a vanished
// PR/issue/repo fails the session, a timeout counts against
// MaxConsecutiveErrors like it does on every other kind of turn, and any other
// failure is logged and retried when a later poll rediscovers the same
// activity (cursors only advance on success). eventTitle heads the
// notification if a timeout is the one that exhausts the error budget.
func (m *Manager) finishWatchTask(ctx context.Context, s session.Session, kind, eventTitle string, err error) {
	if err == nil {
		return
	}
	if le := agent.AsLimit(err); le != nil {
		// Not a real failure: hold this agent and retry once it refreshes.
		m.pauseForLimit(le, s.ID, m.agentName(s))
		return
	}
	if errors.Is(err, hosting.ErrNotFound) {
		log.Printf("session %s: %s error, no longer exists: %v", s.ID, kind, err)
		m.failPoll(s, err)
		return
	}
	if errors.Is(err, errAgentTimeout) {
		// A timeout is counted the same on every attempt: the first turn of a
		// one-shot task and every continuation already go through failTask, so
		// the watch-driven first turn must too, or the error budget means one
		// thing here and another everywhere else. Counting it does not discard
		// the work: the checkpoint (when the turn had a conversation to save)
		// stays on the session, so the retry — automatic below the threshold,
		// a manual rerun at it — continues the conversation rather than
		// starting the turn over.
		m.failTask(ctx, s.ID, kind, eventTitle, err)
		return
	}
	log.Printf("session %s: %s error, will retry: %v", s.ID, kind, err)
}

// withoutReviewTriggers drops the top-level review-trigger comments from PR
// feedback, leaving what an agent should actually read: they ask for a review
// rather than say anything about the change, and pollReviewTriggers has already
// answered them with a one-shot review session of their own. trigger is
// PR_REVIEW_TRIGGER; when empty, "/codey review" is still stripped so bare
// review requests never reopen implement work.
func withoutReviewTriggers(feedback []session.Feedback, trigger string) []session.Feedback {
	trigger = strings.TrimSpace(trigger)
	if trigger == "" {
		trigger = "/codey review"
	}
	var out []session.Feedback
	for _, f := range feedback {
		if f.Kind == session.KindComment || f.Kind == "" {
			if _, matches := parseReviewTrigger(f.Body, trigger); matches {
				continue
			}
		}
		out = append(out, f)
	}
	return out
}

// feedbackAuthors returns each feedback author once, preserving first-seen
// spelling and order while treating GitHub logins case-insensitively.
func feedbackAuthors(feedback []session.Feedback) []string {
	authors := make([]string, 0, len(feedback))
	seen := make(map[string]struct{}, len(feedback))
	for _, f := range feedback {
		key := strings.ToLower(f.Author)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		authors = append(authors, f.Author)
	}
	return authors
}

// runWorkUnit reopens the session for new activity: re-clone the PR branch,
// resume the coding-agent conversation with the new comments and/or commits,
// push any resulting changes, and post the agent's reply on the PR.
// promptFeedback is what the agent sees; batch is everything fetched this tick,
// including the items filtered out of the prompt, and is what advances
// LastCheckedAt.
func (m *Manager) runWorkUnit(ctx context.Context, prov hosting.Provider, s session.Session, promptFeedback, batch []session.Feedback, newCommits []session.Commit, headSHA string) error {
	log.Printf("session %s: reopening for PR %s/%s#%d on agent %q (%d comment(s), %d external commit(s))",
		s.ID, s.Owner, s.Repo, s.PRNumber, m.agentName(s), len(promptFeedback), len(newCommits))
	updated, err := m.updateIfStatus(s.ID, session.StatusWatching, func(x *session.Session) { x.Status = session.StatusWorking })
	if err != nil || !updated {
		return err
	}
	// On failure, release the workspace and go back to watching; cursors only
	// advance on success, so the next poll retries the same activity.
	revert := func() {
		m.releaseWorkspace(s)
		_, _ = m.updateIfStatus(s.ID, session.StatusWorking, func(x *session.Session) { x.Status = session.StatusWatching })
	}

	if err := freshWorkspace(prov, s, s.Branch); err != nil {
		revert()
		return err
	}
	prompt := workPrompt(promptFeedback, newCommits, s.LastHeadSHA, headSHA)
	continuation := session.PendingAgentRun{
		Kind:           session.PendingAgentFeedback,
		OriginalPrompt: prompt,
		WatchDriven:    true,
		LastCheckedAt:  lastCheckedAfterFeedback(s.LastCheckedAt, batch),
		HeadSHA:        headSHA,
		Summary:        replySummary(promptFeedback, newCommits),
	}
	res, checkpointed, _, err := m.runCheckpointableAgentTurn(ctx, prov, s, "feedback", prompt, s.AgentSessionID, continuation)
	if err != nil {
		// A checkpointed turn keeps its cursor state in the continuation, to be
		// applied when it completes; reverting here would let the poller
		// rediscover the same feedback and work it twice.
		if checkpointed {
			return err
		}
		revert()
		return err
	}
	err = m.completeFeedbackTurn(ctx, prov, s, res, continuation)
	if err != nil {
		if cur, ok, _ := m.store.Get(s.ID); !ok || (cur.PendingDelivery == nil && cur.PendingAgentRun == nil) {
			revert()
		}
	}
	return err
}

func (m *Manager) completeFeedbackTurn(ctx context.Context, prov hosting.Provider, s session.Session, res *agent.Result, continuation session.PendingAgentRun) error {
	newLastHead := continuation.HeadSHA
	ahead, err := commitIfDirty(s.Workspace, "Address PR feedback", "origin/"+s.Branch)
	if err != nil {
		return err
	}
	if ahead > 0 {
		newLastHead, err = gitops.HeadSHA(s.Workspace)
		if err != nil {
			return err
		}
	}

	pending := session.PendingDelivery{
		Kind: session.PendingComment, Body: m.agentReplyBody(s, res.Result),
		LastCheckedAt: continuation.LastCheckedAt, LastHeadSHA: newLastHead,
		// The head the turn was based on, kept so that a push the remote
		// rejects outright can still advance the cursor to what it saw (see
		// deliverPending), on this attempt or a later one.
		HeadSHA: continuation.HeadSHA,
		Summary: continuation.Summary, Push: ahead > 0,
	}
	if err := m.savePendingDelivery(s.ID, res.SessionID, pending); err != nil {
		return err
	}
	s.PendingDelivery = &pending
	// On failure the workspace and pending payload stay intact: the next
	// attempt retries only push/comment delivery, never the coding agent.
	return m.deliverPending(ctx, prov, s)
}

func (m *Manager) pushWithRetry(ctx context.Context, prov hosting.Provider, s session.Session) error {
	backoff := retryablePushInitialBackoff
	deadline := time.Now().Add(retryablePushMaxElapsed)
	for {
		err := m.push(prov, s)
		if err == nil {
			return nil
		}
		if gitops.ClassifyPushError(err) == gitops.PushErrorNonRetryable {
			return err
		}
		if !time.Now().Add(backoff).Before(deadline) {
			return fmt.Errorf("push retries exhausted after %s: %w", retryablePushMaxElapsed, err)
		}
		log.Printf("session %s: retryable push error, retrying in %s: %v", s.ID, backoff, err)
		if backoff > 0 {
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		backoff = nextPushBackoff(backoff)
	}
}

func nextPushBackoff(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	next := d * 2
	if retryablePushMaxBackoff > 0 && next > retryablePushMaxBackoff {
		return retryablePushMaxBackoff
	}
	return next
}

// handleNonRetryablePushError gives up on a PR reply whose push the remote
// rejected outright: the reply is dropped, the cursors advance past the
// activity it answered (headSHA is the remote head that activity was seen at;
// an empty one, from a delivery persisted before it was recorded, leaves the
// head cursor alone), and the session goes back to watching. The rejection is
// surfaced on chat rather than retried, since repeating the same push cannot
// get past it. When the cause was someone else's push to the branch, this is
// reached only after rebasing onto their commits failed (see rebaseAndRepush);
// the next poll then sees their commits as new activity and reviews them in
// the usual way.
func (m *Manager) handleNonRetryablePushError(ctx context.Context, s session.Session, lastCheckedAt time.Time, headSHA string, pushErr error) error {
	msg := gitops.RedactToken(pushErr.Error())
	updated, err := m.updateIfStatus(s.ID, session.StatusWorking, func(x *session.Session) {
		x.Status = session.StatusWatching
		x.LastCheckedAt = lastCheckedAt
		if headSHA != "" {
			x.LastHeadSHA = headSHA
		}
		x.ConsecutiveErrors = 0
		x.Error = msg
		x.PendingAgentRun = nil
		x.PendingDelivery = nil
	})
	if err != nil {
		return err
	}
	m.releaseWorkspace(s)
	if !updated {
		return nil
	}
	m.emit(ctx, s, session.EventError,
		fmt.Sprintf("Push failed on %s/%s #%d", s.Owner, s.Repo, s.PRNumber),
		"Git rejected the push with a non-retryable error:\n\n"+textutil.Truncate(msg, 1500)+
			"\n\nThe reply for this activity was dropped and won't be retried automatically. If the branch moved because someone else pushed, codey tried to rebase onto their commits and could not (details above); it reviews their commits on its next poll. For an authorization or repository policy rejection, fix the cause and comment on the PR to retrigger codey.")
	log.Printf("session %s: non-retryable push rejected on PR %s/%s#%d; advanced cursors and waiting for new activity",
		s.ID, s.Owner, s.Repo, s.PRNumber)
	return nil
}

func lastCheckedAfterFeedback(current time.Time, feedback []session.Feedback) time.Time {
	if len(feedback) == 0 {
		return current
	}
	// Use the newest timestamp, not the last slice element: callers may pass
	// concatenated partitions (actionable + stripped triggers) that are not
	// time-ordered.
	newest := feedback[0].CreatedAt
	for _, f := range feedback[1:] {
		if f.CreatedAt.After(newest) {
			newest = f.CreatedAt
		}
	}
	return newest.Add(time.Second)
}

// reviewBatchWait returns how much longer a PR's pending feedback should be
// held before working on it, to batch a burst of inline review comments into a
// single run. It is the time left in reviewCommentBatchWindow measured from the
// newest inline (KindReviewComment) comment; a value <= 0 means proceed now.
// Feedback with no inline comments is never held, so regular comments and
// commits are unaffected — though any pending inline comment holds the whole
// batch, sweeping them up once the window elapses.
func reviewBatchWait(feedback []session.Feedback, now time.Time) time.Duration {
	var newest time.Time
	for _, f := range feedback {
		if f.Kind == session.KindReviewComment && f.CreatedAt.After(newest) {
			newest = f.CreatedAt
		}
	}
	if newest.IsZero() {
		return 0
	}
	return reviewCommentBatchWindow - now.Sub(newest)
}

// replySummary describes, for a notification, what a work unit handled.
func replySummary(feedback []session.Feedback, commits []session.Commit) string {
	var parts []string
	if n := len(feedback); n > 0 {
		parts = append(parts, fmt.Sprintf("addressed %d comment(s)", n))
	}
	if n := len(commits); n > 0 {
		parts = append(parts, fmt.Sprintf("reviewed %d new commit(s)", n))
	}
	if len(parts) == 0 {
		return "Posted a reply."
	}
	s := strings.Join(parts, " and ")
	return strings.ToUpper(s[:1]) + s[1:] + "."
}
