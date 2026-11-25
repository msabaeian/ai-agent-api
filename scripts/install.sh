#!/usr/bin/env bash
# Install the agent-server binary to PREFIX/bin. Works on Ubuntu and macOS.
# Never creates or overwrites configuration, secrets or services.
# Usage: scripts/install.sh <binary> <prefix>
set -euo pipefail
BIN="${1:?binary path required}"
PREFIX="${2:?install prefix required}"
[[ -x "$BIN" ]] || { echo "install.sh: $BIN not found; run make build" >&2; exit 1; }

install -d "$PREFIX/bin"
install -m 0755 "$BIN" "$PREFIX/bin/agent-server"

SHARE="$PREFIX/share/agent-server"
install -d "$SHARE/permissions" "$SHARE/opencode"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# Reference copies only; existing files are left untouched.
for f in configs/config.example.yaml configs/permissions/*.json configs/opencode/*.json; do
  dest="$SHARE/${f#configs/}"
  [[ -e "$dest" ]] || install -m 0644 "$ROOT/$f" "$dest"
done
echo "Installed agent-server to $PREFIX/bin/agent-server"
echo "Example configuration: $SHARE/config.example.yaml"
