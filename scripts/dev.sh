#!/usr/bin/env bash
# Run the API and the execution worker locally (Ubuntu Desktop or macOS).
#
# - Binds only to 127.0.0.1; installs nothing and changes no global services.
# - Creates configs/config.local.yaml on first run (never overwrites it).
# - Loads AGENT_API_TOKEN from the environment or from .env (must be chmod 600).
# - FAKE_CLAUDE=1 uses the bundled fake CLI instead of the real claude.
# - AGENT_DEV_WORKSPACE overrides the agent workspace
#   (default ~/.local/share/agent-server-dev/workspace/general, outside the repo).
# - Stops both processes on Ctrl-C.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
CONFIG="${CONFIG:-configs/config.local.yaml}"
BIN="$ROOT/bin/agent-server"
DATA="$ROOT/.data"

die() { echo "dev.sh: $*" >&2; exit 1; }
perm_of() { stat -c '%a' "$1" 2>/dev/null || stat -f '%Lp' "$1"; }

command -v go >/dev/null || die "Go is not installed (need Go 1.24+)"
[[ -x "$BIN" ]] || die "missing $BIN; run 'make build' first"

if [[ "${FAKE_CLAUDE:-0}" == "1" ]]; then
  make -s fake-claude
  CLAUDE_BIN="$ROOT/bin/fakeclaude"
  export FAKE_CLAUDE_STATE="$DATA/fake-claude"
else
  CLAUDE_BIN="${CLAUDE_BIN:-$(command -v claude || true)}"
  [[ -n "$CLAUDE_BIN" ]] || die "claude CLI not found in PATH (set CLAUDE_BIN, or use FAKE_CLAUDE=1)"
fi

# The agent workspace lives outside this repository so the CLI does not pick
# up the repo's .claude settings or its per-repo memory folder.
WORKSPACE="${AGENT_DEV_WORKSPACE:-$HOME/.local/share/agent-server-dev/workspace/general}"
mkdir -p "$DATA/raw" "$DATA/worker-state" "$WORKSPACE"
chmod 700 "$DATA"

# Unix socket paths are limited (103 bytes on macOS). Fall back to a short
# private directory when the repo path is long.
SOCK="$DATA/worker.sock"
if (( ${#SOCK} > 100 )); then
  SOCK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/agentsrv.XXXXXX")"
  SOCK="$SOCK_DIR/worker.sock"
fi

if [[ ! -f "$CONFIG" ]]; then
  echo "Creating $CONFIG (edit it to add projects; it is git-ignored)"
  cat > "$CONFIG" <<YAML
server:
  host: 127.0.0.1
  port: ${PORT:-8080}
auth:
  token_env: AGENT_API_TOKEN
database:
  path: $DATA/server.db
workers:
  concurrency: 2
  socket: $SOCK
  socket_mode: 0600
  state_dir: $DATA/worker-state
providers:
  claude:
    executable: $CLAUDE_BIN
    default_model: sonnet
    allowed_models: [opus, sonnet, haiku]
    browser_enabled: false
    # Keep your own user-level hooks, plugins, MCP servers and memory out of server runs.
    setting_sources: project,local
    strict_mcp_config: true
    disable_auto_memory: true
    # Browser jobs close the Chrome tabs they used when they finish.
    browser_close_tabs: true
    effort_levels: [low, medium, high, xhigh, max]
  # Second provider. Set enabled: true after installing opencode and logging
  # in (opencode auth login); use models listed by \`opencode models\`.
  opencode:
    enabled: false
    executable: opencode
    default_model: ollama-cloud/glm-5.3
    allowed_models: [ollama-cloud/glm-5.3, ollama-cloud/deepseek-v4.1-flash, ollama-cloud/hy4]
    browser_enabled: false
projects:
  general: $WORKSPACE
permission_profiles:
  readonly:
    claudecode_config: $ROOT/configs/claudecode/readonly.json
    opencode_config: $ROOT/configs/opencode/readonly.json
    browser: false
    tools: [Read, Glob, Grep]
  development:
    claudecode_config: $ROOT/configs/claudecode/development.json
    opencode_config: $ROOT/configs/opencode/development.json
    browser: false
    tools: [Read, Glob, Grep, Edit, Write, Bash]
  browser:
    claudecode_config: $ROOT/configs/claudecode/browser.json
    opencode_config: $ROOT/configs/opencode/browser.json
    browser: true
defaults:
  project: general
  permission_profile: readonly
storage:
  save_raw_output: false
  raw_output_dir: $DATA/raw
YAML
  chmod 600 "$CONFIG"
elif [[ "${FAKE_CLAUDE:-0}" == "1" ]] && ! grep -q "fakeclaude" "$CONFIG"; then
  echo "note: $CONFIG does not point at bin/fakeclaude; FAKE_CLAUDE only affects a newly generated config" >&2
fi

if [[ -z "${AGENT_API_TOKEN:-}" && -f .env ]]; then
  p="$(perm_of .env)"
  [[ "$p" == "600" || "$p" == "400" ]] || die ".env must be chmod 600 (is $p)"
  set -a; # shellcheck disable=SC1091
  source .env; set +a
fi
[[ -n "${AGENT_API_TOKEN:-}" ]] || die "AGENT_API_TOKEN is not set. Run: umask 077; echo \"AGENT_API_TOKEN=\$(openssl rand -hex 32)\" > .env"

"$BIN" check-config --config "$CONFIG" >/dev/null
if [[ "${FAKE_CLAUDE:-0}" != "1" ]]; then
  "$BIN" check-cli --config "$CONFIG" || echo "dev.sh: warning: check-cli reported problems (see above)" >&2
fi

pids=()
cleanup() {
  trap - INT TERM EXIT
  for pid in "${pids[@]}"; do kill -TERM "$pid" 2>/dev/null || true; done
  wait 2>/dev/null || true
  if [[ -n "${SOCK_DIR:-}" ]]; then rm -rf -- "$SOCK_DIR"; fi
  return 0
}
trap 'cleanup; exit 0' INT TERM
trap cleanup EXIT

# The worker never needs the API token.
env -u AGENT_API_TOKEN "$BIN" worker --config "$CONFIG" --log-format text &
pids+=($!)
for _ in $(seq 1 50); do [[ -S "$SOCK" ]] && break; sleep 0.1; done
[[ -S "$SOCK" ]] || die "worker did not create its socket"

"$BIN" serve --config "$CONFIG" --log-format text &
pids+=($!)

echo "agent-server running on http://127.0.0.1:${PORT:-8080} (Ctrl-C to stop)"
# Portable across bash 3.2 (macOS) and newer: stop when either process exits.
while kill -0 "${pids[0]}" 2>/dev/null && kill -0 "${pids[1]}" 2>/dev/null; do sleep 1; done
echo "dev.sh: a process exited; stopping" >&2
