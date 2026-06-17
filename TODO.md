# TODO — recommended features & fixes

A prioritized backlog for codey, derived from a read of the current codebase. Items
note the relevant files and the rationale. Roughly ordered by impact within each
section.

## Security

- [ ] **Authenticate the HTTP API and web UI.** `internal/server/server.go` exposes
  `POST /api/sessions` (and `DELETE`) with no auth. Anyone who can reach the port can
  create a session, which clones an arbitrary repo and runs a coding agent with
  `--dangerously-skip-permissions` / `--dangerously-bypass-approvals-and-sandbox`
  (`internal/agent/claude.go`, `internal/agent/codex.go`) — i.e. arbitrary code
  execution on the host. Add a shared-secret/bearer-token check (e.g. `API_TOKEN`
  env) or front it with auth, and bind to localhost by default.
- [ ] **Guard the per-session webhook against SSRF.** `notify.ValidWebhookURL`
  (`internal/notify/webhook.go`) accepts any `http(s)` URL, including
  `http://localhost`, RFC-1918 ranges, and the cloud metadata endpoint
  (`169.254.169.254`). A caller can use codey as an SSRF relay. Resolve the host and
  reject private/loopback/link-local targets, or require an allowlist.
- [ ] **Sign outbound webhook deliveries.** Add an HMAC signature header (shared
  secret) so receivers can verify a payload really came from codey. Today the raw
  event JSON is POSTed unauthenticated (`internal/notify/webhook.go`).
- [ ] **Sandbox agent execution.** The README acknowledges the agent executes
  untrusted repo code on the host. Add first-class support for running each work unit
  in a container/VM (configurable runner) rather than relying on the operator to wrap
  the whole server.
- [ ] **Cap concurrency and disk usage.** Nothing bounds the number of simultaneous
  sessions/workspaces (`runInitialTask`/`runWorkUnit` each clone into `DATA_DIR`).
  Add a concurrency limit and/or per-session disk budget to prevent exhaustion.

## Reliability & correctness

- [ ] **Cancel in-flight work when a session is closed.** `CloseSession`
  (`internal/manager/manager.go`) sets the status to `closed` but the
  `runInitialTask`/`runWorkUnit` goroutine runs on its own `context.Background()` and
  is never cancelled — so a closed session can still push a branch and open a PR after
  the user closed it. Thread a per-session `context.CancelFunc` through the manager
  and cancel it on close.
- [ ] **Graceful shutdown.** `cmd/codey/main.go` calls `http.ListenAndServe` with no
  signal handling, so SIGTERM kills in-flight agent runs abruptly and `defer
  st.Close()` never runs (it's after a potential `log.Fatal`). Catch SIGINT/SIGTERM,
  stop the poll loop, drain or cancel running work units, and close the store.
- [ ] **Don't let one session block all polling.** `PollOnce` iterates watched
  sessions sequentially in a single goroutine and skips overlapping ticks
  (`m.polling`). A single long `runWorkUnit` (bounded only by `AGENT_TIMEOUT`, default
  30m) stalls every other session's polling. Run per-session checks/work units
  concurrently with a bounded worker pool.
- [ ] **Retry/queue failed notifications.** Delivery is fire-and-forget; failures are
  logged and dropped (`internal/notify/*`). Add bounded retries with backoff so a
  transient Discord/webhook hiccup doesn't silently lose a "PR opened" notice.
- [ ] **Recover or retry errored sessions.** Once a session hits `StatusError`
  (poll failures exceed `MAX_CONSECUTIVE_ERRORS`, or initial task fails) there is no
  way to resume it after fixing the cause. Add an endpoint to retry/re-arm an errored
  session.
- [ ] **Make `/healthz` meaningful.** It currently returns 200 unconditionally
  (`internal/server/server.go`). Have it ping the store so orchestrators detect a
  wedged DB.

## Features

- [ ] **Session detail view.** The web UI (`internal/server/web/index.html`) and API
  only list sessions; there is no way to see the full prompt, the agent's last
  reply/transcript, per-work-unit cost, or the error in context. Add a
  `GET /api/sessions/{id}/events` (events are emitted but never persisted/queried) and
  a detail page.
- [ ] **Persist and expose events.** `session.Event`s are emitted to notifiers and
  then discarded. Storing them gives an activity timeline per session and powers the
  detail view above.
- [ ] **Per-session cost budget.** `AGENT_TIMEOUT` bounds wall time but not spend.
  Add a `MAX_COST_USD` cap that aborts/declines further work when exceeded
  (`TotalCostUSD` is already tracked).
- [ ] **Report Codex cost.** `Result.CostUSD` is only populated for Claude
  (`internal/agent/claude.go`); Codex runs always record `0`
  (`internal/agent/codex.go`), so `total_cost_usd` understates spend for Codex
  sessions. Parse Codex's token/cost output if available.
- [ ] **GitHub webhooks instead of (or alongside) polling.** Polling every
  `POLL_INTERVAL` adds latency and burns API quota. An optional webhook receiver for
  PR comment/review/push/merge events would react immediately.
- [ ] **More hosting providers.** The `hosting.Provider` interface and registry are
  ready for it; only GitHub is implemented (`internal/hosting/github.go`). Add
  GitLab/Bitbucket.
- [ ] **More notification channels.** Only Discord + the generic webhook exist
  (`internal/notify/`). Slack, Telegram, and email are natural `notify.Notifier`
  additions.
- [ ] **Reply inline / resolve review threads.** Reopened sessions post a single
  top-level comment (`runWorkUnit` → `PostComment`). For inline review comments it
  would be more useful to reply on the thread and optionally resolve it.
- [ ] **Pagination & filtering for the session list.** `GET /api/sessions` and the UI
  load every session unfiltered; add status/repo filters and pagination as history
  grows.

## Observability & ops

- [ ] **Metrics endpoint.** Expose Prometheus counters (sessions by status, work
  units, agent cost, poll errors, notification failures) for monitoring.
- [ ] **Structured logging.** Logging is via the standard `log` package with ad-hoc
  strings. Move to structured logs (e.g. `slog`) keyed by session id for easier
  tracing.
- [ ] **Configuration validation & dry-run.** Validate env config up front (e.g. warn
  if `DEFAULT_AGENT`'s CLI isn't on PATH) and offer a `--check` mode.

## Developer experience & tests

- [ ] **Integration test for the SSRF/auth guards** once added, plus a server-level
  test that closing a running session actually stops it.
- [ ] **Document local development** (how to run against a throwaway repo, how to stub
  the agent — `runAgentOverride` already exists as a test seam in the manager).
