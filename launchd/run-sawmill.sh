#!/bin/sh
# Run the installed release (under launchd) on the shared MCP port. A tree build must use
# another address so every MCP client sees the same released service.
set -eu

if [ -z "${HOME:-}" ]; then
  HOME="$(eval echo ~"$(id -un)")"
  export HOME
fi
export USER="${USER:-$(id -un)}"
export PATH="/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/bin:${HOME}/.cargo/bin:${HOME}/.local/bin:${HOME}/.py/bin:${HOME}/go/bin:/usr/bin:/bin:/usr/sbin:/sbin"

if [ -n "${SAWMILL_BIN:-}" ]; then
  BIN="$SAWMILL_BIN"
else
  BIN="$(brew --prefix)/opt/sawmill/bin/sawmill"
fi
if [ ! -x "$BIN" ]; then
  echo "sawmill: $BIN is not executable; install marcelocantos/tap/sawmill" >&2
  exit 1
fi

if [ "${1:-}" = "--print-bin" ]; then
  printf '%s\n' "$BIN"
  exit 0
fi

echo "sawmill: running $BIN serve" >&2
exec "$BIN" serve --addr 127.0.0.1:8765
