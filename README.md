# go-ai-agent

A private Go REST service that runs an installed agent CLI for you:
**Claude Code**, or **opencode** as a second provider. A client creates a
conversation with its first prompt, picks a provider, model, effort level and
a server-defined permission profile, and polls for the result. Jobs keep
running after the client disconnects, and follow-up messages resume the same
native session.

Runs on **Ubuntu Desktop** and **macOS**. Every provider implements the same
`agent.Provider` interface (`internal/agent`) and lives in its own package
(`internal/agent/claude`, `internal/agent/opencode`); the scheduler, worker
and API only talk to that interface.

- API reference: [`docs/openapi.yaml`](docs/openapi.yaml) (OpenAPI 3.1, with examples)
- Design: the V1 plan this implements (sections referenced below)
- Verified on macOS with Claude Code 2.1.325; see [CLI flag status](#cli-flag-status)

## Contents

- [Quick start](#quick-start)
- [Using the API](#using-the-api)
- [Configuration](#configuration)
- [Providers and effort](#providers-and-effort)
- [Permission profiles and the browser](#permission-profiles-and-the-browser)
- [How it works](#how-it-works)
- [Admin commands](#admin-commands)
- [Production deployment](#production-deployment) (Ubuntu and macOS)
- [Recovery procedures](#recovery-procedures)
- [Development](#development)
- [CLI flag status](#cli-flag-status)
- [Limitations](#limitations)

## Quick start

Prerequisites: Go 1.24+, `make`, `openssl`, and either the Claude Code CLI
(logged in) or nothing at all if you use the bundled fake CLI.

```bash
make build                                     # bin/agent-server, changes nothing on the host
umask 077; echo "AGENT_API_TOKEN=$(openssl rand -hex 32)" > .env

FAKE_CLAUDE=1 make dev                         # try it without calling Claude
# or
make dev                                       # uses `claude` from PATH (or CLAUDE_BIN=...)
```

`make dev` (via `scripts/dev.sh`):

- creates `configs/config.local.yaml` on first run (git-ignored, never overwritten),
- creates `.data/` for the database and worker state, and a `general` workspace at
  `~/.local/share/agent-server-dev/workspace/general` (outside the repo, so the repo's
  own `.claude` settings and memory folder are not picked up; override with `AGENT_DEV_WORKSPACE`),
- loads the token from the environment or `.env` (must be `chmod 600`) without printing it,
- runs `check-cli` against the real CLI and warns about missing flags,
- starts the **worker** (without the token in its environment) and the **API** on `127.0.0.1:8080`,
- stops both on Ctrl-C. It installs nothing and changes no services.

Note: `FAKE_CLAUDE=1` only affects a newly generated config. Delete
`configs/config.local.yaml` to switch between the fake and the real CLI.

## Using the API

```bash
source .env
# 1. Start a session with its first prompt (returns 202 immediately)
curl -sS http://127.0.0.1:8080/sessions \
  -H "Authorization: Bearer $AGENT_API_TOKEN" -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: demo-1' \
  -d '{"provider":"claude","model":"sonnet","project":"general","permission_profile":"readonly","prompt":"Say hello and remember the code BLUE-472."}'
# {"session_id":"…","job_id":"…","status":"queued","provider":"claude","model":"sonnet"}

# 2. Poll every 3-5 s until status is completed/failed/cancelled/timed_out/interrupted
curl -sS http://127.0.0.1:8080/jobs/JOB_ID -H "Authorization: Bearer $AGENT_API_TOKEN"

# 3. Read the result
curl -sS http://127.0.0.1:8080/jobs/JOB_ID/result -H "Authorization: Bearer $AGENT_API_TOKEN"

# 4. Follow up in the same conversation
curl -sS http://127.0.0.1:8080/sessions/SESSION_ID/messages \
  -H "Authorization: Bearer $AGENT_API_TOKEN" -H 'Content-Type: application/json' \
  -d '{"prompt":"What was the code?"}'

# Cancel
curl -sS -X POST http://127.0.0.1:8080/jobs/JOB_ID/cancel -H "Authorization: Bearer $AGENT_API_TOKEN"
```

| Method | Route | Purpose |
|---|---|---|
| POST | /sessions | Create a conversation and queue its first prompt (atomic) |
| POST | /sessions/{id}/messages | Queue a follow-up prompt |
| GET | /sessions/{id} | Session metadata (no list endpoint by design) |
| GET | /jobs/{id} | Poll status and timestamps |
| GET | /jobs/{id}/result | Final answer, error, usage, duration (409 while pending) |
| POST | /jobs/{id}/cancel | Cancel (200 if terminal, 202 while terminating) |
| GET | /providers | Enabled providers and models |
| GET | /permission-profiles | Profile and project names |
| GET | /health | Liveness, public (no token) |
| GET | /ready | Database and CLI/worker readiness, auth required |

Status codes: 400 invalid input, 401 bad/missing token, 403 banned IP, 404
unknown ID, 409 not finished / blocked session / idempotency conflict, 413
body too large, 415 wrong content type, 429 rate limit or full queue, 503
provider unavailable. Errors are always `{"error":{"code":"…","message":"…"}}`.

**Idempotency:** the same `Idempotency-Key` and body return the original IDs
(header `Idempotent-Replayed: true`); a changed body returns 409. Keys are
retained for `storage.idempotency_retention` (24h default) and then purged.

## Providers and effort

| | Claude Code (`claude`) | opencode (`opencode`) |
|---|---|---|
| Status | Verified on macOS with CLI 2.1.325 | CLI behaviour checked on macOS with opencode 2.4.1 and Ollama Cloud |
| Command | `claude -p --output-format stream-json …` | `opencode run --standalone --format json …` |
| Models | Aliases: `opus`, `sonnet`, `haiku` | `provider/model` as `opencode models` prints it, e.g. `ollama-cloud/glm-5.3` |
| Native session | Server picks the UUID (`--session-id`), resumes with `--resume` | opencode reports `ses_…` on its first event; resumes with `--session` |
| Effort | `--effort low\|medium\|high\|xhigh\|max` | Model variant: `--model provider/model#high` |
| Permissions | Profile `claudecode_config` file (`--settings`, `dontAsk`) | Profile `opencode_config` JSON (`permission` rules) merged via `OPENCODE_CONFIG_CONTENT` |
| Browser | Claude in Chrome extension (`--chrome`) in your Chrome, tabs closed after the job | chrome-devtools-mcp starts a visible Chrome on a dedicated agent profile (or headless with a throwaway profile); it exits with the job, so no tabs stay open |
| Cost | Running session total; the server stores the per-job difference | Sum of each step's cost in the run |

**Effort.** `POST /sessions` takes an optional `"effort"`. It applies to every
job in that session and is stored with it (`GET /sessions/{id}` shows it).
Allowed values come from `providers.<name>.effort_levels`, and
`default_effort` fills it in when a client omits it. `GET /providers` lists
both. A value the server does not allow returns `400 UNKNOWN_EFFORT`. Which
levels a model really supports is up to the model: Claude Code's docs say
"available levels depend on the model".

```bash
curl -sS http://127.0.0.1:8080/sessions \
  -H "Authorization: Bearer $AGENT_API_TOKEN" -H 'Content-Type: application/json' \
  -d '{"provider":"claude","model":"opus","effort":"high","prompt":"Find the flaky test"}'
```

**Turning on opencode.** Install opencode 2.x on the execution account, log
in (`opencode auth login`, for example Ollama Cloud) or pass API keys through
`providers.opencode.extra_env`, then set `providers.opencode.enabled: true`
with model IDs exactly as `opencode models` prints them. Ollama Cloud models
use opencode's built-in `ollama-cloud` provider, so Ollama's `glm-5.3:cloud`
is `ollama-cloud/glm-5.3` (no local Ollama needed). Each profile needs an
`opencode_config` file to be usable with opencode (examples in
[`configs/opencode/`](configs/opencode)). Run `agent-server check-cli` after
installing or upgrading.

What the adapter does, based on real runs with opencode 2.4.1:

- It always passes `--standalone`. Plain `opencode run` hands the job to
  opencode's shared background service, which ignores the server's config:
  permission rules were not enforced in that mode.
- The profile's config is merged into `OPENCODE_CONFIG_CONTENT`, and the
  server forces `share: disabled`, `autoupdate: false` and the step limit
  (`max_steps`). Denied tools are removed from the agent's toolset, so
  nothing waits for an approval.
- The shipped profiles hide opencode's `execute` (Code Mode),
  `automation_*`, `opencode_*`, `generate_*` (image/video generation) and
  `skill` tools with a `tools` block. In a real test a read-only agent used
  the automation tool to store a scheduled automation and renamed its
  session; permission rules alone (`"automation": "deny"`) did not remove
  those tools, the `tools` block does. Keep it in any custom profile.
- Server jobs share your opencode database, because opencode keeps logins
  (such as the Ollama Cloud sign-in) there, so their sessions appear in your
  opencode session list. The optional `database` setting gives jobs their
  own database, but only for models that authenticate with API keys.
- opencode does not reject unknown or malformed config keys (it logs a
  warning at most), so check a new profile by asking the agent to list its
  tools.
- Effort goes into the model as a variant (`ollama-cloud/glm-5.3#high`).
- `--session` with an unknown `ses_…` ID silently starts a new session
  rather than failing, so a lost opencode session cannot be detected.
- With `isolate_user_config` (default) your `~/.config/opencode` is hidden
  from server runs and opencode does not read Claude Code's
  `~/.claude/CLAUDE.md` or skills. Logins live in the data directory and
  keep working.

**Browser with opencode.** opencode cannot use the Claude in Chrome
extension. `configs/opencode/browser.json` starts
[chrome-devtools-mcp](https://developer.chrome.com/docs/devtools/agents/get-started/configuration)
(pinned to 1.14.0) for each job with a **visible Chrome on a dedicated agent
profile** (`providers.opencode.browser_profile_dir`, default
`<workers.state_dir>/opencode-chrome-profile`):

- It is not your own Chrome profile: it does not see your tabs, history or
  sign-ins. Cookies, consent choices and sign-ins made in it persist between
  jobs, which helps with sites that block fresh headless browsers.
- It is driven over a pipe (no debugging port) and exits with the job, so its
  tabs cannot stay open. A window appears on the desktop while a job runs.
- One Chrome can use a profile at a time, so jobs using it run one after
  another (a waiting job counts against its timeout).
- `configs/opencode/browser-headless.json` keeps the earlier mode
  (`--isolated --headless`: a throwaway profile per job, no window) for
  machines without a desktop session.
- The agent can run JavaScript in the page (`evaluate_script`); add
  `--javascriptEvaluation=false` to the command to turn that off. The
  shipped browser profiles hide `upload_file` (it could send local files to
  a site). `take_screenshot` can save images to a path the model picks
  (seen under `$TMPDIR`); opencode's `edit: deny` does not cover MCP tools.
- Tested on macOS: funda.nl showed the listing on the first load, then
  answered later navigations with a reCAPTCHA, which the agent does not
  solve. Visiting the site once yourself with `--sign-in` (below) may help.

chrome-devtools-mcp can also attach to your own Chrome (`--autoConnect`), but
that mode is not shipped: it would act in your real tabs and accounts. Config
validation rejects an opencode browser profile without an `mcp` server, and
any MCP argument that would put Chrome's debugging port on a non-loopback
address (`--remote-debugging-address`, or a `--browserUrl`/`--wsEndpoint` to
another host).

**Setting up the browser on another machine** (macOS or Ubuntu Desktop):

```sh
make setup-browser            # or: scripts/setup-browser.sh --profile-dir DIR
scripts/setup-browser.sh --sign-in   # open the agent profile to accept cookie banners / sign in
```

The script checks Chrome and Node.js (and offers to install them, asking
first), downloads the pinned chrome-devtools-mcp into the npx cache, creates
the profile directory (mode 0700), and prints the Claude in Chrome extension
steps for the claude provider. It is safe to run again and changes nothing
global without asking. Then set `providers.opencode.browser_enabled: true`
(and `providers.claude.browser_enabled: true` for Claude), and point the
`browser` profile's `opencode_config` at `configs/opencode/browser.json`.
Close the `--sign-in` window before running browser jobs.

## Configuration

See [`configs/config.example.yaml`](configs/config.example.yaml). YAML holds
non-secret settings only; the token comes from `auth.token_env` (default
`AGENT_API_TOKEN`) or `auth.token_file` (must be `chmod 600`). Startup fails
on any invalid setting. Relative paths are resolved against the config
file's directory.

Clients can only choose **identifiers** the server knows: provider, model,
project and permission profile. They never send executable paths,
environment variables, flags or filesystem paths. Project directories are
canonicalized (symlinks resolved) at startup and re-checked by the worker
before every run.

Sessions store a fingerprint of their profile's policy file
(`policy_version`). If a profile is **removed**, its sessions fail closed
(`PROFILE_REVOKED`). If the policy file **changes**, the new policy applies
and a warning is logged.

## Permission profiles and the browser

Profiles map safe names to server-owned policy files: a Claude Code
settings file (`claudecode_config`, files in
[`configs/claudecode/`](configs/claudecode)) and an opencode config
(`opencode_config`, files in [`configs/opencode/`](configs/opencode)). A
profile works with a provider only if it sets that provider's key. The
Claude Code profiles:

- `readonly`: Read/Glob/Grep only; edits, Bash and web tools denied. The default.
- `development`: adds edits **inside the workspace only** (`Edit(./**)`) and a few vetted Bash commands (tests, git inspection).
- `browser`: enables `--chrome` and allows only Chrome tools.

Browser jobs close the tabs they used (`providers.claude.browser_close_tabs`,
on by default). The agent gets an extra system prompt
(`--append-system-prompt`) telling it to work only in its own tabs and close
them before answering. The adapter also watches the Chrome tool calls in the
stream; if any tab the job used is still open at the end, it resumes the same
session for a short cleanup turn that closes only those tab IDs. The job keeps
its original answer, and the cleanup turn's cost is added to the job. Your
other tabs and Chrome itself are never closed. Failures are logged and do not
fail the job.

Every profile sets `autoMemoryEnabled: false` and
`permissions.blockReadsOutsideWorkingDirectories: true`, and denies reads of
`~/.claude`, `~/.ssh` and similar folders. The adapter also sets
`CLAUDE_CODE_DISABLE_AUTO_MEMORY=1`, so runs never read or write memory under
`~/.claude`.

Important caveats from the plan (section 10):

- Allow rules are pre-approvals, **not a sandbox**. Running tests executes repository code. Use trusted projects only.
- Check inherited user/project settings, hooks and MCP servers on the execution account.
- The Chrome tool names in `browser.json` are the `mcp__claude-in-chrome__*` names observed on CLI 2.1.325. `tabs_close_mcp` must stay allowed for tab cleanup to work.
- Chrome extension permissions are separate from CLI permissions. Use a dedicated Chrome profile and limited accounts. The extension can reach other authorized tabs.
- Browser jobs are serialized (`workers.max_browser_jobs: 1`). Approvals, logins and CAPTCHAs make a job fail or time out; there is no approval API in V1.

## How it works

```
client ─HTTPS─> Caddy ─> agent-server serve (API, SQLite, scheduler)
                                   │ Unix socket (one connection per job)
                                   v
                         agent-server worker ─> claude -p … (own process group)
                                                   └─> Chrome extension (desktop session)
```

- **API** (`internal/api`, `internal/auth`): strict JSON, size caps, bearer auth, persistent bans, rate limits. The API is the only database writer.
- **Scheduler** (`internal/job`): atomically claims the oldest eligible job in SQLite. One job per session (FIFO), one per workspace, one browser job at a time; blocked groups are skipped, not waited on. Polling backs up the in-memory wake-up signal. Job contexts come from the service lifecycle, never the HTTP request.
- **Worker** (`internal/worker`): listens on a permission-restricted Unix socket, checks the peer UID (`SO_PEERCRED` on Linux, `LOCAL_PEERCRED` on macOS), caps message sizes and only executes structured requests that it re-validates against its own config. There is no generic command method. It never sees the API token or database. If `workers.socket` is empty, jobs run inside the API process instead (handy for single-account local use).
- **Providers** (`internal/agent`): the `Provider` interface (`Name`, `Capabilities`, `Health`, `Execute`) with provider-neutral request and result types. Shared helpers (environment allowlist, request re-validation, raw output, diagnostics clean-up) live in `internal/agent/cliutil`.
- **opencode adapter** (`internal/agent/opencode`): runs `opencode run --format json`, merges the profile's config with forced server keys into `OPENCODE_CONFIG_CONTENT`, records the `ses_…` ID from the first event, and sums step costs and tokens.
- **Claude adapter** (`internal/agent/claude`): builds argv as a slice (no shell), writes the prompt to stdin, sets the workspace as working directory, passes an environment allowlist (never the API token), parses `stream-json`, persists the native session ID as soon as `system/init` arrives, and normalizes errors.
- **Processes** (`internal/process`): each CLI runs in its own process group. Cancel/timeout sends SIGTERM to the group, then SIGKILL after `termination_grace`. Stray descendants are cleaned up after the leader exits. stdout/stderr are drained concurrently with total and per-line caps (no 64 KiB Scanner limit). On Linux, `Pdeathsig` kills the CLI if the worker dies; on both OSes a process-group registry in `workers.state_dir` terminates orphans at the next startup. Chrome is never in a job's process group.

### Job states

`queued → running → completed | failed | cancelled | timed_out | interrupted`, with
`cancelling` while a cancel is in progress. Terminal states are never
overwritten; when completion and cancellation race, the first committed
terminal state wins.

**Native sessions.** Each session reserves a native UUID (`--session-id`).
Only after the CLI confirms it does the next job use `--resume`. If a job ran
but the native session was never confirmed, or the CLI no longer has the
session, the session is **blocked** so history is never silently invented.

**Restarts.** On startup the API terminates orphaned agent processes (in
in-process mode), marks running/cancelling jobs `interrupted`, and blocks
their sessions. Queued jobs and confirmed native IDs are kept. Interrupted
work is never retried automatically: external side effects are not
exactly-once.

## Admin commands

Local commands, protected by OS file permissions (no HTTP routes):

```bash
agent-server check-config --config FILE      # validate config, check the token is available
agent-server check-cli    --config FILE      # compare `claude --help` with the flags the adapter uses
agent-server bans list | remove <ip> | clear --config FILE
agent-server sessions blocked --config FILE
agent-server sessions resolve <session-id> [--new-native] --config FILE
agent-server backup <dest.db> --config FILE  # consistent copy (VACUUM INTO)
agent-server version
```

## Production deployment

Do not expose the service before HTTPS, account separation and the firewall
work. Consider LAN-only access first. Two accounts:

| Account | Runs | Owns |
|---|---|---|
| `agent-api` | `agent-server serve` | token, SQLite, raw outputs |
| `agent` (desktop user) | `agent-server worker` | Claude login, Chrome profile, workspaces |

Both use one non-secret config file; only `agent-api` can read the token.
Set `workers.allowed_peer_uids` to the UID of `agent-api` and put both
accounts in a shared `agent-ipc` group for the socket directory.

### Ubuntu Desktop

```bash
make build && sudo make install PREFIX=/opt/agent-server
sudo useradd --system --home /var/lib/agent-server --shell /usr/sbin/nologin agent-api
sudo groupadd agent-ipc && sudo usermod -aG agent-ipc agent-api && sudo usermod -aG agent-ipc agent
sudo install -d -m 0750 -o agent-api -g agent-api /var/lib/agent-server
sudo install -d -m 0755 /etc/agent-server /etc/agent-server/claudecode /etc/agent-server/opencode
sudo cp configs/config.example.yaml /etc/agent-server/config.yaml   # then edit
sudo cp configs/claudecode/*.json /etc/agent-server/claudecode/
sudo cp configs/opencode/*.json /etc/agent-server/opencode/
echo "AGENT_API_TOKEN=$(openssl rand -hex 32)" | sudo install -m 0600 -o agent-api /dev/stdin /etc/agent-server/server.env
make install-service     # systemd unit + tmpfiles for /run/agent-server; prints the remaining steps
```

The worker is a **systemd user unit** for the desktop user
(`deploy/linux/agent-worker.service`, bound to `graphical-session.target`)
so it shares Chrome's HOME and display. Verify the GUI variables and target
on your Ubuntu version. Caddy: `deploy/Caddyfile`. Disable suspend if the
machine must stay reachable.

### macOS

```bash
make build && sudo make install PREFIX=/usr/local/agent-server
# create agent-api (System Settings or dscl) and an agent-ipc group containing agent-api and agent
sudo install -d -m 0750 -o agent-api /usr/local/var/agent-server
sudo install -d -m 2770 -o agent -g agent-ipc /usr/local/var/run/agent-server
sudo install -d -m 0755 /usr/local/etc/agent-server/claudecode
sudo cp configs/config.example.yaml /usr/local/etc/agent-server/config.yaml   # edit paths, set auth.token_file
openssl rand -hex 32 | sudo install -m 0600 -o agent-api /dev/stdin /usr/local/etc/agent-server/token
make install-service     # LaunchDaemon for the API; prints LaunchAgent steps for the worker
```

macOS notes: launchd has no `EnvironmentFile`, so use `auth.token_file`.
Unix socket paths are limited to 103 bytes (config validation checks this).
There is no `Pdeathsig`; orphaned CLI processes are terminated through the
process-group registry when the worker restarts. The worker LaunchAgent runs
in the `Aqua` session so the Chrome extension is reachable. Use
`caffeinate` or Energy settings to prevent sleep.

### Operations

- **Logs** are structured (`log/slog`, JSON by default). Prompts, tokens and answers are never logged.
- **Token rotation**: write a new token, restart the API, update clients.
- **Backups**: `agent-server backup` for SQLite; back up Claude's session data (`~/.claude`) under the execution account separately, with restricted access.
- **Raw output** (`storage.save_raw_output`) can contain secrets. It is off by default; files are `0600`. Define a retention policy before enabling it.
- **CLI updates**: run `agent-server check-cli` after every Claude Code update.

## Recovery procedures

- **Session blocked after a restart** (`interrupted` job): check whether the interrupted task's side effects happened, then `agent-server sessions resolve <id>`. Queued jobs resume the existing native session.
- **Native session never confirmed** or `SESSION_NOT_FOUND`: `agent-server sessions resolve <id> --new-native` starts a fresh Claude session (earlier history is not carried over), or abandon the session.
- **Locked out by a ban**: `agent-server bans list`, then `bans remove <ip>`.
- **Worker down**: `/ready` returns 503 and submissions return 503 `PROVIDER_UNAVAILABLE`; running jobs whose IPC connection drops are terminated by the worker and recorded as failed.

## Development

```bash
make test        # go test -race ./... (builds the fake CLI automatically)
make lint        # go vet + gofmt check + golangci-lint if installed
make fake-claude # bin/fakeclaude
make help
```

The fake CLI (`tests/fixtures/fakeclaude`) reads stdin, emits stream-json,
remembers sessions for `--resume`, and takes directives inside the prompt
(`FAKE_SLEEP=2s`, `FAKE_EXIT=3`, `FAKE_NO_RESULT`, `FAKE_BIGLINE=n`,
`FAKE_CHILD`, `FAKE_IGNORE_TERM`, …) to exercise failures.

Layout:

```
cmd/server/            entrypoint and admin subcommands
internal/agent/        provider interface and registry
internal/agent/claude/ argument builder, stream-json parser, error mapping
internal/api/          routes, validation, response types
internal/auth/         token, bans, rate limits, client IP
internal/job/          scheduler, state machine, locks
internal/process/      process groups, bounded output (Linux + macOS)
internal/storage/      SQLite repositories
internal/worker/       execution worker and IPC
internal/config/       typed config and validation
migrations/            embedded SQL migrations
configs/               example config and permission profiles
deploy/linux/, deploy/macos/, deploy/Caddyfile
docs/openapi.yaml
```

## CLI flag status

Checked on macOS with Claude Code **2.1.325** (`make test`, `make lint` and the
acceptance flow all passed with the real CLI):

| Flag | Status |
|---|---|
| `-p`, `--session-id`, `--resume`, `--model`, `--output-format stream-json`, `--verbose`, `--permission-mode dontAsk`, `--settings`, `--no-chrome` | Confirmed in real runs |
| `--max-turns` | Confirmed working, but **not listed in `--help`**; `check-cli` notes it instead of failing |
| `--setting-sources project,local`, `--strict-mcp-config`, `--tools` | Confirmed: removes user hooks, plugins, MCP servers and extra tools (Task, Skill, Cron…) |
| `--bare` | Works only with `ANTHROPIC_API_KEY`; with a subscription login it fails "Not logged in". Off by default, and config validation enforces the key |
| `--chrome` | Confirmed in a real browser job on macOS |
| `--append-system-prompt` | Listed in `--help`; used for browser jobs, not yet checked in a real run (unverified) |
| `--effort` | In the CLI reference (`low`, `medium`, `high`, `xhigh`, `max`); not yet checked in a real run (unverified) |

Observed stream-json behaviour the adapter handles: hook events
(`system/hook_started`, `system/hook_response`) can arrive **before**
`system/init`, and `total_cost_usd` is a **running total** for the native
session, so the server stores the difference as each job's `cost_usd`
(`providers.claude.cost_reporting`). `--continue` and
`--dangerously-skip-permissions` are never used. `agent-server check-cli`
compares the flags in use with `claude --help` after every CLI update.

### Isolating server runs from the execution account

Without isolation, a run inherits the account's user-level setup: SessionStart
hooks, auto-memory, plugins, MCP servers and skills, plus tools such as Task,
Skill or CronCreate that a deny list does not cover. The defaults pass
`--setting-sources project,local` and `--strict-mcp-config`, and each profile's
`tools:` list is passed as `--tools`, so the agent only sees the tools you
list. Use a dedicated execution account with a minimal `~/.claude` setup in
production as well.

## Limitations

- The queue is durable, but external side effects are not exactly-once.
- A completed browser job reports what the agent said; the server does not verify the external action.
- Shared NAT can lock out legitimate users after a ban; rotating IPs can evade bans. Bans supplement a strong token.
- Windows is not supported.
