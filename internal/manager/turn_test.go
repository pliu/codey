package manager

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/session"
)

func TestTaskFailurePolicies(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy failurePolicy
		err    error
		count  int
		status session.Status
		paused bool
	}{
		{"one shot failure", countFailures, errors.New("failure"), 1, session.StatusWorking, false},
		{"watch failure", retryWatchFailures, errors.New("failure"), 0, session.StatusWorking, false},
		{"completed watch finalization", retryFinalizationFailures, errors.New("delivery failed"), 0, session.StatusWorking, false},
		{"watch timeout", retryWatchFailures, errAgentTimeout, 1, session.StatusWorking, false},
		{"missing watched PR", retryWatchFailures, hosting.ErrNotFound, 0, session.StatusError, false},
		{"usage limit", countFailures, &agent.LimitError{Agent: "claude"}, 0, session.StatusWorking, true},
		{"cancellation", countFailures, context.Canceled, 0, session.StatusWorking, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, st := newTestManager(t, &fakeProvider{})
			m.cfg.LimitCooldown = time.Hour
			s := session.Session{ID: "s", Agent: "claude", Status: session.StatusWorking}
			if err := st.Put(s); err != nil {
				t.Fatal(err)
			}
			m.handleTaskError(context.Background(), s, tc.policy, "test", "failed", tc.err)
			cur, _, err := st.Get(s.ID)
			if err != nil {
				t.Fatal(err)
			}
			_, paused := m.sessionGate(s).paused()
			if cur.Status != tc.status || cur.ConsecutiveErrors != tc.count || paused != tc.paused {
				t.Fatalf("outcome=%+v paused=%v", cur, paused)
			}
		})
	}
}
