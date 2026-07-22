package manager

import (
	"testing"

	"github.com/pliu/codey/internal/session"
)

func TestNextSessionAction(t *testing.T) {
	tests := []struct {
		name string
		s    session.Session
		want sessionAction
	}{
		{"new session", session.Session{}, actionRunInitial},
		{"agent continuation", session.Session{PendingAgentRun: &session.PendingAgentRun{}}, actionResumeAgent},
		{"delivery", session.Session{PendingDelivery: &session.PendingDelivery{}}, actionDeliver},
		{"review", session.Session{Mode: session.ModeReview, PRNumber: 1}, actionRunReview},
		{"legacy watching review", session.Session{Mode: session.ModeReview, Status: session.StatusWatching, PRNumber: 1}, actionWatchPR},
		{"pull request", session.Session{PRNumber: 1}, actionWatchPR},
		{"clarifying issue", session.Session{IssueNumber: 1, AgentSessionID: "conversation"}, actionWatchIssue},
		{"new issue", session.Session{IssueNumber: 1}, actionRunInitial},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := nextSessionAction(tt.s); got != tt.want {
				t.Fatalf("nextSessionAction() = %v, want %v", got, tt.want)
			}
		})
	}
}
