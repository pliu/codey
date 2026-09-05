package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/manager"
	"github.com/pliu/codey/internal/session"
	"github.com/pliu/codey/internal/store"
)

// Covers the routes that don't kick off an agent run; the full create flow is
// exercised in the manager package tests.
func newTestServer(t *testing.T) (http.Handler, store.Store) {
	t.Helper()
	st, err := store.NewSQLite(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	agents, err := agent.NewRegistry("claude", agent.ClaudeCode{}, agent.Codex{}, agent.Grok{})
	if err != nil {
		t.Fatal(err)
	}
	m := manager.New(context.Background(), st, hosting.NewRegistry(hosting.NewGitHub("dummy")), agents, nil, manager.Config{
		WorkspaceDir: filepath.Join(t.TempDir(), "workspaces"), AgentTimeout: time.Minute, MaxConsecutiveErrors: 3,
	})
	return New(m, st), st
}

func do(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestHealthz(t *testing.T) {
	h, _ := newTestServer(t)
	if w := do(t, h, "GET", "/healthz", ""); w.Code != http.StatusOK {
		t.Fatalf("healthz = %d", w.Code)
	}
}

func TestCreateSessionValidation(t *testing.T) {
	h, _ := newTestServer(t)

	if w := do(t, h, "POST", "/api/sessions", "{not json"); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid JSON = %d", w.Code)
	}
	if w := do(t, h, "POST", "/api/sessions", `{"repo_url":"???","prompt":"x"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("bad repo url = %d", w.Code)
	}
	if w := do(t, h, "POST", "/api/sessions", `{"repo_url":"o/r","prompt":"  "}`); w.Code != http.StatusBadRequest {
		t.Fatalf("empty prompt = %d", w.Code)
	}
}

func TestCreateReviewSessionValidation(t *testing.T) {
	h, _ := newTestServer(t)

	if w := do(t, h, "POST", "/api/review-sessions", "{not json"); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid JSON = %d", w.Code)
	}
	if w := do(t, h, "POST", "/api/review-sessions", `{"repo_url":"???","pr_number":1}`); w.Code != http.StatusBadRequest {
		t.Fatalf("bad repo url = %d", w.Code)
	}
	if w := do(t, h, "POST", "/api/review-sessions", `{"repo_url":"o/r"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("missing pr_number = %d", w.Code)
	}
}

func TestCreateReviewHTTPStatus(t *testing.T) {
	tests := []struct {
		err  error
		want int
	}{
		{errors.New("pr_number is required"), http.StatusBadRequest},
		{fmt.Errorf("get PR #1: %w", hosting.ErrNotFound), http.StatusNotFound},
		{&manager.UpstreamError{Err: errors.New("github 502")}, http.StatusBadGateway},
	}
	for _, tt := range tests {
		if got := createReviewHTTPStatus(tt.err); got != tt.want {
			t.Fatalf("createReviewHTTPStatus(%v) = %d, want %d", tt.err, got, tt.want)
		}
	}
}

func TestGetAndListSessions(t *testing.T) {
	h, st := newTestServer(t)

	w := do(t, h, "GET", "/api/sessions", "")
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "null" && strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("empty list = %d %q", w.Code, w.Body.String())
	}

	if err := st.Put(session.Session{ID: "abc", Prompt: "p", Status: session.StatusWatching, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}

	w = do(t, h, "GET", "/api/sessions/abc", "")
	if w.Code != http.StatusOK {
		t.Fatalf("get = %d", w.Code)
	}
	var got session.Session
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.ID != "abc" {
		t.Fatalf("get body: %v %q", err, w.Body.String())
	}

	if w := do(t, h, "GET", "/api/sessions/missing", ""); w.Code != http.StatusNotFound {
		t.Fatalf("get missing = %d", w.Code)
	}
}

func TestSessionResponsesUseAgentRunsAndDerivedTotals(t *testing.T) {
	h, st := newTestServer(t)
	started := time.Date(2026, 7, 18, 13, 30, 0, 0, time.UTC)
	if err := st.Put(session.Session{
		ID: "runs", Owner: "owner", Repo: "repo", Prompt: "p",
		Status: session.StatusError, CreatedAt: started,
	}); err != nil {
		t.Fatal(err)
	}
	for _, run := range []session.AgentRun{
		{
			SessionID: "runs", Kind: "initial", Agent: "codex",
			Prompt: "first prompt", Output: "first output", CostUSD: 0.1,
			StartedAt: started, CompletedAt: started.Add(2 * time.Second),
		},
		{
			SessionID: "runs", Kind: "review", Agent: "codex",
			Prompt: "failed prompt", Error: "invalid output", CostUSD: 0.2,
			StartedAt: started.Add(time.Minute), CompletedAt: started.Add(time.Minute + 3*time.Second),
		},
	} {
		if err := st.RecordAgentRun(run); err != nil {
			t.Fatal(err)
		}
	}

	w := do(t, h, "GET", "/api/sessions/runs", "")
	if w.Code != http.StatusOK {
		t.Fatalf("get = %d: %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), `"interactions"`) {
		t.Fatalf("response still contains interactions: %s", w.Body.String())
	}
	var got session.Summary
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.AgentRunCount != 2 {
		t.Fatalf("run count = %d", got.AgentRunCount)
	}
	if strings.Contains(w.Body.String(), "first output") || strings.Contains(w.Body.String(), "agent_runs") {
		t.Fatal("summary returned run payloads")
	}
	pageResponse := do(t, h, "GET", "/api/sessions/runs/runs?limit=1", "")
	var page session.AgentRunPage
	if err := json.Unmarshal(pageResponse.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.AgentRuns) != 1 || page.AgentRuns[0].Output != "first output" || !page.HasMore {
		t.Fatalf("first page=%+v", page)
	}
	pageResponse = do(t, h, "GET", fmt.Sprintf("/api/sessions/runs/runs?limit=1&after_id=%d", page.NextAfterID), "")
	if err := json.Unmarshal(pageResponse.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.AgentRuns) != 1 || page.AgentRuns[0].Error != "invalid output" || page.HasMore {
		t.Fatalf("second page=%+v", page)
	}
	if math.Abs(got.TotalCostUSD-0.3) > 0.000001 || got.TotalTimeSeconds != 5 {
		t.Fatalf("derived totals = cost %.6f, time %.6f", got.TotalCostUSD, got.TotalTimeSeconds)
	}

	w = do(t, h, "GET", "/api/sessions", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"agent_run_count":2`) || strings.Contains(w.Body.String(), `"failed prompt"`) {
		t.Fatalf("list response = %d: %s", w.Code, w.Body.String())
	}
}

func TestDeleteSession(t *testing.T) {
	h, st := newTestServer(t)
	if err := st.Put(session.Session{ID: "del", Status: session.StatusWatching, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}

	if w := do(t, h, "DELETE", "/api/sessions/del", ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete = %d", w.Code)
	}
	s, _, err := st.Get("del")
	if err != nil || s.Status != session.StatusClosed {
		t.Fatalf("after delete: %+v, %v", s, err)
	}

	if w := do(t, h, "DELETE", "/api/sessions/nope", ""); w.Code != http.StatusNotFound {
		t.Fatalf("delete missing = %d", w.Code)
	}
}

func TestRerunSession(t *testing.T) {
	h, st := newTestServer(t)
	if err := st.Put(session.Session{
		ID: "e1", PRNumber: 3, Status: session.StatusError,
		ConsecutiveErrors: 3, Error: "boom", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	if w := do(t, h, "POST", "/api/sessions/e1/rerun", ""); w.Code != http.StatusAccepted {
		t.Fatalf("rerun = %d", w.Code)
	}
	s, _, err := st.Get("e1")
	if err != nil || s.Status != session.StatusWatching {
		t.Fatalf("after rerun: status=%q err=%v", s.Status, err)
	}

	// No longer in error → 409; same for an unknown session.
	if w := do(t, h, "POST", "/api/sessions/e1/rerun", ""); w.Code != http.StatusConflict {
		t.Fatalf("second rerun = %d, want 409", w.Code)
	}
	if w := do(t, h, "POST", "/api/sessions/missing/rerun", ""); w.Code != http.StatusConflict {
		t.Fatalf("missing rerun = %d, want 409", w.Code)
	}
}

func TestListAgents(t *testing.T) {
	// The registry probes PATH for agent CLIs when it is built (and the server
	// re-probes periodically); pin PATH to a dir holding only a fake `claude`
	// so discovery is deterministic.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	h, _ := newTestServer(t)
	w := do(t, h, "GET", "/api/agents", "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/agents = %d", w.Code)
	}
	var resp struct {
		Agents  []string `json:"agents"`
		Default string   `json:"default"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	// Only the discovered agents are listed; codex and grok have no CLI on the
	// pinned PATH.
	if resp.Default != "claude" || len(resp.Agents) != 1 || resp.Agents[0] != "claude" {
		t.Fatalf("agents response = %+v, want agents [claude], default claude", resp)
	}
}

func TestServesWebUI(t *testing.T) {
	h, _ := newTestServer(t)
	w := do(t, h, "GET", "/", "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET / = %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "<title>codey</title>") {
		t.Fatal("root should serve the embedded index.html")
	}
	for _, want := range []string{
		"expandedAgentRuns", "data-run-key", `addEventListener("toggle"`,
		"renderedSessionKeys", "data-session-id", "updateRelativeTimes",
		`id="review-form"`, `id="review-dialog"`, `data-review=`,
		`/api/review-sessions`,
		`role="tablist"`, `id="new-session-tab" role="tab" aria-selected="true"`,
		`id="new-review-panel" role="tabpanel" aria-labelledby="new-review-tab" hidden`,
		`function selectCreationTab`,
	} {
		if !strings.Contains(w.Body.String(), want) {
			t.Fatalf("web UI missing %q", want)
		}
	}
}

func TestRunPaginationValidation(t *testing.T) {
	h, st := newTestServer(t)
	if err := st.Put(session.Session{ID: "s", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"limit=0", "limit=101", "limit=bad", "after_id=-1", "after_id=bad"} {
		if w := do(t, h, "GET", "/api/sessions/s/runs?"+query, ""); w.Code != http.StatusBadRequest {
			t.Errorf("%s: status=%d", query, w.Code)
		}
	}
	if w := do(t, h, "GET", "/api/sessions/missing/runs", ""); w.Code != http.StatusNotFound {
		t.Fatalf("missing status=%d", w.Code)
	}
}
func TestSummaryDoesNotExposeCheckpointFields(t *testing.T) {
	h, st := newTestServer(t)
	s := session.Session{ID: "private", CreatedAt: time.Now(), Workspace: "secret-workspace", AgentResumeState: "secret-resume", PendingAgentRun: &session.PendingAgentRun{CompletedOutput: "secret-output"}, PendingDelivery: &session.PendingDelivery{Body: "secret-delivery"}}
	if err := st.Put(s); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/sessions", "/api/sessions/private"} {
		w := do(t, h, "GET", path, "")
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "secret-") || strings.Contains(w.Body.String(), "pending_") {
			t.Fatalf("summary leaked internal state: %s", w.Body)
		}
	}
}
