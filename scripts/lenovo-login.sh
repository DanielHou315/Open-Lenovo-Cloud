#!/usr/bin/env sh
# Interactive Lenovo Personal Cloud login helper.
# Prints MEMENET_ACCOUNT, MEMENET_PASSWORD, LENOVO_ACCESS_TOKEN, and LENOVO_REFRESH_TOKEN.
# Works identically locally or in remote/container shells (no open ports required).
#
# Examples:
#   ./scripts/lenovo-login.sh                        # prints `export ...` lines for .envrc
#   ./scripts/lenovo-login.sh -format env            # prints KEY=VAL for Docker --env-file
#   ./scripts/lenovo-login.sh -state-file session.json

set -eu

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)"
REPO_DIR="$(dirname -- "$SCRIPT_DIR")"

if command -v olc-vpn >/dev/null 2>&1; then
  exec olc-vpn -mode login "$@"
elif [ -x "$REPO_DIR/olc-vpn" ]; then
  exec "$REPO_DIR/olc-vpn" -mode login "$@"
else
  cd "$REPO_DIR"
  exec go run ./cmd/olc-vpn -mode login "$@"
fi
