#!/usr/bin/env bash
# Install service definitions for production. Explicit step, separate from
# `make install`. Existing files are never overwritten.
#
#   Ubuntu: systemd system unit for the API (user agent-api) and a systemd
#           user unit for the worker (graphical desktop user, e.g. agent).
#   macOS:  LaunchDaemon for the API and LaunchAgent for the worker.
#
# Review the files under deploy/ first and adjust users and paths.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
copy() { # src dest mode
  if [[ -e "$2" ]]; then echo "exists, skipped: $2"; else sudo install -m "$3" "$1" "$2"; echo "installed: $2"; fi
}

case "$(uname -s)" in
  Linux)
    copy "$ROOT/deploy/linux/agent-server.service" /etc/systemd/system/agent-server.service 0644
    copy "$ROOT/deploy/linux/agent-server.tmpfiles" /etc/tmpfiles.d/agent-server.conf 0644
    sudo systemd-tmpfiles --create /etc/tmpfiles.d/agent-server.conf || true
    sudo systemctl daemon-reload
    cat <<MSG

Next steps (Ubuntu):
  1. Create accounts/groups (see README "Production deployment"), config in
     /etc/agent-server/config.yaml and the token in /etc/agent-server/server.env (chmod 600, owner agent-api).
  2. As the desktop user 'agent':
       mkdir -p ~/.config/systemd/user
       cp $ROOT/deploy/linux/agent-worker.service ~/.config/systemd/user/
       systemctl --user daemon-reload && systemctl --user enable --now agent-worker
  3. sudo systemctl enable --now agent-server
MSG
    ;;
  Darwin)
    copy "$ROOT/deploy/macos/com.agentserver.api.plist" /Library/LaunchDaemons/com.agentserver.api.plist 0644
    sudo mkdir -p /usr/local/var/log/agent-server
    cat <<MSG

Next steps (macOS):
  1. Create accounts/groups (see README "Production deployment"), config in
     /usr/local/etc/agent-server/config.yaml, token file /usr/local/etc/agent-server/token (chmod 600, owner agent-api).
  2. Logged in as the desktop user 'agent':
       mkdir -p ~/Library/LaunchAgents
       cp $ROOT/deploy/macos/com.agentserver.worker.plist ~/Library/LaunchAgents/
       launchctl bootstrap gui/\$(id -u) ~/Library/LaunchAgents/com.agentserver.worker.plist
  3. sudo launchctl bootstrap system /Library/LaunchDaemons/com.agentserver.api.plist
MSG
    ;;
  *) echo "unsupported OS: $(uname -s)" >&2; exit 1 ;;
esac
