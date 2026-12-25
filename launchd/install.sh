#!/bin/sh
# Install the sawmill LaunchAgent: render launchd/com.marcelocantos.sawmill.plist into
# ~/Library/LaunchAgents and (re)load it in the user's GUI domain. launchd
# runs the program directly, so macOS privacy prompts (TCC) name it rather
# than a supervisor. If an old supervisord program of the same name exists,
# this stops it and removes its config first.
#
#   LAUNCHD_SKIP_LOAD=1  render only; do not touch launchd or supervisord
set -eu

NAME=sawmill
LABEL=com.marcelocantos.sawmill
REPO="$(CDPATH='' cd "$(dirname "$0")/.." && pwd)"
: "${HOME:?HOME is not set}"
AGENTS="$HOME/Library/LaunchAgents"
DEST="$AGENTS/$LABEL.plist"
DOMAIN="gui/$(id -u)"

mkdir -p "$AGENTS" "$HOME/.local/var/log"
tmp="$(mktemp "$AGENTS/.$LABEL.XXXXXX")"
trap 'rm -f "$tmp"' EXIT HUP INT TERM
sed -e "s|@REPO@|$REPO|g" -e "s|@HOME@|$HOME|g" -e "s|@USER@|$(id -un)|g" \
  "$REPO/launchd/$LABEL.plist" > "$tmp"
plutil -lint "$tmp" >/dev/null
chmod 644 "$tmp"
mv "$tmp" "$DEST"
echo "rendered $DEST"

if [ "${LAUNCHD_SKIP_LOAD:-}" = 1 ]; then
  exit 0
fi

old=/opt/homebrew/etc/supervisor.d/$NAME.ini
if [ -f "$old" ]; then
  if command -v supervisorctl >/dev/null 2>&1; then
    supervisorctl stop "$NAME" || true
  fi
  rm -f "$old"
  if command -v supervisorctl >/dev/null 2>&1; then
    supervisorctl update >/dev/null || true
  fi
  echo "removed supervisord program $NAME"
fi

# The Homebrew service would compete for 127.0.0.1:8765.
for brew_label in sh.brew.sawmill homebrew.mxcl.sawmill; do
  launchctl bootout "$DOMAIN/$brew_label" 2>/dev/null || true
done

launchctl bootout "$DOMAIN/$LABEL" 2>/dev/null || true
# bootstrap fails while the old instance is still being torn down, which can
# outlast its ten-second ExitTimeOut; giving up leaves the service unloaded.
n=0
until launchctl bootstrap "$DOMAIN" "$DEST" 2>/dev/null; do
  n=$((n + 1))
  if [ "$n" -ge 30 ]; then
    launchctl bootstrap "$DOMAIN" "$DEST"
    break
  fi
  sleep 1
done
launchctl print "$DOMAIN/$LABEL" | grep -E '^	(state|pid) = '
