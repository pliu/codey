// Package server exposes the HTTP API and the web UI for creating and viewing
// sessions. Notifications are delivered out-of-band to chat apps (see
// internal/notify), not surfaced here.
package server

import (
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"strconv"

	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/manager"
	"github.com/pliu/codey/internal/store"
)

//go:embed web
var webFS embed.FS

type createSessionRequest struct {
	RepoURL    string `json:"repo_url"`
	Prompt     string `json:"prompt"`
	BaseBranch string `json:"base_branch,omitempty"`
	NewRepo    bool   `json:"new_repo,omitempty"`
	Private    *bool  `json:"private,omitempty"`     // new repos default to private
	WebhookURL string `json:"webhook_url,omitempty"` // per-session notifications
	Agent      string `json:"agent,omitempty"`       // coding agent; empty = default
}

type createReviewSessionRequest struct {
	RepoURL    string `json:"repo_url"`
	PRNumber   int    `json:"pr_number"`
	WebhookURL string `json:"webhook_url,omitempty"` // per-session notifications
	Agent      string `json:"agent,omitempty"`       // coding agent; empty = default
}

// New builds the HTTP handler.
func New(m *manager.Manager, st store.Store) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /api/sessions", func(w http.ResponseWriter, r *http.Request) {
		var req createSessionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
			return
		}
		private := true
		if req.Private != nil {
			private = *req.Private
		}
		s, err := m.CreateSession(manager.CreateParams{
			RepoURL:    req.RepoURL,
			Prompt:     req.Prompt,
			BaseBranch: req.BaseBranch,
			NewRepo:    req.NewRepo,
			Private:    private,
			WebhookURL: req.WebhookURL,
			Agent:      req.Agent,
		})
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		resp, _, err := st.GetSummary(s.ID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusAccepted, resp)
	})

	mux.HandleFunc("POST /api/review-sessions", func(w http.ResponseWriter, r *http.Request) {
		var req createReviewSessionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
			return
		}
		s, err := m.CreateReviewSession(r.Context(), manager.CreateReviewParams{
			RepoURL:    req.RepoURL,
			PRNumber:   req.PRNumber,
			WebhookURL: req.WebhookURL,
			Agent:      req.Agent,
		})
		if err != nil {
			writeError(w, createReviewHTTPStatus(err), err.Error())
			return
		}
		resp, _, err := st.GetSummary(s.ID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusAccepted, resp)
	})

	mux.HandleFunc("GET /api/sessions", func(w http.ResponseWriter, r *http.Request) {
		summaries, err := st.ListSummaries()
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, summaries)
	})

	mux.HandleFunc("GET /api/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		s, ok, err := st.GetSummary(r.PathValue("id"))
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !ok {
			writeError(w, http.StatusNotFound, "session not found")
			return
		}
		writeJSON(w, http.StatusOK, s)
	})

	mux.HandleFunc("GET /api/sessions/{id}/runs", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		_, ok, err := st.GetSummary(id)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !ok {
			writeError(w, http.StatusNotFound, "session not found")
			return
		}
		afterID := int64(0)
		if raw := r.URL.Query().Get("after_id"); raw != "" {
			afterID, err = strconv.ParseInt(raw, 10, 64)
			if err != nil || afterID < 0 {
				writeError(w, http.StatusBadRequest, "after_id must be a non-negative integer")
				return
			}
		}
		limit := 50
		if raw := r.URL.Query().Get("limit"); raw != "" {
			limit, err = strconv.Atoi(raw)
			if err != nil || limit < 1 || limit > 100 {
				writeError(w, http.StatusBadRequest, "limit must be between 1 and 100")
				return
			}
		}
		page, err := st.ListAgentRunsPage(id, afterID, limit)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, page)
	})

	mux.HandleFunc("DELETE /api/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := m.CloseSession(r.PathValue("id")); err != nil {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	// Manually retry a session that gave up (status error).
	mux.HandleFunc("POST /api/sessions/{id}/rerun", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := m.Rerun(id); err != nil {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		resp, ok, err := st.GetSummary(id)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !ok {
			writeError(w, http.StatusNotFound, "session not found")
			return
		}
		writeJSON(w, http.StatusAccepted, resp)
	})

	mux.HandleFunc("GET /api/agents", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"agents":  m.AvailableAgentNames(),
			"default": m.DefaultAgentName(),
		})
	})

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// Web UI: serve the embedded site at the root.
	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(err) // embedded FS is known at build time
	}
	mux.Handle("GET /", http.FileServer(http.FS(sub)))

	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// createReviewHTTPStatus maps CreateReviewSession errors to HTTP statuses:
// missing PR → 404, provider/network failures → 502, validation/input → 400.
func createReviewHTTPStatus(err error) int {
	switch {
	case errors.Is(err, hosting.ErrNotFound):
		return http.StatusNotFound
	case manager.IsUpstream(err):
		return http.StatusBadGateway
	default:
		return http.StatusBadRequest
	}
}
