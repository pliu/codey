// Command codey is a server that hosts coding-agent sessions: it implements
// features from prompts, opens PRs, and addresses PR feedback until merge.
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pliu/codey/internal/agent"
	"github.com/pliu/codey/internal/hosting"
	"github.com/pliu/codey/internal/manager"
	"github.com/pliu/codey/internal/notify"
	"github.com/pliu/codey/internal/server"
	"github.com/pliu/codey/internal/store"
)

func main() {
	cfg := loadConfig()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := store.NewSQLite(filepath.Join(cfg.DataDir, "sessions.db"))
	if err != nil {
		log.Fatalf("open session store: %v", err)
	}
	defer st.Close()

	// Providers are tried in order when resolving repo URLs; the first one is
	// the default for bare "owner/repo" inputs. Add GitLab/Bitbucket here as
	// further hosting.Provider implementations land.
	registry := hosting.NewRegistry(hosting.NewGitHub(cfg.GitHubToken))

	// Coding agents. All are registered; which CLIs can actually do work is
	// autodiscovered — installed and logged in, probed at startup and re-probed
	// every minute, like a config reloader, so installing, removing or logging
	// out of an agent CLI is picked up without a restart. A session that
	// doesn't name an agent gets one chosen at random from the discovered
	// agents not currently paused on a usage limit; DEFAULT_AGENT is the
	// fallback, and if it isn't discovered another discovered agent is picked
	// at random.
	// CLAUDE_MODEL / CODEX_MODEL / GROK_MODEL / OPENCODE_MODEL / AGY_MODEL optionally override each agent's model.
	defaultAgent := envOr("DEFAULT_AGENT", "claude")
	agents, err := agent.NewRegistry(defaultAgent,
		agent.ClaudeCode{Model: os.Getenv("CLAUDE_MODEL")},
		agent.Codex{Model: os.Getenv("CODEX_MODEL")},
		agent.Grok{Model: os.Getenv("GROK_MODEL")},
		agent.OpenCode{Model: os.Getenv("OPENCODE_MODEL")},
		agent.Agy{Model: os.Getenv("AGY_MODEL")},
	)
	if err != nil {
		log.Fatalf("agents: %v (DEFAULT_AGENT=%q)", err, defaultAgent)
	}
	log.Printf("agents: %v available of %v (default %q)", agents.Available(), agents.Names(), agents.Default())
	stopRefresh := agents.AutoRefresh(time.Minute)
	defer stopRefresh()

	mgr := manager.New(ctx, st, registry, agents, buildNotifier(), cfg.Manager)

	if err := mgr.RecoverOnStartup(); err != nil {
		log.Fatalf("recover sessions: %v", err)
	}

	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		ticker := time.NewTicker(cfg.PollInterval)
		defer ticker.Stop()
		// Poll immediately so a restart picks up pending work without waiting
		// out the first interval.
		for {
			mgr.PollOnce()
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	log.Printf("codey listening on :%s (poll interval %s, data dir %s)",
		cfg.Port, cfg.PollInterval, cfg.DataDir)
	srv := &http.Server{Addr: ":" + cfg.Port, Handler: server.New(mgr, st), ReadHeaderTimeout: 10 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	var serverFailure error
	select {
	case <-ctx.Done():
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			serverFailure = err
			log.Printf("HTTP server: %v", err)
		}
		stop()
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		// Do not close persistence while an HTTP handler still uses it.
		log.Fatalf("HTTP shutdown: %v", err)
	}
	if err := mgr.Shutdown(shutdownCtx); err != nil {
		// Do not close the store underneath an agent still saving its checkpoint.
		log.Fatalf("task shutdown: %v", err)
	}
	select {
	case <-pollDone:
	case <-shutdownCtx.Done():
		log.Fatalf("poll shutdown: %v", shutdownCtx.Err())
	}
	if serverFailure != nil {
		log.Fatal(serverFailure)
	}
}

// buildNotifier assembles the chat-app notifiers from the environment. Every
// lifecycle event is delivered to each configured channel.
func buildNotifier() notify.Notifier {
	var chans []notify.Notifier

	if url := os.Getenv("DISCORD_WEBHOOK_URL"); url != "" {
		chans = append(chans, notify.NewDiscord(url))
		log.Printf("notifications: Discord enabled")
	}

	if len(chans) == 0 {
		log.Printf("notifications: no chat channels configured (set DISCORD_WEBHOOK_URL)")
		return notify.Nop{}
	}

	return notify.NewMulti(chans...)
}

type appConfig struct {
	Port         string
	GitHubToken  string
	DataDir      string
	PollInterval time.Duration
	Manager      manager.Config
}

func loadConfig() appConfig {
	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		log.Fatal("GITHUB_TOKEN is required (a token with repo contents read/write and pull request access)")
	}
	dataDir := envOr("DATA_DIR", "data")
	return appConfig{
		Port:         envOr("PORT", "8080"),
		GitHubToken:  token,
		DataDir:      dataDir,
		PollInterval: envDuration("POLL_INTERVAL", time.Minute),
		Manager: manager.Config{
			WorkspaceDir:         filepath.Join(dataDir, "workspaces"),
			AgentTimeout:         envDuration("AGENT_TIMEOUT", 30*time.Minute),
			MaxConsecutiveErrors: envInt("MAX_CONSECUTIVE_ERRORS", 1),
			MaxConcurrency:       envInt("MAX_CONCURRENCY", 1),
			LimitCooldown:        envDuration("LIMIT_COOLDOWN", time.Hour),
			IssueLabel:           issueLabel(),
			PRReviewTrigger:      prReviewTrigger(),
			PRCommentUsers:       prCommentUsers(),
		},
	}
}

// issueLabel returns the issue-watch label. Unset → "codey"; explicitly set to
// empty → disabled.
func issueLabel() string {
	if v, ok := os.LookupEnv("ISSUE_LABEL"); ok {
		return v
	}
	return "codey"
}

// prReviewTrigger returns the top-level PR comment command. Unset uses the
// conventional /codey review command; explicitly empty disables discovery.
func prReviewTrigger() string {
	if v, ok := os.LookupEnv("PR_REVIEW_TRIGGER"); ok {
		return v
	}
	return manager.DefaultPRReviewTrigger
}

// prCommentUsers returns the GitHub users whose feedback may reopen a watched
// PR session. Unset preserves the existing all-users behavior; explicitly
// empty disables comment-driven work.
func prCommentUsers() map[string]struct{} {
	v, ok := os.LookupEnv("PR_COMMENT_USERS")
	if !ok {
		return nil
	}
	users := make(map[string]struct{})
	for _, user := range strings.Split(v, ",") {
		user = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(user), "@"))
		if user != "" {
			users[strings.ToLower(user)] = struct{}{}
		}
	}
	return users
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			log.Fatalf("invalid %s: %v", key, err)
		}
		return d
	}
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			log.Fatalf("invalid %s: %v", key, err)
		}
		return n
	}
	return def
}
