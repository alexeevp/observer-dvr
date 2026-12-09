#!/usr/bin/env bash
# Rebuilds Observer and updates it on the server. Configuration and records
# are kept.
#
# Usage: deploy/update.sh [ssh-alias]
set -euo pipefail
cd "$(dirname "$0")/.."
# shellcheck source=deploy/common.sh
source deploy/common.sh

SERVER="${1:-}"
if [[ -z "$SERVER" ]]; then
  read -rp "Server SSH alias: " SERVER
fi
[[ -n "$SERVER" ]] || die "server alias is required"

fetch_assets
build
deploy "$SERVER" update
step "Done."
