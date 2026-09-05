package manager

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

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

func TestCloseCancelsBeforeRemovingWorkspace(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	started, canceled, release := make(chan string, 1), make(chan struct{}), make(chan struct{})
	defer close(release)
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		path := filepath.Join(workdir, "partial.txt")
		if err := os.WriteFile(path, []byte("partial"), 0644); err != nil {
			return nil, err
		}
		started <- path
		<-ctx.Done()
		close(canceled)
		<-release
		return &agent.Result{SessionID: "interrupted"}, ctx.Err()
	}
	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "work"})
	if err != nil {
		t.Fatal(err)
	}
	path := <-started
	if err := m.CloseSession(s.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("close did not cancel agent")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("workspace removed before agent exited: %v", err)
	}
	cur, _, _ := st.Get(s.ID)
	if cur.Status != session.StatusClosed {
		t.Fatalf("status=%s", cur.Status)
	}
	// Release the worker without closing the channel twice on the normal path.
	release <- struct{}{}
	waitIdle(t, m)
	if _, err := os.Stat(s.Workspace); !os.IsNotExist(err) {
		t.Fatalf("workspace survived close: %v", err)
	}
	if fake.createPRAttempts != 0 {
		t.Fatal("closed task opened a PR")
	}
}

func TestShutdownCheckpointsAndWaitsForAgent(t *testing.T) {
	fake := &fakeProvider{bare: seedOrigin(t, t.TempDir())}
	m, st := newTestManager(t, fake)
	started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(release)
	m.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		if err := os.WriteFile(filepath.Join(workdir, "partial.txt"), []byte("partial"), 0644); err != nil {
			return nil, err
		}
		close(started)
		<-ctx.Done()
		close(canceled)
		<-release
		return &agent.Result{SessionID: "shutdown-conversation"}, ctx.Err()
	}
	s, err := m.CreateSession(CreateParams{RepoURL: "owner/repo", Prompt: "work"})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		done <- m.Shutdown(ctx)
	}()
	<-canceled
	select {
	case err := <-done:
		t.Fatalf("shutdown returned before worker: %v", err)
	default:
	}
	release <- struct{}{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	cur, _, _ := st.Get(s.ID)
	if cur.Status != session.StatusWorking || cur.PendingAgentRun == nil || cur.PendingAgentRun.AgentSessionID != "shutdown-conversation" || cur.ConsecutiveErrors != 0 {
		t.Fatalf("shutdown lost checkpoint: %+v", cur)
	}
	if _, err := os.Stat(filepath.Join(cur.Workspace, "partial.txt")); err != nil {
		t.Fatal(err)
	}
	ran := false
	m.launch(s.ID, actionResumeAgent, func(context.Context, session.Session) { ran = true })
	waitIdle(t, m)
	if ran {
		t.Fatal("shutdown manager admitted new work")
	}
	recovered := New(context.Background(), st, m.registry, m.agents, m.notifier, m.cfg)
	recovered.runAgentOverride = func(ctx context.Context, workdir, prompt, resume string) (*agent.Result, error) {
		if resume != "shutdown-conversation" {
			return nil, fmt.Errorf("wrong resume id %q", resume)
		}
		return &agent.Result{SessionID: resume, Result: "Finished preserved work"}, nil
	}
	if err := recovered.RecoverOnStartup(); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, st, s.ID, session.StatusWatching)
	waitIdle(t, recovered)
}

func TestTaskAdmissionChecksExpectedAction(t *testing.T) {
	fake := &fakeProvider{}
	m, st := newTestManager(t, fake)
	for _, action := range []sessionAction{actionRunInitial, actionRunReview, actionResumeAgent, actionDeliver, actionWatchPR, actionWatchIssue} {
		s := session.Session{ID: action.String(), Status: session.StatusClosed, Mode: session.ModeReview, PRNumber: 1, PendingAgentRun: &session.PendingAgentRun{}, PendingDelivery: &session.PendingDelivery{}}
		if err := st.Put(s); err != nil {
			t.Fatal(err)
		}
		m.launch(s.ID, action, func(context.Context, session.Session) { t.Error("admitted terminal session") })
	}
	waitIdle(t, m)
	s := session.Session{ID: "delivery", Status: session.StatusWorking, Mode: session.ModeReview, PRNumber: 1, PendingDelivery: &session.PendingDelivery{Kind: session.PendingReview}}
	if err := st.Put(s); err != nil {
		t.Fatal(err)
	}
	m.launch(s.ID, actionRunReview, func(context.Context, session.Session) { t.Error("reran review while delivery pending") })
	waitIdle(t, m)
	called := false
	m.launch(s.ID, actionDeliver, func(context.Context, session.Session) { called = true })
	waitIdle(t, m)
	if !called {
		t.Fatal("expected delivery was not admitted")
	}
}
