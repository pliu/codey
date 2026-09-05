package manager

import (
	"context"
	"testing"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/session"
	"github.com/pliu/codey/internal/store"
)

// initialSnapshotStore models a read taken before the initial task finished.
// The underlying store already holds the completed task's current state.
type initialSnapshotStore struct {
	store.Store
	snapshot session.Session
	staleGet bool
}

func (s *initialSnapshotStore) List() ([]session.Session, error) {
	return []session.Session{s.snapshot}, nil
}

func (s *initialSnapshotStore) Get(id string) (session.Session, bool, error) {
	if s.staleGet && id == s.snapshot.ID {
		s.staleGet = false
		return s.snapshot, true, nil
	}
	return s.Store.Get(id)
}

func TestStalePollDoesNotRepeatInitialTask(t *testing.T) {
	for _, staleGet := range []bool{false, true} {
		name := "poll_snapshot"
		if staleGet {
			name = "launch_snapshot"
		}
		t.Run(name, func(t *testing.T) {
			fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
			m, st := newTestManager(t, fake)
			s := startSession(t, m, st)
			stale := s
			stale.Status = session.StatusWorking
			stale.PRNumber = 0
			stale.AgentSessionID = ""
			m.store = &initialSnapshotStore{Store: st, snapshot: stale, staleGet: staleGet}
			m.cfg.MaxConsecutiveErrors = 1
			calls := 0
			m.runAgentOverride = func(context.Context, string, string, string) (*agent.Result, error) {
				calls++
				return &agent.Result{SessionID: "duplicate", Result: "Nothing to add"}, nil
			}

			pollAndWait(t, m)
			cur, ok, err := st.Get(s.ID)
			if err != nil || !ok {
				t.Fatalf("get session: ok=%v err=%v", ok, err)
			}
			if calls != 0 || cur.Status != session.StatusWatching {
				t.Fatalf("stale poll reran completed work: calls=%d status=%s error=%s", calls, cur.Status, cur.Error)
			}
			if cur.AgentSessionID != s.AgentSessionID || cur.PRNumber != s.PRNumber || cur.PendingDelivery != nil {
				t.Fatalf("stale poll changed completed session: %+v", cur)
			}
		})
	}
}
