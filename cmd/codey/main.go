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

	"codey.pliu.github.com/internal/hosting"
	"codey.pliu.github.com/internal/manager"
	"codey.pliu.github.com/internal/notify"
	"codey.pliu.github.com/internal/server"
	"codey.pliu.github.com/internal/store"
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

	mgr := manager.New(st, registry, buildNotifier(), cfg)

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
	if err := http.ListenAndServe(":"+cfg.Port, server.New(mgr, st)); err != nil {
		log.Fatal(err)
	}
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
	if tok, pnid, to := os.Getenv("WHATSAPP_ACCESS_TOKEN"), os.Getenv("WHATSAPP_PHONE_NUMBER_ID"), os.Getenv("WHATSAPP_RECIPIENT"); tok != "" && pnid != "" && to != "" {
		chans = append(chans, notify.NewWhatsApp(tok, pnid, to, os.Getenv("WHATSAPP_API_VERSION")))
		log.Printf("notifications: WhatsApp enabled")
	}

	if len(chans) == 0 {
		log.Printf("notifications: no chat channels configured (set DISCORD_WEBHOOK_URL and/or WHATSAPP_* env vars)")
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
		ClaudeTimeout:        envDuration("CLAUDE_TIMEOUT", 30*time.Minute),
		MaxConsecutiveErrors: envInt("MAX_CONSECUTIVE_ERRORS", 5),
		NotifyAllEvents:      os.Getenv("NOTIFY_ALL_EVENTS") != "",
	}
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
