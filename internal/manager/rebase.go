package manager

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/gitops"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
)

// This file is what happens when a PR reply's push is rejected because the
// branch moved: someone pushed to codey's branch while its agent was working.
// Repeating the push cannot get past that, but rebasing onto their commits can,
// and when the rebase conflicts the agent that made the change is the one
// party that knows what it meant — so the conflict goes back to its
// conversation. Only when that fails does the delivery fall back to the
// give-up path (handleNonRetryablePushError).
//
// The conflict turn is not run inline by the delivery that needs it. A
// delivery may be running ungated (a retry from the poll loop), and an agent
// turn must not: it has to take a concurrency slot for its agent, wait out a
// usage-limit pause, count against the error budget if it times out, and
// survive a restart. All of that is what a PendingAgentRun gets, so the
// conflict is checkpointed as one — the workspace left mid-rebase, the
// delivery left pending — and the poll loop launches it like any other
// resumable turn. completeRebaseTurn is where it lands when the agent is done.

// maxRebaseRounds bounds how many times one delivery rebases and pushes again
// when the branch keeps moving. Each round is a fetch, a rebase, and a push,
// plus agent turns if the rebase conflicts; a branch that moves that often is
// contended enough that giving up and reviewing the incoming commits is the
// better response.
const maxRebaseRounds = 2

// maxConflictTurns bounds how many agent turns one rebase gets to resolve its
// conflicts. A rebase stops once per conflicting commit, and codey normally
// has exactly one commit to replay (commitIfDirty squashes a turn's work into
// it), so a rebase that keeps stopping — or a resolution that keeps leaving
// markers behind — is one the agent is not resolving.
const maxConflictTurns = 3

// errRebaseAwaitingAgent is how the rebase reports that it stopped on
// conflicts it has handed to the agent: the delivery is neither done nor
// failed, and its caller must leave the workspace and the pending state
// exactly as they are.
var errRebaseAwaitingAgent = errors.New("rebase conflicts handed to the agent")

// nonFastForwardRejection describes the rejection a rebase was answering when
// the original git message is no longer at hand (the rebase turn runs in a
// later task than the push).
const nonFastForwardRejection = "push of the reply was rejected because the branch moved (non-fast-forward)"

// rebaseFailure is a non-fast-forward rejection that rebasing did not get
// past. It is what the delivery gives up on: its message carries the rejection
// and why the rebase failed, which is what the notification reports.
type rebaseFailure struct {
	rejection string
	reason    string
}

func (e *rebaseFailure) Error() string {
	return fmt.Sprintf("%s; rebasing onto the updated branch failed: %s", e.rejection, e.reason)
}

// isNonRetryablePush reports a push failure that repeating cannot fix: a
// rejection the classifier recognizes, or a non-fast-forward that rebasing
// could not resolve.
func isNonRetryablePush(err error) bool {
	var rf *rebaseFailure
	return errors.As(err, &rf) || gitops.ClassifyPushError(err) == gitops.PushErrorNonRetryable
}

// rebaseAndRepush responds to pushErr, a non-fast-forward rejection of the
// pending reply's push: it rebases the workspace onto the updated remote
// branch and pushes again, as often as the branch keeps moving up to
// maxRebaseRounds. It returns nil once the push lands; errRebaseAwaitingAgent
// when the rebase conflicted and the agent has been scheduled to resolve it; a
// *rebaseFailure when the delivery should give up; and any other error (a
// fetch that failed, a push whose retries ran out) for the caller to treat as
// retryable, which leaves the delivery persisted for a later attempt from the
// same workspace.
func (m *Manager) rebaseAndRepush(ctx context.Context, prov hosting.Provider, s session.Session, pending *session.PendingDelivery, pushErr error) error {
	rejection := gitops.RedactToken(pushErr.Error())
	log.Printf("session %s: push to %s rejected as non-fast-forward; rebasing onto the updated branch", s.ID, s.Branch)
	for {
		if pending.RebaseRounds >= maxRebaseRounds {
			return m.giveUpRebase(ctx, s, rejection, fmt.Sprintf("the branch moved again after %d rebase round(s)", pending.RebaseRounds))
		}
		if err := m.fetch(ctx, prov, s); err != nil {
			return err
		}
		// The round is spent once the rebase starts, and persisted first so a
		// crash loop cannot rebase forever.
		pending.RebaseRounds++
		pending.ConflictTurns = 0
		if err := m.saveRebaseState(s.ID, pending, nil); err != nil {
			return err
		}
		conflicted, err := gitops.Rebase(ctx, s.Workspace, "origin/"+s.Branch)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return m.giveUpRebase(ctx, s, rejection, "git rebase failed: "+gitops.RedactToken(err.Error()))
		}
		if conflicted {
			if pending.ConflictTurns >= maxConflictTurns {
				return m.giveUpRebase(ctx, s, rejection, conflictBudgetSpent(pending))
			}
			return m.scheduleConflictTurn(ctx, s, pending)
		}
		if err := m.finishRebase(ctx, s, pending); err != nil {
			return err
		}
		pushErr = m.pushWithRetry(ctx, prov, s)
		if pushErr == nil {
			log.Printf("session %s: pushed %s after rebasing onto the updated branch (round %d)", s.ID, s.Branch, pending.RebaseRounds)
			return nil
		}
		if !gitops.IsNonFastForward(pushErr) {
			return pushErr
		}
		rejection = gitops.RedactToken(pushErr.Error())
		log.Printf("session %s: branch %s moved again during rebase round %d", s.ID, s.Branch, pending.RebaseRounds)
	}
}

// fetch refreshes the remote URL (the agent turn strips the token from it)
// and updates origin's refs.
func (m *Manager) fetch(ctx context.Context, prov hosting.Provider, s session.Session) error {
	if err := gitops.SetRemote(ctx, s.Workspace, prov.CloneURL(s.Owner, s.Repo)); err != nil {
		return err
	}
	return gitops.Fetch(ctx, s.Workspace)
}

// giveUpRebase abandons a rebase that cannot be completed, restoring the
// workspace if it was left mid-rebase, and returns the failure the delivery
// gives up with.
func (m *Manager) giveUpRebase(ctx context.Context, s session.Session, rejection, reason string) error {
	if gitops.MergeInProgress(ctx, s.Workspace) {
		if err := gitops.AbortMerge(ctx, s.Workspace); err != nil {
			log.Printf("session %s: abort merge: %v", s.ID, err)
		}
	}
	if gitops.RebaseInProgress(ctx, s.Workspace) {
		if err := gitops.AbortRebase(ctx, s.Workspace); err != nil {
			log.Printf("session %s: abort rebase: %v", s.ID, err)
		}
	}
	return &rebaseFailure{rejection: rejection, reason: reason}
}

// giveUpRebaseTurn ends a pending rebase turn that cannot run — its
// mid-rebase workspace is gone, and a fresh run cannot stand in for it — by
// giving the delivery up the way a failed rebase does.
func (m *Manager) giveUpRebaseTurn(ctx context.Context, s session.Session, reason string) {
	if s.PendingDelivery == nil {
		return
	}
	err := m.handleNonRetryablePushError(ctx, s, *s.PendingDelivery,
		m.giveUpRebase(ctx, s, nonFastForwardRejection, reason))
	if err != nil {
		log.Printf("session %s: give up rebase turn: %v", s.ID, err)
	}
}

func conflictBudgetSpent(pending *session.PendingDelivery) string {
	return fmt.Sprintf("still conflicted after %d resolution turn(s)", pending.ConflictTurns)
}

// scheduleConflictTurn checkpoints a rebase that stopped on conflicts as a
// pending agent run for the session's own conversation, and reports
// errRebaseAwaitingAgent. The workspace stays mid-rebase and the delivery
// stays pending; the poll loop launches the turn through the agent gate and
// completeRebaseTurn picks up from its output. Callers check the turn budget
// before reaching for another turn.
func (m *Manager) scheduleConflictTurn(ctx context.Context, s session.Session, pending *session.PendingDelivery) error {
	files, err := gitops.ConflictedFiles(ctx, s.Workspace)
	if err != nil {
		return err
	}
	pending.ConflictTurns++
	again := pending.ConflictTurns > 1
	prompt := rebaseConflictPrompt(s, files, again)
	if pending.MergeHeadSHA != "" {
		prompt = leaseConflictPrompt(s, files, again)
	}
	err = m.saveRebaseState(s.ID, pending, func(x *session.Session) {
		x.PendingAgentRun = &session.PendingAgentRun{
			Kind:                   session.PendingAgentRebase,
			AgentSessionID:         x.AgentSessionID,
			PreviousAgentSessionID: x.AgentSessionID,
			OriginalPrompt:         prompt,
			WatchDriven:            true,
			NotStarted:             true,
		}
	})
	if err != nil {
		return err
	}
	log.Printf("session %s: rebase conflicts in %s; scheduled resolution turn %d/%d for agent %q",
		s.ID, strings.Join(files, ", "), pending.ConflictTurns, maxConflictTurns, m.agentName(s))
	return errRebaseAwaitingAgent
}

// completeRebaseTurn finalizes a conflict-resolution turn the agent finished:
// it continues the rebase with what the agent left in the working tree,
// schedules another turn if the rebase stops again (or the agent left markers
// behind), and otherwise pushes and delivers the reply. Give-ups end the
// delivery here, through the same path a rejected push takes, rather than
// propagating: the caller would treat an error as a transient finalization
// failure to retry.
func (m *Manager) completeRebaseTurn(ctx context.Context, prov hosting.Provider, s session.Session, res *agent.Result) error {
	pd := s.PendingDelivery
	if pd == nil {
		return fmt.Errorf("session %s: rebase turn has no pending delivery to complete", s.ID)
	}
	giveUp := func(reason string) error {
		return m.handleNonRetryablePushError(ctx, s, *pd, m.giveUpRebase(ctx, s, nonFastForwardRejection, reason))
	}
	if pd.MergeHeadSHA != "" {
		pd.Body = withIntegrationNote(pd.Body, res.Result)
	} else {
		pd.Body = withRebaseNote(pd.Body, res.Result)
	}
	if gitops.RebaseInProgress(ctx, s.Workspace) || gitops.MergeInProgress(ctx, s.Workspace) {
		stillConflicted, err := m.continueRebase(ctx, s)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return giveUp(err.Error())
		}
		if stillConflicted {
			if pd.ConflictTurns >= maxConflictTurns {
				return giveUp(conflictBudgetSpent(pd))
			}
			if err := m.scheduleConflictTurn(ctx, s, pd); !errors.Is(err, errRebaseAwaitingAgent) {
				return err
			}
			return nil
		}
	}
	if err := m.finishRebase(ctx, s, pd); err != nil {
		return err
	}
	s.PendingAgentRun = nil
	return m.deliverPending(ctx, prov, s)
}

// continueRebase resumes a rebase the agent was asked to resolve. It reports
// stillConflicted when the agent left markers in place (git would commit them
// as they are) or the rebase stops on a later commit; err is a failure of the
// rebase itself.
func (m *Manager) continueRebase(ctx context.Context, s session.Session) (stillConflicted bool, err error) {
	conflicted, err := gitops.ConflictedFiles(ctx, s.Workspace)
	if err != nil {
		return false, fmt.Errorf("list conflicts: %w", err)
	}
	unresolved, err := gitops.FilesWithConflictMarkers(s.Workspace, conflicted)
	if err != nil {
		return false, fmt.Errorf("check resolution: %w", err)
	}
	if len(unresolved) > 0 {
		log.Printf("session %s: agent left conflict markers in %s", s.ID, strings.Join(unresolved, ", "))
		return true, nil
	}
	if gitops.MergeInProgress(ctx, s.Workspace) {
		return false, gitops.ContinueMerge(ctx, s.Workspace)
	}
	stillConflicted, err = gitops.ContinueRebase(ctx, s.Workspace)
	if err != nil {
		return false, fmt.Errorf("continue rebase: %s", gitops.RedactToken(err.Error()))
	}
	return stillConflicted, nil
}

// finishRebase records a completed rebase on the delivery and clears the
// conflict turn, if any, in one update. It points the head cursor at the head
// the turn was based on rather than at the rebased commit: the commits the
// rebase went over were pushed by someone else and have not been reviewed,
// and leaving the cursor before them is what makes the next poll pick them up
// as new activity, the same as if they had arrived after codey's push. Codey's
// own rebased commit is filtered out of that by committer name. A delivery
// from before the base head was recorded falls back to the rebased head,
// forgoing that review.
func (m *Manager) finishRebase(ctx context.Context, s session.Session, pending *session.PendingDelivery) error {
	if pending.MergeHeadSHA != "" {
		incorporated, err := gitops.IsAncestor(ctx, s.Workspace, pending.MergeHeadSHA, "HEAD")
		if err != nil {
			return err
		}
		if !incorporated {
			return fmt.Errorf("concurrent remote commit %s has not been incorporated", pending.MergeHeadSHA)
		}
		pending.LeaseSHA = pending.MergeHeadSHA
		pending.MergeHeadSHA = ""
	}
	cursor := pending.BaseHeadSHA
	if cursor == "" {
		head, err := gitops.HeadSHA(ctx, s.Workspace)
		if err != nil {
			return err
		}
		cursor = head
	}
	pending.LastHeadSHA = cursor
	return m.saveRebaseState(s.ID, pending, func(x *session.Session) { x.PendingAgentRun = nil })
}

// saveRebaseState persists what a rebase changes about the pending delivery
// — the reply body, the head cursor, and the round and turn counters — plus
// whatever extra the step needs to record in the same write (the conflict
// turn it schedules, or the clearing of one). The session must still hold a
// pending delivery: a rebase state with nothing to attach to means the
// delivery ended under us.
func (m *Manager) saveRebaseState(id string, pending *session.PendingDelivery, extra func(*session.Session)) error {
	updated, err := m.updateUnlessTerminal(id, func(x *session.Session) {
		if x.PendingDelivery == nil {
			return
		}
		x.PendingDelivery.Body = pending.Body
		x.PendingDelivery.LastHeadSHA = pending.LastHeadSHA
		x.PendingDelivery.RebaseRounds = pending.RebaseRounds
		x.PendingDelivery.ConflictTurns = pending.ConflictTurns
		x.PendingDelivery.LeaseSHA = pending.LeaseSHA
		x.PendingDelivery.MergeHeadSHA = pending.MergeHeadSHA
		if extra != nil {
			extra(x)
		}
	})
	if err != nil {
		return err
	}
	if !updated {
		return fmt.Errorf("session %s no longer accepts the rebased delivery", id)
	}
	return nil
}

// rebaseNoteHeading opens the section of a reply that reports a rebase; each
// conflict turn's account is added under it.
const rebaseNoteHeading = "**Rebased** onto commits pushed to this branch in the meantime, resolving conflicts:"

// withRebaseNote appends the agent's account of a conflict resolution to a
// reply that has already been formatted for posting, ahead of the marker and
// footer agentReplyBody added, so the stamp stays at the end where the
// filters expect it. The heading is written once; further notes join it.
func withRebaseNote(body, note string) string {
	return withResolutionNote(body, note, rebaseNoteHeading)
}

func withResolutionNote(body, note, heading string) string {
	note = strings.TrimSpace(note)
	addition := heading
	if strings.Contains(body, heading) {
		if note == "" {
			return body
		}
		addition = note
	} else if note != "" {
		addition += "\n\n" + note
	}
	if i := strings.LastIndex(body, "\n\n"+commentMarker); i >= 0 {
		return body[:i] + "\n\n" + addition + body[i:]
	}
	return body + "\n\n" + addition
}
