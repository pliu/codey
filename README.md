# codey

A server that hosts coding-agent sessions, with a web UI and notifications. Give it a GitHub repo and a prompt — through the website or the API — and it clones the repo, runs a coding agent to implement the feature, and opens a pull request. It then watches the PR and reopens the session when there is new activity:

- **New comments** are fed back into the *same* agent session (full prior context); code changes are pushed and a reply is posted.
- **New commits by someone else** are code-reviewed by the session, which posts feedback and suggestions (review only — it doesn't rewrite other people's code).

The coding agent is pluggable: **Claude Code** and **OpenAI Codex** are built in, selectable per session (default configurable via `DEFAULT_AGENT`). Adding another is one `agent.Agent` implementation in `internal/agent`.

When the PR is merged (or closed), the session ends. Between work units a session is just stored state — workspaces are created on demand and deleted afterwards. Sessions are persisted to disk, so restarting the server resumes them, including the underlying agent conversations, which the agent CLI persists and which codey resumes by session id.

## Web UI

Open `http://localhost:8080/` in a browser to view sessions and create new ones. The page lists every session with its status, PR link, and cost, and has a form for both the existing-repo and new-repo flows. (The UI is view/create only — notifications go to your chat apps, below.)

## Notifications (chat apps)

Whenever a session reaches a point worth a look — a pull request opened, or a reply/review posted on an existing PR — codey sends a notification to your configured chat apps. Delivery is fire-and-forget (failures are logged, not retried or stored). Notification channels implement the `notify.Notifier` interface; one is built in:

- **Discord** — set `DISCORD_WEBHOOK_URL` to a channel's incoming webhook URL (Server Settings → Integrations → Webhooks → New Webhook → Copy Webhook URL). No tokens, windows, or approvals — codey just POSTs each notification to the URL.

By default only "needs review" events (PR opened / replied) are delivered; set `NOTIFY_ALL_EVENTS=1` to also receive merged/closed/error. Adding another channel (Slack, Telegram, email, …) is a new `notify.Notifier` implementation registered in `cmd/codey/main.go`.

## Requirements

- Go 1.22+
- `git` on PATH
- At least one coding-agent CLI on PATH, authenticated:
  - [Claude Code](https://code.claude.com) — `claude` (`claude login` or `ANTHROPIC_API_KEY`)
  - [OpenAI Codex](https://developers.openai.com/codex) — `codex` (`codex login` or `OPENAI_API_KEY`)
  - Only the agents you actually use need to be installed; a session fails with a clear error if its agent's CLI is missing.
- `GITHUB_TOKEN` — a GitHub token with **Contents: read & write** and **Pull requests: read & write** on the target repos (plus **Administration: write** / repo-creation permission if you use `new_repo`)

## Run

```sh
GITHUB_TOKEN=ghp_... go run ./cmd/codey
```

Or use the launch script: `launch.sh` (gitignored, since it holds credentials) sets the env vars and runs the server — set `GITHUB_TOKEN` in it and run `./launch.sh`.

Configuration (env vars):

| Variable | Default | Description |
|---|---|---|
| `GITHUB_TOKEN` | *(required)* | Token for cloning, pushing, PRs, and comments |
| `PORT` | `8080` | HTTP port |
| `DATA_DIR` | `data` | Holds `sessions.db` (SQLite) and per-session workspaces |
| `POLL_INTERVAL` | `1m` | How often to check PRs for comments/merge |
| `AGENT_TIMEOUT` | `30m` | Max wall time for a single coding-agent run |
| `DEFAULT_AGENT` | `claude` | Agent for sessions that don't specify one (`claude` or `codex`) |
| `CODEX_MODEL` | *(codex default)* | Optional model override for Codex |
| `MAX_CONSECUTIVE_ERRORS` | `5` | Poll failures before a session is marked `error` |
| `DISCORD_WEBHOOK_URL` | *(none)* | Discord channel incoming-webhook URL for notifications |
| `NOTIFY_ALL_EVENTS` | *(unset)* | If set, deliver all events, not just "needs review" |

## API

The website is served at `/`; the JSON API lives under `/api/`. (Notifications go to chat apps, not the API.)

### Create a session

```sh
curl -X POST localhost:8080/api/sessions \
  -H 'Content-Type: application/json' \
  -d '{
    "repo_url": "https://github.com/owner/repo",
    "prompt": "Add a /metrics endpoint exposing Prometheus counters",
    "base_branch": "main"
  }'
```

`repo_url` accepts `owner/repo`, an HTTPS URL, or an SSH URL. `base_branch` is optional (defaults to the repo's default branch). Returns `202` with the session record; implementation happens asynchronously.

**Choosing the agent.** Pass `"agent"` (`"claude"` or `"codex"`) to pick the coding agent for the session; omit it to use `DEFAULT_AGENT`. An unknown agent is rejected. `GET /api/agents` returns the available agents and the default (the web UI uses it to populate the agent dropdown).

**Per-session webhook.** Pass `"webhook_url"` to also receive *that session's* notifications at your own endpoint, in addition to any globally configured chat apps:

```sh
curl -X POST localhost:8080/api/sessions \
  -H 'Content-Type: application/json' \
  -d '{
    "repo_url": "owner/repo",
    "prompt": "Add a /metrics endpoint",
    "webhook_url": "https://your-endpoint.example/hook"
  }'
```

The raw event JSON (the `session.Event` shape — `id`, `session_id`, `type`, `title`, `message`, `pr_url`, `created_at`) is POSTed to the URL as-is, with no per-provider formatting. The same default filter applies (PR opened / replied only, unless `NOTIFY_ALL_EVENTS` is set). Must be an `http(s)` URL or the request is rejected.

Hosting is abstracted behind a `hosting.Provider` interface with a registry that resolves each repo URL to the provider that handles it, so sessions on different hosts can run side by side. GitHub is the first implementation; GitLab/Bitbucket are added by implementing the interface and registering them in `cmd/codey/main.go`. Bare `owner/repo` (no host) resolves to the first registered provider (GitHub). Each session records its provider, so routing survives restarts.

### Create a session for a brand-new repo

```sh
curl -X POST localhost:8080/api/sessions \
  -H 'Content-Type: application/json' \
  -d '{
    "repo_url": "owner/my-new-project",
    "prompt": "A CLI tool that syncs Notion pages to local Markdown",
    "new_repo": true,
    "private": true
  }'
```

With `new_repo: true`, codey creates the repository on GitHub (`private` defaults to `true`; the token needs repo-creation permission), initializes the base branch with an empty commit, and makes the **first content commit a design doc only** (`DESIGN.md`) — architecture, milestones, and a clarifying-questions section — opened as a PR. Answer the clarifying questions in PR comments; the session updates the design and, once you say the design is agreed, implements it on the same PR through the normal feedback loop.

### Inspect / manage

```sh
curl localhost:8080/api/sessions          # list all sessions
curl localhost:8080/api/sessions/{id}     # one session (status, pr_url, cost, ...)
curl -X DELETE localhost:8080/api/sessions/{id}   # manually close a session
```


## Session lifecycle

```
working -> watching <-> working -> merged | closed
    \_____________________________-> error
```

1. **working (initial)** — clone repo into `DATA_DIR/workspaces/{id}`, branch `codey/{id}`, run the session's coding agent (`claude -p` or `codex exec`) with the prompt. The server commits, pushes, and opens the PR; the agent's final message becomes the PR description. The workspace is then deleted.
2. **watching** — no workspace; a poller checks the PR every `POLL_INTERVAL` for merge/close, new feedback (conversation comments, inline review comments, review summaries — ignoring codey's own, which it recognizes by a hidden `<!-- codey -->` marker stamped into every comment it posts, *not* by author — so you can run codey under your own account and it still picks up your comments), and new commits (head SHA changed; codey's own commits are filtered out by committer identity).
3. **working (reopened)** — on new activity, the PR branch is re-cloned and the same Claude Code conversation is resumed via `claude --resume <session-id>`. Comments are addressed (with code changes pushed if needed); external commits are reviewed with feedback only. Claude's reply is posted as a single PR comment, cursors (comment timestamp + head SHA) advance, and the workspace is deleted again.
4. **merged / closed** — the PR was merged or closed; the session ends.

## Persistence & restart recovery

Sessions are persisted through a `store.Store` interface; the concrete implementation is SQLite (`DATA_DIR/sessions.db`, WAL mode, each session stored as a JSON document keyed by id). Swapping in another backend (Postgres, etc.) means implementing the interface in `internal/store`. On startup:

- Sessions interrupted mid-**initial implementation** are restarted from a fresh clone.
- Sessions interrupted mid-**work unit** go back to `watching`; cursors only advance on success, so the poller re-discovers and re-handles the same activity. If a crash lost the cursor update after a push, the committer-identity guard recognizes codey's own commits and just advances the cursor instead of re-reviewing them.
- Claude Code conversation history is stored by Claude Code itself, keyed to the workspace *path* — which is deterministic per session — so `--resume` works across restarts and across workspace re-clones.

## Layout

```
cmd/codey/          entrypoint: config loading, wiring, poll loop
internal/session/   domain types (Session, Status, Feedback, Event)
internal/store/     Store interface + SQLite implementation
internal/gitops/    git clone/branch/commit/push (token-redacting)
internal/hosting/   Provider interface + registry; GitHub implementation
internal/agent/     Agent interface + registry; Claude Code & Codex
internal/notify/    Notifier interface + Discord channel; generic webhook
internal/manager/   session lifecycle orchestration; emits events
internal/server/    HTTP API + embedded web UI (internal/server/web/)
```

## Security notes

- Claude Code runs with `--dangerously-skip-permissions` and will execute code from the cloned repository (builds, tests). Only point codey at repositories you trust, and prefer running it in a container or VM.
- The GitHub token is embedded in the git remote URL inside each workspace; workspaces live under `DATA_DIR`. The token is redacted from logs and error messages.
