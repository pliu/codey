package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/pliu/codey/internal/session"
)

func newTestStore(t *testing.T, path string) *SQLite {
	t.Helper()
	st, err := NewSQLite(path)
	if err != nil {
		t.Fatalf("NewSQLite: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestSQLiteCRUD(t *testing.T) {
	st := newTestStore(t, filepath.Join(t.TempDir(), "s.db"))

	if _, ok, err := st.Get("missing"); err != nil || ok {
		t.Fatalf("Get missing: ok=%v err=%v, want false, nil", ok, err)
	}

	now := time.Now().UTC()
	a := session.Session{ID: "a", Prompt: "first", Status: session.StatusWorking, CreatedAt: now}
	b := session.Session{ID: "b", Prompt: "second", Status: session.StatusWatching, CreatedAt: now.Add(time.Second)}
	for _, s := range []session.Session{b, a} { // insert out of order
		if err := st.Put(s); err != nil {
			t.Fatalf("Put %s: %v", s.ID, err)
		}
	}

	list, err := st.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 2 || list[0].ID != "a" || list[1].ID != "b" {
		t.Fatalf("List = %+v, want [a b] oldest first", list)
	}

	got, ok, err := st.Get("a")
	if err != nil || !ok {
		t.Fatalf("Get a: ok=%v err=%v", ok, err)
	}
	if got.Prompt != "first" || got.Status != session.StatusWorking {
		t.Fatalf("Get a = %+v", got)
	}

	// Put with the same ID must not overwrite; use Update for mutations.
	a.Prompt = "first-replaced"
	if err := st.Put(a); err == nil {
		t.Fatal("Put of existing id should error")
	}
	got, _, _ = st.Get("a")
	if got.Prompt != "first" {
		t.Fatalf("failed Put must leave row unchanged: prompt = %q", got.Prompt)
	}
}

func TestSQLiteUpdate(t *testing.T) {
	st := newTestStore(t, filepath.Join(t.TempDir(), "s.db"))

	s := session.Session{ID: "x", Status: session.StatusWorking, CreatedAt: time.Now().UTC()}
	if err := st.Put(s); err != nil {
		t.Fatal(err)
	}

	if err := st.Update("x", func(s *session.Session) {
		s.Status = session.StatusWatching
		s.PRNumber = 42
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	got, _, _ := st.Get("x")
	if got.Status != session.StatusWatching || got.PRNumber != 42 {
		t.Fatalf("after Update: %+v", got)
	}
	if got.UpdatedAt.IsZero() {
		t.Fatal("Update should stamp UpdatedAt")
	}

	if err := st.Update("nope", func(*session.Session) {}); err == nil {
		t.Fatal("Update of missing session should error")
	}
}

func TestSQLiteUpdateNoopSkipsWrite(t *testing.T) {
	st := newTestStore(t, filepath.Join(t.TempDir(), "s.db"))

	s := session.Session{ID: "x", Status: session.StatusWorking, CreatedAt: time.Now().UTC()}
	if err := st.Put(s); err != nil {
		t.Fatal(err)
	}
	if err := st.Update("x", func(s *session.Session) { s.PRNumber = 42 }); err != nil {
		t.Fatal(err)
	}
	before, _, _ := st.Get("x")

	// An fn that changes nothing (e.g. a guarded update whose check failed)
	// must not bump UpdatedAt.
	if err := st.Update("x", func(*session.Session) {}); err != nil {
		t.Fatalf("no-op Update: %v", err)
	}
	after, _, _ := st.Get("x")
	if !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("no-op Update bumped UpdatedAt: %v -> %v", before.UpdatedAt, after.UpdatedAt)
	}

	// Setting a field to its current value is also a no-op.
	if err := st.Update("x", func(s *session.Session) { s.PRNumber = 42 }); err != nil {
		t.Fatal(err)
	}
	after, _, _ = st.Get("x")
	if !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("idempotent Update bumped UpdatedAt: %v -> %v", before.UpdatedAt, after.UpdatedAt)
	}
}

func TestSQLiteAgentRuns(t *testing.T) {
	st := newTestStore(t, filepath.Join(t.TempDir(), "s.db"))
	started := time.Date(2026, 7, 18, 13, 30, 0, 123, time.UTC)
	runs := []session.AgentRun{
		{
			SessionID: "session-1", Kind: "initial", Agent: "codex",
			Prompt: "build it", Output: "done", AgentSessionID: "agent-1",
			CostUSD: 0.125, StartedAt: started, CompletedAt: started.Add(2 * time.Second),
		},
		{
			SessionID: "session-1", Kind: "feedback", Agent: "codex",
			Prompt: "fix it", Error: "agent failed: exit status 1",
			ResumeAgentSessionID: "agent-1", StartedAt: started.Add(time.Minute),
			CompletedAt: started.Add(time.Minute + time.Second),
		},
		{
			SessionID: "session-2", Kind: "review", Agent: "claude",
			Prompt: "review it", Output: "{}", StartedAt: started,
			CompletedAt: started.Add(time.Second),
		},
	}
	for _, run := range runs {
		if err := st.RecordAgentRun(run); err != nil {
			t.Fatalf("RecordAgentRun: %v", err)
		}
	}

	got, err := st.ListAgentRuns("session-1")
	if err != nil {
		t.Fatalf("ListAgentRuns: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("agent runs = %+v, want two", got)
	}
	if got[0].ID == 0 || got[1].ID <= got[0].ID {
		t.Fatalf("agent run IDs not ordered: %+v", got)
	}
	if got[0].Prompt != "build it" || got[0].Output != "done" || got[0].AgentSessionID != "agent-1" || got[0].CostUSD != 0.125 {
		t.Fatalf("successful agent run = %+v", got[0])
	}
	if got[1].Prompt != "fix it" || got[1].Error == "" || got[1].ResumeAgentSessionID != "agent-1" {
		t.Fatalf("failed agent run = %+v", got[1])
	}
	if !got[0].StartedAt.Equal(started) || !got[0].CompletedAt.Equal(started.Add(2*time.Second)) {
		t.Fatalf("agent run timestamps = %+v", got[0])
	}
	if got[0].DurationSeconds != 2 || got[1].DurationSeconds != 1 {
		t.Fatalf("agent run durations = %v, %v", got[0].DurationSeconds, got[1].DurationSeconds)
	}
}

func TestSQLitePersistsAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	st := newTestStore(t, path)
	if err := st.Put(session.Session{ID: "p", Prompt: "persist me", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st2 := newTestStore(t, path)
	got, ok, err := st2.Get("p")
	if err != nil || !ok {
		t.Fatalf("Get after reopen: ok=%v err=%v", ok, err)
	}
	if got.Prompt != "persist me" {
		t.Fatalf("after reopen: %+v", got)
	}
}

func TestSQLitePutDoesNotOverwriteByID(t *testing.T) {
	st := newTestStore(t, filepath.Join(t.TempDir(), "s.db"))
	now := time.Now().UTC()
	if err := st.Put(session.Session{
		ID: "same", Prompt: "original", Status: session.StatusWorking, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Put(session.Session{
		ID: "same", Prompt: "intruder", Status: session.StatusWatching, CreatedAt: now,
	}); err == nil {
		t.Fatal("second Put with the same id should fail")
	}
	got, ok, err := st.Get("same")
	if err != nil || !ok {
		t.Fatalf("Get: ok=%v err=%v", ok, err)
	}
	if got.Prompt != "original" || got.Status != session.StatusWorking {
		t.Fatalf("original row was overwritten: %+v", got)
	}
}

func TestSQLiteBackfillRunsOncePerSchemaVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	st := newTestStore(t, path)
	if err := st.Put(session.Session{
		ID: "legacy", Provider: "github", Owner: "owner", Repo: "repo",
		IssueNumber: 7, Status: session.StatusWorking, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	// GetByIssue reads the extracted columns, so nulling them makes a
	// backfill run (or its absence) observable across reopens.
	clearExtracted := func(st *SQLite) {
		t.Helper()
		if _, err := st.db.Exec(
			`UPDATE sessions SET provider = NULL, owner = NULL, repo = NULL, issue_number = NULL`); err != nil {
			t.Fatal(err)
		}
	}

	// Simulate a pre-backfill database: columns empty, no recorded version.
	clearExtracted(st)
	if _, err := st.db.Exec(`DELETE FROM meta WHERE key = ?`, schemaVersionKey); err != nil {
		t.Fatal(err)
	}
	st.Close()

	// Missing version: reopening backfills the columns and records the version.
	st2 := newTestStore(t, path)
	if got, ok, err := st2.GetByIssue("github", "owner", "repo", 7); err != nil || !ok || got.ID != "legacy" {
		t.Fatalf("GetByIssue after backfill: got=%+v ok=%v err=%v", got, ok, err)
	}
	if v, ok, err := st2.GetMeta(schemaVersionKey); err != nil || !ok || v != schemaVersion {
		t.Fatalf("schema version after migrate = %q ok=%v err=%v, want %q", v, ok, err, schemaVersion)
	}

	// Current version: reopening must skip the backfill (columns stay empty).
	clearExtracted(st2)
	st2.Close()
	st3 := newTestStore(t, path)
	if _, ok, err := st3.GetByIssue("github", "owner", "repo", 7); err != nil || ok {
		t.Fatalf("backfill ran despite current schema version: ok=%v err=%v", ok, err)
	}
}

func TestSQLiteIssueClaimIsUnique(t *testing.T) {
	st := newTestStore(t, filepath.Join(t.TempDir(), "s.db"))
	now := time.Now().UTC()
	first := session.Session{
		ID: "first", Provider: "github", Owner: "owner", Repo: "repo",
		IssueNumber: 42, Status: session.StatusWorking, CreatedAt: now,
	}
	if err := st.Put(first); err != nil {
		t.Fatal(err)
	}

	duplicate := first
	duplicate.ID = "duplicate"
	if err := st.Put(duplicate); err == nil {
		t.Fatal("a second session should not be able to claim the same issue")
	}

	got, ok, err := st.GetByIssue("github", "owner", "repo", 42)
	if err != nil || !ok {
		t.Fatalf("GetByIssue: ok=%v err=%v", ok, err)
	}
	if got.ID != first.ID {
		t.Fatalf("GetByIssue returned session %q, want %q", got.ID, first.ID)
	}

	// Issue numbers are repository-local, so the same number in another repo
	// remains a distinct claim.
	otherRepo := duplicate
	otherRepo.Repo = "other"
	if err := st.Put(otherRepo); err != nil {
		t.Fatalf("claim same issue number in another repo: %v", err)
	}
}

func TestSQLiteListOrdersSubSecondCreations(t *testing.T) {
	st := newTestStore(t, filepath.Join(t.TempDir(), "s.db"))
	base := time.Date(2026, 7, 18, 10, 0, 0, 0, time.UTC)
	// Under the old RFC3339Nano formatting the flat second ("…00Z") sorted
	// lexicographically after "…00.5Z"; the fixed-width format must not.
	for _, s := range []session.Session{
		{ID: "late", Status: session.StatusWorking, CreatedAt: base.Add(500 * time.Millisecond)},
		{ID: "early", Status: session.StatusWorking, CreatedAt: base},
	} {
		if err := st.Put(s); err != nil {
			t.Fatal(err)
		}
	}
	list, err := st.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != "early" || list[1].ID != "late" {
		t.Fatalf("List = [%s %s], want [early late]", list[0].ID, list[1].ID)
	}
}

func TestSQLiteMigrationNormalizesCreatedAt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	st := newTestStore(t, path)
	base := time.Date(2026, 7, 18, 10, 0, 0, 0, time.UTC)
	for _, s := range []session.Session{
		{ID: "late", Status: session.StatusWorking, CreatedAt: base.Add(500 * time.Millisecond)},
		{ID: "early", Status: session.StatusWorking, CreatedAt: base},
	} {
		if err := st.Put(s); err != nil {
			t.Fatal(err)
		}
	}
	// Rewrite the rows as a version-2 database stored them: trimmed
	// RFC3339Nano timestamps, which misorder within a second.
	for id, ts := range map[string]time.Time{
		"late":  base.Add(500 * time.Millisecond),
		"early": base,
	} {
		if _, err := st.db.Exec(`UPDATE sessions SET created_at = ? WHERE id = ?`,
			ts.Format(time.RFC3339Nano), id); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.PutMeta(schemaVersionKey, "2"); err != nil {
		t.Fatal(err)
	}
	st.Close()

	st2 := newTestStore(t, path)
	list, err := st2.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != "early" || list[1].ID != "late" {
		t.Fatalf("List after migration = [%s %s], want [early late]", list[0].ID, list[1].ID)
	}
	if v, _, err := st2.GetMeta(schemaVersionKey); err != nil || v != schemaVersion {
		t.Fatalf("schema version after migration = %q err=%v, want %q", v, err, schemaVersion)
	}
}
