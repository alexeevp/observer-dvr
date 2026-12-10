#!/usr/bin/env bash
# Runs on the server as root. Called by install.sh / update.sh.
# Usage: remote.sh install|update
set -euo pipefail

MODE="${1:?mode required}"
DIR="$(cd "$(dirname "$0")" && pwd)"
BIN=/usr/local/bin/observer
CONF_DIR=/etc/observer
CONF="$CONF_DIR/config.json"
DATA_DIR=/var/lib/observer
UNIT=/etc/systemd/system/observer.service

if [[ "$MODE" == "update" && ! -f "$UNIT" ]]; then
  echo "Observer is not installed on this server. Run install.sh first." >&2
  exit 1
fi

if ! id observer >/dev/null 2>&1; then
  useradd --system --no-create-home --home-dir "$DATA_DIR" --shell /usr/sbin/nologin observer
fi
usermod -aG video observer
install -d -o observer -g observer -m 0750 "$CONF_DIR" "$DATA_DIR"

# Replace the binary atomically so a running process is not disturbed.
install -m 0755 "$DIR/observer" "$BIN.new"
mv -f "$BIN.new" "$BIN"
install -m 0644 "$DIR/observer.service" "$UNIT"

if [[ "$MODE" == "install" ]]; then
  # shellcheck disable=SC1091
  source "$DIR/auth.env"
  "$BIN" set-auth -config "$CONF" -user "$WEB_USER" -hash-file "$DIR/auth.hash"
fi
if [[ -f "$CONF" ]]; then
  chown observer:observer "$CONF"
  chmod 0600 "$CONF"
fi

systemctl daemon-reload
systemctl enable observer >/dev/null 2>&1
systemctl restart observer
sleep 2
if systemctl is-active --quiet observer; then
  echo "Observer $("$BIN" version) is running."
else
  echo "Observer failed to start:" >&2
  journalctl -u observer -n 30 --no-pager >&2
  exit 1
fi

PORT=54654
if command -v ufw >/dev/null 2>&1 && ufw status 2>/dev/null | grep -q "Status: active"; then
  if ! ufw status | grep -q "^$PORT"; then
    echo "Note: ufw is active. To open the web UI on the local network run:"
    echo "  sudo ufw allow from 192.168.0.0/16 to any port $PORT proto tcp"
  fi
fi
IP="$(hostname -I 2>/dev/null | awk '{print $1}')"
echo "Web UI: http://${IP:-<server-ip>}:$PORT/"
