#!/usr/bin/env bash
# Prepare this machine (macOS or Ubuntu Desktop) for browser jobs.
#
#   scripts/setup-browser.sh [--profile-dir DIR] [--sign-in] [--yes]
#   make setup-browser                 # same, with the defaults
#
# What it does (safe to run again; nothing global changes without a prompt):
#   1. Checks Google Chrome and Node.js (npx). If one is missing it prints how
#      to install it and, only if you answer yes, runs the installer.
#   2. Downloads the pinned chrome-devtools-mcp into the npx cache (asks first).
#   3. Creates the dedicated Chrome profile directory for opencode browser jobs
#      (mode 0700). It is separate from your own Chrome profile.
#   4. With --sign-in, opens Chrome on that profile so you can accept cookie
#      banners or sign in to sites the agent should use. Close that window
#      before running browser jobs: one profile can be open in one Chrome only.
#   5. Checks the Claude Code CLI and prints the Claude in Chrome extension
#      steps for the claude provider.
#
# Options:
#   --profile-dir DIR  profile directory; must match
#                      providers.opencode.browser_profile_dir in your config.
#                      Default: .data/worker-state/opencode-chrome-profile in
#                      this repo (what `make dev` uses).
#   --sign-in          open Chrome on the profile when done (see step 4).
#   --yes              answer yes to every prompt (for unattended setup).
set -euo pipefail

MCP_VERSION="1.14.0"   # keep in sync with configs/opencode/browser*.json
NODE_MIN_MAJOR=20

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PROFILE_DIR="$ROOT/.data/worker-state/opencode-chrome-profile"
SIGN_IN=0
YES=0
while [[ $# -gt 0 ]]; do
  case "$1" in
    --profile-dir) PROFILE_DIR="$2"; shift 2 ;;
    --sign-in) SIGN_IN=1; shift ;;
    --yes|-y) YES=1; shift ;;
    -h|--help) sed -n '2,27p' "$0"; exit 0 ;;
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
done

OS="$(uname -s)"
ok()   { printf '  \033[32mok\033[0m    %s\n' "$*"; }
warn() { printf '  \033[33mtodo\033[0m  %s\n' "$*"; }
ask() {
  [[ $YES -eq 1 ]] && return 0
  [[ -t 0 ]] || return 1
  read -r -p "  $1 [y/N] " reply
  [[ "$reply" =~ ^[Yy]$ ]]
}

echo "== Google Chrome"
CHROME=""
case "$OS" in
  Darwin)
    for app in "/Applications/Google Chrome.app" "$HOME/Applications/Google Chrome.app"; do
      [[ -d "$app" ]] && CHROME="$app/Contents/MacOS/Google Chrome" && break
    done
    if [[ -z "$CHROME" ]]; then
      warn "Chrome not found. Install it from https://www.google.com/chrome/ or with Homebrew."
      if command -v brew >/dev/null && ask "Run 'brew install --cask google-chrome' now?"; then
        brew install --cask google-chrome
        CHROME="/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
      fi
    fi
    ;;
  Linux)
    for c in google-chrome google-chrome-stable; do
      command -v "$c" >/dev/null && CHROME="$(command -v "$c")" && break
    done
    if [[ -z "$CHROME" ]]; then
      warn "Chrome not found. chrome-devtools-mcp needs Google Chrome (stable), not Chromium from snap."
      echo "        Install: wget https://dl.google.com/linux/direct/google-chrome-stable_current_amd64.deb"
      echo "                 sudo apt install ./google-chrome-stable_current_amd64.deb"
      if [[ "$(uname -m)" == "x86_64" ]] && ask "Download and install it now (uses sudo apt)?"; then
        tmp="$(mktemp -d)"
        (cd "$tmp" && curl -fsSLO https://dl.google.com/linux/direct/google-chrome-stable_current_amd64.deb &&
          sudo apt install -y ./google-chrome-stable_current_amd64.deb)
        CHROME="$(command -v google-chrome || true)"
      fi
    fi
    if [[ -z "${DISPLAY:-}${WAYLAND_DISPLAY:-}" ]]; then
      warn "No graphical session here. The visible browser profile needs a desktop session;"
      echo "        on a machine without one use configs/opencode/browser-headless.json instead."
    fi
    ;;
  *) echo "unsupported OS: $OS" >&2; exit 1 ;;
esac
[[ -n "$CHROME" ]] && ok "Chrome: $("$CHROME" --version 2>/dev/null || echo "$CHROME")"

echo "== Node.js"
if command -v node >/dev/null && command -v npx >/dev/null; then
  major="$(node -p 'process.versions.node.split(".")[0]')"
  if (( major >= NODE_MIN_MAJOR )); then
    ok "node $(node --version)"
  else
    warn "node $(node --version) is too old; chrome-devtools-mcp needs Node $NODE_MIN_MAJOR or newer."
  fi
else
  warn "Node.js not found. Install the current LTS from https://nodejs.org/"
  [[ "$OS" == "Darwin" ]] && echo "        or: brew install node"
  [[ "$OS" == "Linux" ]] && echo "        or: sudo apt install nodejs npm (check the version: Ubuntu's may be too old)"
  if [[ "$OS" == "Darwin" ]] && command -v brew >/dev/null && ask "Run 'brew install node' now?"; then
    brew install node
  fi
fi

echo "== chrome-devtools-mcp $MCP_VERSION"
if command -v npx >/dev/null; then
  if v="$(npx --no-install "chrome-devtools-mcp@$MCP_VERSION" --version 2>/dev/null)"; then
    ok "already in the npx cache ($v)"
  elif ask "Download chrome-devtools-mcp@$MCP_VERSION into the npx cache now?"; then
    v="$(npx -y "chrome-devtools-mcp@$MCP_VERSION" --version)" && ok "downloaded ($v)"
  else
    warn "not downloaded; the first browser job will download it"
  fi
else
  warn "skipped (no npx)"
fi

echo "== Dedicated Chrome profile for opencode"
if [[ -d "$PROFILE_DIR" ]]; then
  ok "exists: $PROFILE_DIR"
else
  mkdir -p "$PROFILE_DIR" && ok "created: $PROFILE_DIR"
fi
chmod 700 "$PROFILE_DIR"
echo "        Config: providers.opencode.browser_profile_dir: $PROFILE_DIR"
echo "        and the browser profile's opencode_config: $ROOT/configs/opencode/browser.json"

echo "== Claude Code (claude provider)"
if command -v claude >/dev/null; then
  ok "claude $(claude --version 2>/dev/null | head -1)"
else
  warn "claude CLI not found: https://docs.claude.com/en/docs/claude-code/setup"
fi
cat <<'EOF'
        Claude browser jobs use the Claude in Chrome extension in your own
        Chrome (the opencode profile above is not involved):
          1. In your normal Chrome, install "Claude in Chrome" from the Chrome
             Web Store and sign in with the same Claude account as the CLI.
          2. Run `claude --chrome` once in a terminal and check that it connects.
          3. Set providers.claude.browser_enabled: true in your config.
        Prefer a dedicated Chrome profile with limited accounts for this.
EOF

if [[ $SIGN_IN -eq 1 ]]; then
  echo "== Opening Chrome on the opencode profile"
  if [[ -z "$CHROME" ]]; then
    warn "no Chrome to open"
  elif pgrep -f -- "--user-data-dir=$PROFILE_DIR" >/dev/null; then
    warn "a Chrome is already using this profile (a running browser job?); try again later"
  else
    echo "        Accept cookie banners / sign in where needed, then close the window."
    "$CHROME" --user-data-dir="$PROFILE_DIR" --no-first-run --no-default-browser-check >/dev/null 2>&1 &
    disown || true
  fi
fi
echo "Done."
