// Command codey is a server that hosts Claude Code sessions: it implements
// features from prompts, opens PRs, and addresses PR feedback until merge.
package main

import (
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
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

	st, err := store.NewSQLite(filepath.Join(cfg.DataDir, "sessions.db"))
	if err != nil {
		log.Fatalf("open session store: %v", err)
	}
	defer st.Close()

	// Providers are tried in order when resolving repo URLs; the first one is
	// the default for bare "owner/repo" inputs. Add GitLab/Bitbucket here as
	// further hosting.Provider implementations land.
	registry := hosting.NewRegistry(hosting.NewGitHub(cfg.GitHubToken))

	// Coding agents. Both are always registered; whether the CLI is installed
	// is discovered when a session runs. DEFAULT_AGENT picks the default for
	// sessions that don't specify one; CODEX_MODEL optionally overrides Codex's
	// model.
	defaultAgent := envOr("DEFAULT_AGENT", "claude")
	agents := agent.NewRegistry(defaultAgent,
		agent.ClaudeCode{},
		agent.Codex{Model: os.Getenv("CODEX_MODEL")},
	)
	if _, err := agents.Get(defaultAgent); err != nil {
		log.Fatalf("DEFAULT_AGENT: %v", err)
	}
	log.Printf("agents: %v (default %q)", agents.Names(), agents.Default())

	mgr := manager.New(st, registry, agents, buildNotifier(), cfg)

	if err := mgr.RecoverOnStartup(); err != nil {
		log.Fatalf("recover sessions: %v", err)
	}

	go func() {
		ticker := time.NewTicker(cfg.PollInterval)
		defer ticker.Stop()
		for range ticker.C {
			mgr.PollOnce()
		}
	}()

	log.Printf("codey listening on :%s (poll interval %s, data dir %s)",
		cfg.Port, cfg.PollInterval, cfg.DataDir)
	if err := http.ListenAndServe(":"+cfg.Port, server.New(mgr, st, serverOpts(mgr)...)); err != nil {
		log.Fatal(err)
	}
}

// serverOpts assembles optional server routes from the environment. A Discord
// application public key enables the inbound /discord/interactions endpoint so a
// /rerun slash command can retry a failed session (separate from the outbound
// DISCORD_WEBHOOK_URL, which only delivers notifications).
func serverOpts(mgr *manager.Manager) []server.Option {
	var opts []server.Option
	if pk := os.Getenv("DISCORD_PUBLIC_KEY"); pk != "" {
		in, err := notify.NewInteractions(pk, mgr.Rerun)
		if err != nil {
			log.Fatalf("DISCORD_PUBLIC_KEY: %v", err)
		}
		opts = append(opts, server.WithDiscordInteractions(in))
		log.Printf("discord: /rerun slash command enabled at POST /discord/interactions")
	}
	return opts
}

// buildNotifier assembles the chat-app notifiers from the environment. By
// default only "needs review" events (PR opened / replied) are delivered; set
// NOTIFY_ALL_EVENTS to also receive merged/closed/error.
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

	var n notify.Notifier = notify.NewMulti(chans...)
	if os.Getenv("NOTIFY_ALL_EVENTS") == "" {
		n = notify.OnlyNeedsReview(n)
	}
	return n
}

func loadConfig() manager.Config {
	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		log.Fatal("GITHUB_TOKEN is required (a token with repo contents read/write and pull request access)")
	}
	return manager.Config{
		Port:                 envOr("PORT", "8080"),
		GitHubToken:          token,
		DataDir:              envOr("DATA_DIR", "data"),
		PollInterval:         envDuration("POLL_INTERVAL", time.Minute),
		AgentTimeout:         envDuration("AGENT_TIMEOUT", 30*time.Minute),
		MaxConsecutiveErrors: envInt("MAX_CONSECUTIVE_ERRORS", 5),
		MaxConcurrency:       envInt("MAX_CONCURRENCY", 1),
		LimitCooldown:        envDuration("LIMIT_COOLDOWN", time.Hour),
		NotifyAllEvents:      os.Getenv("NOTIFY_ALL_EVENTS") != "",
		IssueLabel:           issueLabel(),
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
