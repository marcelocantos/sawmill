#!/bin/sh
# Render the Supervisor program and transfer the shared MCP port from
# Homebrew's launchd service to supervisord.
set -eu

REPO="$(CDPATH='' cd "$(dirname "$0")/.." && pwd)"
CONF_DIR="${SUPERVISOR_CONF_DIR:-/opt/homebrew/etc/supervisor.d}"
DEST="$CONF_DIR/sawmill.ini"

if [ -z "${HOME:-}" ]; then
  HOME="$(eval echo ~"$(id -un)")"
  export HOME
fi

if [ "${SUPERVISOR_SKIP_CTL:-}" != 1 ]; then
  if ! command -v supervisorctl >/dev/null 2>&1; then
    echo "supervisorctl is required to activate $DEST" >&2
    exit 1
  fi
  # Check control access before unloading the service that owns the port.
  supervisorctl pid >/dev/null
fi

mkdir -p "$CONF_DIR" "$HOME/.local/var/log"
tmp="$(mktemp "$CONF_DIR/.sawmill.XXXXXX")"
trap 'rm -f "$tmp"' EXIT HUP INT TERM
sed "s|@REPO@|$REPO|g" "$REPO/supervisor/sawmill.ini" > "$tmp"
chmod 644 "$tmp"
mv "$tmp" "$DEST"
echo "rendered $DEST"

if [ "${SUPERVISOR_SKIP_CTL:-}" = 1 ]; then
  exit 0
fi

# Unload launchd first: its KeepAlive job would reclaim the port on restart.
if command -v brew >/dev/null 2>&1; then
  brew services stop sawmill
fi
if command -v launchctl >/dev/null 2>&1; then
  launchctl bootout "gui/$(id -u)/homebrew.mxcl.sawmill" 2>/dev/null || true
fi

# Do not kill an unrelated listener. If one remains, report it and let the
# operator decide how to free the port.
if command -v lsof >/dev/null 2>&1; then
  holder="$(lsof -nP -iTCP:8765 -sTCP:LISTEN -t 2>/dev/null || true)"
  if [ -n "$holder" ]; then
    echo "sawmill: port 8765 is still held by PID $holder" >&2
    exit 1
  fi
fi

supervisorctl reread
supervisorctl update sawmill
supervisorctl restart sawmill
supervisorctl status sawmill
