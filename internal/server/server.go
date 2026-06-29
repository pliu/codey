// Package server exposes the HTTP API and the web UI for creating and viewing
// sessions. Notifications are delivered out-of-band to chat apps (see
// internal/notify), not surfaced here.
package server

import (
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"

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

// Option configures optional routes on the server (e.g. inbound Discord
// slash-command interactions, which are only mounted when configured).
type Option func(*options)

type options struct {
	discordInteractions http.Handler
}

// WithDiscordInteractions mounts h at POST /discord/interactions so a Discord
// slash command can act on sessions (see internal/notify.Interactions).
func WithDiscordInteractions(h http.Handler) Option {
	return func(o *options) { o.discordInteractions = h }
}

// New builds the HTTP handler.
func New(m *manager.Manager, st store.Store, opts ...Option) http.Handler {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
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
		writeJSON(w, http.StatusAccepted, s)
	})

	mux.HandleFunc("GET /api/sessions", func(w http.ResponseWriter, r *http.Request) {
		list, err := st.List()
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, list)
	})

	mux.HandleFunc("GET /api/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		s, ok, err := st.Get(r.PathValue("id"))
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
		s, _, _ := st.Get(id)
		writeJSON(w, http.StatusAccepted, s)
	})

	mux.HandleFunc("GET /api/agents", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"agents":  m.AgentNames(),
			"default": m.DefaultAgentName(),
		})
	})

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	if o.discordInteractions != nil {
		mux.Handle("POST /discord/interactions", o.discordInteractions)
	}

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
