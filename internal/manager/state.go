package manager

import "github.com/pliu/codey/internal/session"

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
