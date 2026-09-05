package manager

import (
	"fmt"

	"github.com/pliu/codey/internal/session"
)

// sessionAction is the next durable unit of work implied by a session's
// persisted progress. Status controls whether that action may run now; the
// action itself is shared by polling, startup recovery, and manual reruns.
type sessionAction uint8

const (
	actionRunInitial sessionAction = iota
	actionResumeAgent
	actionDeliver
	actionRunReview
	actionWatchPR
	actionWatchIssue
)

func (a sessionAction) String() string {
	switch a {
	case actionRunInitial:
		return "run initial task"
	case actionResumeAgent:
		return "resume interrupted agent run"
	case actionDeliver:
		return "resume pending delivery"
	case actionRunReview:
		return "run PR review"
	case actionWatchPR:
		return "watch pull request"
	case actionWatchIssue:
		return "watch issue"
	}
	return fmt.Sprintf("action(%d)", int(a))
}

// starter returns the task that carries out an action for a working session,
// or nil for the watch actions, which the poll loop drives itself. It is the
// one place that knows which task follows which persisted state; the poll
// loop, startup recovery, manual reruns and agent reassignment all go
// through it.
func (m *Manager) starter(action sessionAction) func(id string) {
	switch action {
	case actionResumeAgent:
		return m.startPendingAgentRun
	case actionDeliver:
		return m.startPendingDelivery
	case actionRunReview:
		return m.startReview
	case actionRunInitial:
		return m.startInitial
	}
	return nil
}

func nextSessionAction(s session.Session) sessionAction {
	switch {
	case s.PendingAgentRun != nil:
		return actionResumeAgent
	case s.PendingDelivery != nil:
		return actionDeliver
	case s.Mode == session.ModeReview && s.Status != session.StatusWatching:
		return actionRunReview
	case s.PRNumber != 0:
		return actionWatchPR
	case s.IssueNumber != 0 && s.AgentSessionID != "":
		return actionWatchIssue
	default:
		return actionRunInitial
	}
}

func (a sessionAction) ready(s session.Session) bool {
	want := session.StatusWorking
	if a == actionWatchPR || a == actionWatchIssue {
		want = session.StatusWatching
	}
	return s.Status == want && nextSessionAction(s) == a
}
