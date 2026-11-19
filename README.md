# codey

A server that hosts coding-agent sessions, with a web UI and notifications. Give it a GitHub repo and a prompt — through the website or the API — and it clones the repo, runs a coding agent to implement the feature, and opens a pull request. It then watches the PR and reopens the session when there is new activity:

- **New comments** are fed back into the *same* agent session (full prior context); code changes are pushed and a reply is posted. A burst of inline review comments is batched into a single pass — codey waits for a brief lull before acting, rather than reopening once per line.
- **New commits by someone else** are code-reviewed by the session, which posts feedback and suggestions (review only — it doesn't rewrite other people's code).

The coding agent is pluggable: **Claude Code**, **OpenAI Codex**, **Grok**, **opencode**, and **agy** are built in, selectable per session (default configurable via `DEFAULT_AGENT`). Adding another is one `agent.Agent` implementation in `internal/agent`.

codey also **watches your repositories for labeled issues**: label an issue `codey` and it starts an issue-driven session that either asks clarifying questions on the issue or opens a PR that auto-closes it (`Closes #N`). See [Issue watching](#issue-watching).

When the PR is merged (or closed), the session ends. Between work units a session is just stored state — workspaces are created on demand and deleted afterwards. Sessions are persisted to disk, so restarting the server resumes them, including the underlying agent conversations, which the agent CLI persists and which codey resumes by session id.

## Web UI

Open `http://localhost:8080/` in a browser to view sessions and create new ones. The page lists every session with its status, PR link, total cost, and total agent runtime; sessions can be expanded to inspect every successful or failed agent run, including its prompt, output or error, cost, and runtime. Creating is tabbed: a **New session** form covers both implement flows (a *Create new repo (design doc first)* checkbox switches it from the existing-repo to the new-repo flow), and a **New review** tab starts a one-shot PR review (`POST /api/review-sessions`). Sessions that already have an attached PR also show a **review** shortcut that opens a dialog to pick the agent and start a review of that PR. A session that gave up (status `error`) shows a **rerun** link that retries it (see [Rerunning a failed session](#rerunning-a-failed-session)); otherwise the UI is view/create only — notifications go to your chat apps, below.

## Notifications (chat apps)

Whenever a session emits a lifecycle event — a pull request opened, a reply/review posted, a PR merged or closed, or an error — codey sends a notification to your configured chat apps. Delivery is fire-and-forget (failures are logged, not retried or stored). Notification channels implement the `notify.Notifier` interface; one is built in:

- **Discord** — set `DISCORD_WEBHOOK_URL` to a channel's incoming webhook URL (Server Settings → Integrations → Webhooks → New Webhook → Copy Webhook URL). No tokens, windows, or approvals — codey just POSTs each notification to the URL.

All events are delivered. Adding another channel (Slack, Telegram, email, …) is a new `notify.Notifier` implementation registered in `cmd/codey/main.go`.

Before responding to new PR comments or external commits, codey freshly clones the PR branch and rebases it onto the repository's current default branch (`main`, `master`, or another name) if there are new default-branch commits. The feedback prompt announces a completed rebase. Conflicts are resolved first in checkpointed agent turns; the server stages the resolved files and continues the rebase before sending the triggering request. Three unresolved conflict turns stop the session with an error. Interrupted agent turns resume their existing workspace without another rebase.

Rebased branches are pushed with an explicit `--force-with-lease` tied to the remote head observed before rebasing. If someone pushes meanwhile, codey fetches and merges their new commits into the rebased branch, preserving both histories, then retries with a lease tied to the newly incorporated head. The old leased head is first recorded as already incorporated so only subsequent remote changes are merged. Conflicts use the same checkpointed resolution flow. Recovery permits two integration rounds and three conflict-resolution turns per round. A deleted branch or rewritten remote history is reported and left untouched; the pending reply is dropped. Fetching during an agent turn never weakens the lease.

## Rerunning a failed session

A session lands in `error` after `MAX_CONSECUTIVE_ERRORS` consecutive failures. The default is `1`, so initial implementations and one-shot reviews do not retry automatically; raise it to opt into automatic retries. From `error` you can retry manually, which clears the error and re-enters the poll loop's retry path (a session that already opened a PR goes back to watching, where the poller re-discovers the activity it failed on; one that never produced output restarts its initial task). Two ways:

- **Web UI** — click the **rerun** link on an `error` card.
- **HTTP** — `curl -X POST localhost:8080/api/sessions/{id}/rerun`.

Once an agent turn succeeds, its pending Git/GitHub delivery is stored with the session. A failed push, PR creation, comment, or review submission retries that stored delivery without invoking the coding agent again. Retryable pushes use backoff. A PR reply's ordinary push (when no default-branch rebase was needed) rejected as non-fast-forward — someone else pushed to codey's branch during its turn — is rebased onto their commits and pushed again. If the rebase conflicts, the conflict is checkpointed as a pending agent run of the session's own conversation: the workspace is left mid-rebase, and the poll loop launches the turn like any other — through the agent's concurrency gate, waiting out a usage-limit pause, counting a timeout against `MAX_CONSECUTIVE_ERRORS`, surviving a restart. The agent is asked to resolve the conflicted files in the working tree (and told not to touch git); the server checks no markers were left behind, continues the rebase, pushes, and posts the reply with the agent's account of the resolution appended. Pushes the remote rejects outright — a token missing a scope, or a non-fast-forward the rebase could not get past (conflicts still unresolved after three agent turns, a rebase error, a branch that keeps moving) — are not retried: the PR reply is dropped and reported (see [Restart recovery](#restart-recovery)), while an initial push that opens a PR fails the session.

## Issue watching

Every poll tick (same cadence as PR polling, `POLL_INTERVAL`), codey searches GitHub for **open issues labeled `codey`** across the repositories your token owns or belongs to (via the Search API — one query, scoped with `user:`/`org:` qualifiers, so it doesn't act on unrelated repos). For each such issue it hasn't already picked up, it starts an **issue-driven session**:

1. Clones the repo and has the agent assess the issue.
2. **If the issue is ambiguous**, the agent posts its clarifying questions as a comment on the issue (no code changes), identifies itself in the comment footer, and the session watches the issue for your replies — answer in a comment and it resumes, exactly like the PR feedback loop.
3. **If the issue is clear enough**, the agent implements a fix and opens a PR whose body contains `Closes #N`, so GitHub auto-links the PR to the issue and closes the issue when the PR merges. From there it's a normal PR session (comments, reviews, merge).

If the issue belongs to a repository with no commits, codey treats its description
as a new-project request: it initializes `main` and opens a design-only PR using
the same flow as **Create new repo** in the web UI. The design PR still contains
`Closes #N`, linking it to the issue.

If that PR is **closed without merging**, codey posts a comment on the issue saying so and **removes the trigger label**, releasing the issue (GitHub does not auto-close an issue on PR-close, only on merge).

Notes:
- The trigger label is configurable with `ISSUE_LABEL` (default `codey`); set it to something else to change the opt-in, or leave it — only labeled issues are ever touched.
- The agent is given the issue's **title and description** — the title is often where the request itself is written.
- To choose an agent, start the issue description with its configured name (`claude`, `codex`, `grok`, `opencode`, or `agy`). The name is removed before the issue is sent to the agent; without one, codey selects an available agent normally. A named agent that isn't installed on the host falls back to the same automatic selection (logged, not reported on the issue), as with `/codey review <agent>`.
- An issue with no description (or only an agent name) is not picked up. codey comments with an explanation and removes the trigger label; add a description and reapply the label to try again.
- One session per issue: once codey has picked up an issue, it won't start another session for it (even after the PR merges or closes).
- Scope is repos you **own or are an org member of** (the search qualifiers). Repos where you're only an outside collaborator aren't covered yet.
- Requires the token to have issues read access (the classic `repo` scope covers it).

## PR review triggers

Every poll tick codey scans the authenticated GitHub user's activity feed for a matching **top-level PR conversation comment** they authored (the feed reflects comments within seconds, unlike the search index, but only retains ~300 events over 90 days). Only the authenticated user's own comments can trigger a review. The default trigger is `/codey review`; use `/codey review <agent>` to select a configured agent for that review. The bare trigger randomly selects a non-throttled agent, and an unknown agent name falls back to the same automatic selection. Each matching comment creates a one-shot review session: codey clones the PR head, asks the selected agent for a structured review, validates inline comment locations against the PR diff, and submits one GitHub PR review. Review sessions end after posting and do not watch the PR afterward. The same one-shot review can also be started from the web UI or `POST /api/review-sessions` (see [Create a review session](#create-a-review-session)) without a trigger comment. Set `PR_REVIEW_TRIGGER` to a different command to override the default, or explicitly set it to empty to disable review triggers.

**What the reviewing agent is given:** the PR head clone — named explicitly, since the head is fetched into a local `codey-review-pr-{n}` branch and the prompt spells out the `git diff origin/{base}...HEAD` that reproduces the PR diff whose line numbers inline comments must use — plus the PR's title, description, and comment history (conversation comments other than review-trigger commands, review summaries, and inline review comments), followed by the description and full comment history of the issues the PR description links to. Linked issues are resolved from references in the PR body (`Closes #7`, `owner/repo#7`, or an issue URL), which covers the `Closes #N` line codey writes for issue-driven PRs; up to 3 are pulled in, and references to pull requests, to the PR itself, or to issues the token can't see are skipped. Quoted bodies are truncated and very long threads keep only their most recent comments, so review context stays bounded: each issue is quoted as fully as the PR itself (a requirement quoted in fragments is worse than useless), with a shallower thread — 20 comments against the PR's 40. Fetching a linked issue is best-effort: if it fails, the review still runs with the context that was gathered.

**Each quoted comment is delimited:** a comment body is Markdown someone else wrote, routinely containing bullet lists, headings and horizontal rules of its own, so a one-line `- author: body` bullet cannot say where one comment ends and the next begins — a single comment renders as several, from several authors. Comments are quoted as numbered blocks instead, and the delimiters are explained once above the listing:

```
<comment 1 by pliu>
Two things:

- cap the delay
- log the retry
</comment 1>
<comment 2 by pliu (codey session)>
Addressed.
</comment 2>
```

Numbering is per listing (the PR's thread and each linked issue's are numbered from 1), and it is what keeps a block's closing delimiter unambiguous even if a body quotes a `<comment ...>` line of its own.

**Who posted what is tagged:** three parties post through one host account — the repository's humans, the codey session working the PR or issue, and a codey review agent — so the author name distinguishes none of them. The hidden markers do: `<!-- codey -->` on everything a session posts, and the per-session review marker on a review and its inline comments. Those markers are removed from any body quoted into a prompt, along with the blank line each leaves behind, and replaced by a tag on the block's opening line:

```
Opened by: pliu (codey session)
<comment 1 by pliu>                                     ← the human
<comment 2 by pliu (codey session)>                     ← the session working the PR
<comment 3 by pliu (codey review, COMMENTED)>           ← a review agent
<comment 4 by pliu (codey review, inline, retry.go:40)>
```

Like the `OUTDATED` tag these stay bare and are explained above the listing, and each tag is explained only when something quoted actually carries it — plus, when an earlier codey review is among them, a note that it is not a second opinion to defer to. Attribution is for the review prompt alone, whose agent is a separate conversation from everyone in the thread and is reading a history it was never part of. A resumed PR/issue session is handed comments unattributed — no author, no codey tag, no legend for either — because it is being given work rather than a discussion to interpret, and what it does with a comment (change code, answer a question, weigh a suggestion) is the same whoever wrote it. What a comment is attached to it still gets, `OUTDATED` included: that is what sends it to the right code.

The visible attribution footer codey signs its posts with (`_Reply by \`claude\`._`, `_Review by \`claude\`._`, `_Opened by codey session \`abc\` via \`codex\`._`) is stripped along with the marker it follows. It is bookkeeping rather than something the agent wrote, and the tag on the block already says which codey actor posted — more usefully, since it tells a session from a review while the footer only names the CLI behind it. Only the prompt rendering changes: the fetched bodies keep their markers and footers, so the filtering that depends on them (skipping codey's own comments while polling, recognizing an already-posted review after a restart) is unchanged, and so is what readers see on GitHub. This applies everywhere a body is quoted: review context, historic comments quoted back to a PR session (a codey review posted on a codey-managed PR is deliberately *not* filtered out — it's feedback to address), and issue answers.

**Stale inline comments are flagged:** the qualifiers on a comment's opening line say what kind it is and where it sits — `<comment 1 by carol (inline, retry.go:40)>` — and an inline comment GitHub no longer anchors to the current diff (the code it was written about has been changed since) is tagged `<comment 1 by carol (inline, retry.go:12, OUTDATED)>`, at the line it was originally written against. The tag itself is bare; what it means is spelled out once, above the quoted discussion, so the review can tell prior feedback that has plausibly already been addressed from feedback that still points at the change as it stands, and is told to confirm against the current code rather than trusting the tag alone. The same tag and explanation appear when historic comments are quoted back to a normal PR session.

**Feedback is weighed, not obeyed:** the prompts that hand a session comments — new PR feedback, answers to its own clarifying questions on an issue — tell it to judge each one on its merits rather than carry it out. The default reading of "here is feedback, address it" is to comply, and the session is the one party that has just read the code closely enough to know when a comment is wrong; a mistaken comment then becomes a change, and the reviewer gets agreement back instead of the objection that would have stopped them. So a comment whose premise doesn't hold, that would break something else, or that costs more than it's worth is not to be actioned: the reply says so, with the specific reason and the code that shows it, and the decision goes back to whoever raised it. The rule is two-sided on purpose. Disagreeing has to cost a real argument, or it becomes the cheap way out of work, and it is confined to what an agent can actually be right about — taste and product calls are the requester's, and deferring on those isn't capitulation. What it rules out is the quiet middle: making a change you believe is wrong without saying so. Pushing back produces no commits, so the turn ends as a plain reply on the PR (or another comment on the issue), and the PR stays open for the human to answer.

**Posted messages are kept lean:** what codey posts is written by an agent and read by agents — a PR description becomes context for the review of it, a review becomes the feedback the PR session answers, a reply becomes history quoted into the next turn — so filler is not just verbose, it crowds out the context that isn't. Every prompt whose final message gets posted (PR description, issue comment, PR reply, review summary) says to leave out narration of the agent's process or plan ("I'll start by exploring the repository") and the routine report that tests, lint, or the build passed; a check that *failed*, was skipped, or couldn't be run is still called for. The review prompt adds one rule of its own: the summary is the overall assessment plus whatever isn't tied to a specific line, and does not restate the inline comments, so each point is made in exactly one place rather than twice.

**Token type matters for private repos:** GitHub's activity feed omits private-repo events when the credential is a fine-grained PAT (`github_pat_…`), regardless of the token's repo access — so review triggers on **private** repos are only discovered with a **classic PAT** (`ghp_…`, `repo` scope). Public-repo triggers work with either token type.

Discovery keeps no cursor: every poll scans the whole feed and skips comments already claimed by a review session. The trigger comment ID is stored on the review session under a unique index, so the same comment cannot trigger duplicate review sessions — even across restarts — and a comment whose feed event arrives late is simply picked up on a later scan. The first poll therefore claims every matching trigger comment still in the feed's retention window. The submitted review body carries a hidden session marker; if codey restarts after posting the review but before marking the session complete, startup recovery detects the marker and finishes the session without posting again.

## Requirements

- Go 1.25+ (the module targets `go 1.25.4`)
- `git` on PATH
- At least one coding-agent CLI on PATH, authenticated:
  - [Claude Code](https://code.claude.com) — `claude` (`claude login` or `ANTHROPIC_API_KEY`)
  - [OpenAI Codex](https://developers.openai.com/codex) — `codex` (`codex login` or `OPENAI_API_KEY`)
  - Grok Build — `grok` (`grok login` or `XAI_API_KEY`)
  - [opencode](https://opencode.ai) — `opencode` (configure a provider with `opencode auth login`)
  - [agy](https://antigravity.google/docs/cli) (Google Antigravity CLI) — `agy` (authenticate once with an interactive `agy` session)
  - Only the agents you actually use need to be installed: codey autodiscovers which agent CLIs are on PATH *and logged in* (via each CLI's own status command — `claude auth status`, `codex login status`, `grok models`, `opencode auth list`, `agy models`) at startup, and re-checks every minute (like a config reloader), so installing, removing, or logging out of a CLI is picked up without a restart. A status command that can't be read — an older CLI without it, say — counts as ready rather than dropping a working agent. Auto-selection only considers discovered agents, and if `DEFAULT_AGENT` is needed but not discovered, another discovered agent is picked at random.
- `GITHUB_TOKEN` — a GitHub token with **Contents: read & write** and **Pull requests: read & write** on the target repos (plus **Administration: write** / repo-creation permission if you use `new_repo`). A fine-grained PAT works for everything except [PR review triggers](#pr-review-triggers) on **private** repos — those need a classic PAT with `repo` scope, because the activity feed omits private-repo events for fine-grained tokens.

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
| `AGENT_TIMEOUT` | `30m` | Max wall time for a single coding-agent run. At the deadline the CLI and everything it spawned are interrupted, then killed 10s later, so a background process the agent left running can't hold the turn open. The interrupted turn is checkpointed and resumed rather than replayed |
| `DEFAULT_AGENT` | `claude` | Agent for sessions that don't specify one (`claude`, `codex`, `grok`, `opencode`, or `agy`) |
| `CLAUDE_MODEL` | *(claude default)* | Optional model override for Claude Code |
| `CODEX_MODEL` | *(codex default)* | Optional model override for Codex |
| `GROK_MODEL` | *(grok default)* | Optional model override for Grok |
| `OPENCODE_MODEL` | *(opencode default)* | Optional model override for opencode, as `provider/model` (e.g. `anthropic/claude-opus-5-5`) |
| `AGY_MODEL` | *(agy default)* | Optional model override for agy, as a slug from `agy models` (e.g. `gemini-3.8-flash-medium`) |
| `ISSUE_LABEL` | `codey` | Label that makes codey pick up an issue (empty disables issue watching) |
| `PR_REVIEW_TRIGGER` | `/codey review` | Top-level PR comment command that triggers a one-shot codey review; append a configured agent name to select it (explicitly empty disables review triggers) |
| `PR_COMMENT_USERS` | *(all users)* | Comma-separated GitHub users whose PR feedback can reopen a watched session (case-insensitive; explicitly empty disables comment-driven PR work) |
| `MAX_CONSECUTIVE_ERRORS` | `1` | Consecutive initial-task or one-shot-review failures before a session is marked `error` |
| `MAX_CONCURRENCY` | `1` | Max sessions per agent running at once (`0` = unlimited) |
| `LIMIT_COOLDOWN` | `1h` | How long to pause an agent after a usage limit when no reset time is reported |
| `DISCORD_WEBHOOK_URL` | *(none)* | Discord channel incoming-webhook URL for notifications |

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

**Choosing the agent.** Pass `"agent"` (`"claude"`, `"codex"`, `"grok"`, `"opencode"`, or `"agy"`) to pick the coding agent for the session; omit it to have one chosen from the agents discovered on the host. An unknown agent, or one whose CLI isn't currently installed and logged in, is rejected. `GET /api/agents` returns the agents currently discovered on the host and the default (the web UI uses it to populate the agent dropdown).

**Cost and time tracking.** Claude and Grok report run cost directly (`total_cost_usd` in their JSON output; Grok's figure is per prompt, not session-cumulative). Codex reports token usage in its JSONL stream, so codey estimates USD using standard OpenAI API token prices for known OpenAI models; unknown or custom Codex models leave cost at `0`. All token-priced tables use standard list rates rather than whatever promotional, introductory, or off-peak discount is running, so a recorded cost doesn't move when a discount lands or lapses. opencode reports a per-step cost in its JSON stream, which codey sums over the run (each step is priced on its own increment, so resumed runs aren't double-counted; free-tier models with a price entry are valued from their step tokens instead). agy also reports token usage, not dollars, so codey estimates USD using published Gemini API token prices for the Gemini models agy serves (the `-xhigh`/`-high`/`-medium`/`-low` effort variants of a model all pay its base rate); orchestrator presets, the models agy serves from other providers, and any unknown model leave cost at `0`. agy's envelope never names the model that ran, so a run that pins no model is priced against agy's default. When an agent omits cost, that run is recorded as `0`. codey records every successful and failed agent run with its prompt, output or error, elapsed time, and available cost, and exposes both aggregate totals and per-run details.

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

The raw event JSON (the `session.Event` shape — `id`, `session_id`, `type`, `title`, `message`, `pr_url`, `created_at`) is POSTed to the URL as-is, with no per-provider formatting. Per-session webhooks receive every event. Must be an `http(s)` URL or the request is rejected.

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

### Create a review session

```sh
curl -X POST localhost:8080/api/review-sessions \
  -H 'Content-Type: application/json' \
  -d '{
    "repo_url": "owner/repo",
    "pr_number": 42,
    "agent": "codex"
  }'
```

Starts a one-shot review of an open pull request without requiring a `/codey review` trigger comment. `repo_url` accepts the same forms as create-session; `pr_number` is required and must refer to an open PR. Optional `"agent"` and `"webhook_url"` behave like create-session. Returns `202` with the session record; the review runs asynchronously and the session ends with status `reviewed` after posting (same lifecycle as comment-triggered reviews).

### Inspect / manage

```sh
curl localhost:8080/api/sessions          # list all sessions
curl localhost:8080/api/sessions/{id}     # one session summary (status, pr_url, run count, total cost/time, ...)
curl 'localhost:8080/api/sessions/{id}/runs?limit=50&after_id=0' # first page of agent runs
curl -X DELETE localhost:8080/api/sessions/{id}   # manually close a session
curl -X POST localhost:8080/api/sessions/{id}/rerun  # retry a session in `error`
curl localhost:8080/api/agents            # agents discovered on the host + the default
curl localhost:8080/healthz               # liveness check (200, empty body)
```


## Session lifecycle

```
working -> watching <-> working -> merged | closed
    \_____________________________-> error
```

1. **working (initial)** — clone repo into `DATA_DIR/workspaces/{id}`, branch `codey/{id}`, run the session's coding agent (`claude -p`, `codex exec`, `grok -p`, `opencode run`, or `agy -p`) with the prompt. The server commits, pushes, and opens the PR; the agent's final message becomes the PR description. The workspace is then deleted. A failed attempt marks the session `error` once it reaches `MAX_CONSECUTIVE_ERRORS`; the default of `1` avoids automatic agent reruns. Usage-limit failures are handled separately (see below) and don't count toward that.
2. **watching** — no workspace; a poller checks the PR every `POLL_INTERVAL` for merge/close, new feedback (conversation comments, inline review comments, review summaries — limited to the GitHub users in `PR_COMMENT_USERS` when configured, and ignoring codey's own hidden `<!-- codey -->` marker), and new commits (head SHA changed; codey's own commits are filtered out by committer identity). To avoid reopening once per line of a review, **inline review comments are debounced**: while any allowed inline comments are pending, the work unit waits until they've been quiet for 15 minutes (each new allowed inline comment resets the timer), then handles the whole batch — sweeping up any allowed conversation comments or commits that arrived in the meantime — in a single pass. Merge/close is still checked on every poll during that hold, so if the PR is closed or merged before the window elapses the session ends without addressing the pending comments. A lone allowed conversation comment or new commit, with no allowed inline comments pending, is acted on at the next poll as before.
3. **working (reopened)** — on new activity, the PR branch is re-cloned and the same agent conversation is resumed (`claude --resume`, `codex exec resume`, `grok --resume`, `opencode --session`, or `agy --conversation`). Comments are addressed (with code changes pushed if needed); external commits are reviewed with feedback only. A comment is weighed rather than obeyed (see **Feedback is weighed, not obeyed** above), so a turn that pushes back instead of changing code is a normal outcome: no commits, just the reply. The agent's reply is posted as a single PR comment with the agent's name in the footer, cursors (comment timestamp + head SHA) advance, and the workspace is deleted again.
4. **merged / closed** — the PR was merged or closed; the session ends and
   codey's remote `codey/{id}` branch is deleted. A provider failure leaves the
   cleanup pending and retries it up to three times on later poll ticks without
   reopening the session.

One-shot review sessions (comment triggers, the web UI, or `POST /api/review-sessions`) use a shorter lifecycle: `working -> reviewed | error`. They are displayed as sessions, but they do not enter the normal PR `watching` loop after the review is submitted.

## Persistence & restart recovery

Sessions are persisted through a `store.Store` interface; the concrete implementation is SQLite (`DATA_DIR/sessions.db`, WAL mode, each session stored as a JSON document keyed by id). Every coding-agent invocation also appends an `agent_runs` row containing its session and agent IDs, run kind, complete prompt, final output or error, cost, and timestamps. This diagnostic log includes failed runs and is written before downstream processing such as review-output parsing.

Session list and detail responses expose explicit summaries with `agent_run_count`, `total_cost_usd`, and `total_time_seconds`; they omit internal checkpoint payloads and conversation state. Run payloads are available separately at `GET /api/sessions/{id}/runs?limit=50&after_id=0`. The response contains `agent_runs` in execution order, `next_after_id`, and `has_more`; pass `next_after_id` as `after_id` for the next page. The default page size is 50 and the maximum is 100. The web UI fetches these pages when a session is expanded. Existing databases automatically backfill exact run durations for summary queries.

Swapping in another backend (Postgres, etc.) means implementing the interface in `internal/store`. On SIGINT or SIGTERM, codey stops accepting work, cancels active tasks, and waits up to 30 seconds for their checkpoints and process cleanup before closing the store. Closing an individual session cancels its task and removes its workspace after the worker exits. Git commands inherit the task context and have a two-minute timeout; GitHub requests have a 30-second timeout. On startup:

- An agent run interrupted by a usage limit or by `AGENT_TIMEOUT` is checkpointed with its run type and completion context. Its workspace is preserved, and codey resumes that conversation with a continuation prompt instead of replaying the original turn — after the limit refreshes, or on the next poll/rerun for a timeout. This works for initial implementations, issue turns, PR feedback, and one-shot reviews. A timeout still counts as one consecutive error on every attempt, whichever kind of turn it interrupts: below `MAX_CONSECUTIVE_ERRORS` the conversation is resumed automatically, and at the threshold the session lands in `error` with the checkpoint kept, so a manual rerun resumes it rather than starting over. If there was no resumable conversation ID or the workspace disappeared, codey safely falls back to the existing fresh-run path. Ordinary agent failures are not checkpointed: there is no half-finished turn to continue, so they retry fresh.
- codey names each new conversation itself (`--session-id` for Claude Code and Grok; Codex reports its thread ID and opencode its session ID on the first line of their streams), so the ID is known before or as the CLI starts. agy reports its conversation ID in its result envelope instead, so a fresh agy run killed before it prints leaves nothing to resume; a resumed agy run still carries the conversation id it was given. A run killed by its timeout — which prints nothing, since these CLIs report their session ID only when they finish — is therefore still resumable rather than lost.
- Once any agent turn finishes, its output is checkpointed before commit/review parsing and provider delivery. Restart recovery therefore finishes the stored output without invoking the agent again.
- Sessions interrupted mid-**work unit** without a continuation checkpoint go back to `watching`; cursors only advance on success, so the poller re-discovers and re-handles the same activity. If a crash lost the cursor update after a push, the committer-identity guard recognizes codey's own commits and just advances the cursor instead of re-reviewing them. Retryable push failures, such as network/provider outages, are retried from the same generated workspace with exponential backoff. For an ordinary push without a default-branch rebase, a non-fast-forward rejection (someone else pushed to the branch) is first answered by rebasing onto their commits, with the agent resolving conflicts, and pushing again; the head cursor is left at the head the turn was based on, so their commits still show up as new activity on the next poll and are reviewed as usual. Recognized non-retryable push failures (authorization or repository policy rejections, and a non-fast-forward the rebase could not get past) are surfaced in chat, then the cursors advance so codey waits for new activity instead of retrying the same rejected push forever — on whichever attempt the rejection lands, including a retry after a restart.
- One-shot review delivery still uses its hidden marker: if the review was submitted before a crash, recovery marks the session `reviewed` without submitting it again.
- Agent conversation history is stored by each agent CLI itself and referenced by the checkpointed session ID; the partial Git workspace remains under the session workspace path until continuation completes.

## Resource limits & concurrency

Coding agents share a provider token/usage budget, so two things are guarded:

- **Usage limits.** When an agent (Claude Code, Codex, Grok, opencode, agy) fails because it hit a usage/rate/token limit — or Claude Code reports that the organization disabled subscription access — codey recognizes it and *pauses every session on that agent* instead of marking them failed. The pause lasts until the limit is expected to refresh: the reset time the agent reports when it has one (Claude Code prints a reset time, e.g. `resets 7:30pm (America/New_York)`, which is parsed to the next occurrence of that time), otherwise `LIMIT_COOLDOWN`. A partial turn with a conversation ID and intact workspace resumes from its checkpoint once the pause lifts; otherwise the original activity is retried fresh. When an auto-selected agent hits one of these failures within five seconds of its first run starting, codey discards that attempt and immediately restarts the session fresh on another available agent; explicitly selected agents never switch. These failures don't count toward `MAX_CONSECUTIVE_ERRORS`.
- **Concurrency.** `MAX_CONCURRENCY` caps how many sessions run *per agent* at once, so a single agent's shared token budget isn't split across more sessions than can complete (which would make them all fail). Each agent has its own cap and its own pause, since their budgets are independent. Work that can't get a slot waits and is picked up on a later poll. Set it to `0` for no limit.

A new agent gets this for free by returning `*agent.LimitError` from `Run` when it detects a limit (see `internal/agent/limit.go`); the manager handles the pause/retry centrally.

## Layout

```
cmd/codey/          entrypoint: config loading, wiring, poll loop
internal/session/   domain types (Session, Status, Feedback, Event)
internal/store/     Store interface + SQLite implementation
internal/gitops/    git clone/branch/commit/push (token-redacting)
internal/hosting/   Provider interface + registry; GitHub (PRs + issue search)
internal/agent/     Agent interface + registry; Claude Code, Codex, Grok, opencode & agy; usage-limit detection
internal/notify/    Notifier interface + Discord channel; generic webhook
internal/manager/   session lifecycle orchestration; emits events; concurrency + usage-limit gate
internal/server/    HTTP API + embedded web UI (internal/server/web/)
internal/textutil/  shared text helpers (byte-bounded truncation for quoted bodies)
```

## Security notes

- Agents run unattended (Claude with `--dangerously-skip-permissions`, Codex with `--dangerously-bypass-approvals-and-sandbox`, Grok with `--yolo`, opencode with `--auto`, agy with `--dangerously-skip-permissions`) and will execute code from the cloned repository (builds, tests). Only point codey at repositories you trust, and prefer running it in a container or VM.
- Workspaces live under `DATA_DIR`. Clone and push use a credential-embedded remote URL, but before each agent turn codey rewrites `origin` to a credential-free URL so the token is not present in `.git/config` while the unsandboxed agent runs (and could be read via prompt injection). The token is re-embedded only when the server pushes, then the workspace is usually deleted. The token is also redacted from logs and error messages.
- The credentials codey itself holds (`GITHUB_TOKEN`, `DISCORD_WEBHOOK_URL`) are stripped from the environment of every agent subprocess, so an injected instruction can't pick them up — `gh` in particular reads `GITHUB_TOKEN` with no configuration. The rest of the environment is inherited, since agents build and test arbitrary repositories. This closes the environment channel only: a credential on disk (a git credential helper, a `gh` login of the host user) is still reachable, so run codey as a user that doesn't have them.
