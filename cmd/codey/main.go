// Command codey is a server that hosts coding-agent sessions: it implements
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
	cfg, port := loadConfig()

	st, err := store.NewSQLite(filepath.Join(cfg.DataDir, "sessions.db"))
	if err != nil {
		log.Fatalf("open session store: %v", err)
	}
	defer st.Close()

	// Providers are tried in order when resolving repo URLs; the first one is
	// the default for bare "owner/repo" inputs. Add GitLab/Bitbucket here as
	// further hosting.Provider implementations land.
	registry := hosting.NewRegistry(hosting.NewGitHub(cfg.GitHubToken))

	// Coding agents. All are always registered; whether the CLI is installed
	// is discovered when a session runs. A session that doesn't name an agent
	// gets one chosen at random from those not currently paused on a usage
	// limit; DEFAULT_AGENT is the fallback when every agent is paused.
	// CLAUDE_MODEL / CODEX_MODEL / GROK_MODEL optionally override each agent's model.
	defaultAgent := envOr("DEFAULT_AGENT", "claude")
	agents := agent.NewRegistry(defaultAgent,
		agent.ClaudeCode{Model: os.Getenv("CLAUDE_MODEL")},
		agent.Codex{Model: os.Getenv("CODEX_MODEL")},
		agent.Grok{Model: os.Getenv("GROK_MODEL")},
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
		port, cfg.PollInterval, cfg.DataDir)
	if err := http.ListenAndServe(":"+port, server.New(mgr, st)); err != nil {
		log.Fatal(err)
	}
}

// buildNotifier assembles the chat-app notifiers from the environment. By
// default only attention-needed events (PR opened / replied / error) are
// delivered; set NOTIFY_ALL_EVENTS to also receive merged/closed.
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
		n = notify.OnlyNeedsAttention(n)
	}
	return n
}

// loadConfig reads manager settings and the HTTP listen port. Port is server-
// only and kept separate from manager.Config.
func loadConfig() (manager.Config, string) {
	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		log.Fatal("GITHUB_TOKEN is required (a token with repo contents read/write and pull request access)")
	}
	return manager.Config{
		GitHubToken:          token,
		DataDir:              envOr("DATA_DIR", "data"),
		PollInterval:         envDuration("POLL_INTERVAL", time.Minute),
		AgentTimeout:         envDuration("AGENT_TIMEOUT", 30*time.Minute),
		MaxConsecutiveErrors: envInt("MAX_CONSECUTIVE_ERRORS", 5),
		MaxConcurrency:       envInt("MAX_CONCURRENCY", 1),
		LimitCooldown:        envDuration("LIMIT_COOLDOWN", time.Hour),
		NotifyAllEvents:      os.Getenv("NOTIFY_ALL_EVENTS") != "",
		IssueLabel:           issueLabel(),
		PRReviewTrigger:      prReviewTrigger(),
		PRReviewAuthor:       os.Getenv("PR_REVIEW_AUTHOR"),
	}, envOr("PORT", "8080")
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
	return "/codey review"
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
