#!/usr/bin/env bash
# Builds Observer locally and installs it on an Ubuntu server over SSH.
#
# Usage: deploy/install.sh [ssh-alias]
# The alias is a host from ~/.ssh/config (or user@host). The remote user
# needs sudo rights.
set -euo pipefail
cd "$(dirname "$0")/.."
# shellcheck source=deploy/common.sh
source deploy/common.sh

SERVER="${1:-}"
if [[ -z "$SERVER" ]]; then
  read -rp "Server SSH alias: " SERVER
fi
[[ -n "$SERVER" ]] || die "server alias is required"

read -rp "Web UI user name [admin]: " WEB_USER
WEB_USER="${WEB_USER:-admin}"
[[ "$WEB_USER" =~ ^[A-Za-z0-9._-]{1,32}$ ]] || die "user name may contain letters, digits, '.', '_' and '-'"
while true; do
  read -rsp "Web UI password (min 6 characters): " P1; echo
  read -rsp "Repeat password: " P2; echo
  if [[ "$P1" == "$P2" && ${#P1} -ge 6 ]]; then break; fi
  echo "Passwords do not match or are too short, try again."
done

fetch_assets
build

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
printf '%s\n' "$P1" | go run ./cmd/observer hash-password >"$TMP/auth.hash"
printf 'WEB_USER=%q\n' "$WEB_USER" >"$TMP/auth.env"
unset P1 P2

deploy "$SERVER" install "$TMP/auth.hash" "$TMP/auth.env"
step "Done. Log in as '$WEB_USER'."
