#!/usr/bin/env bash
# Installs or updates Observer on a Linux server with systemd from the latest
# GitHub release.
#
#   curl -fsSL https://raw.githubusercontent.com/alexeevp/observer-dvr/main/install.sh | bash
#
# Run it as root or as a user with sudo. On a fresh install it asks for the
# web UI user name and password; on an existing install it replaces the
# binary and the systemd unit and keeps the configuration and records.
#
# Environment:
#   OBSERVER_VERSION  release to install, e.g. 0.1.2 (default: latest)
set -euo pipefail

REPO="alexeevp/observer-dvr"
BIN=/usr/local/bin/observer
CONF_DIR=/etc/observer
CONF="$CONF_DIR/config.json"
DATA_DIR=/var/lib/observer
UNIT=/etc/systemd/system/observer.service
PORT=54654

step() { printf '\033[1;34m==>\033[0m %s\n' "$*"; }
die() { printf '\033[1;31mError:\033[0m %s\n' "$*" >&2; exit 1; }

# Everything runs from main, so a partially downloaded script does nothing.
main() {
  [[ "$(uname -s)" == "Linux" ]] || die "Observer runs on Linux only."
  command -v systemctl >/dev/null 2>&1 || die "systemd is required."
  for c in curl tar sha256sum; do
    command -v "$c" >/dev/null 2>&1 || die "'$c' is required."
  done

  SUDO=""
  if [[ "$(id -u)" -ne 0 ]]; then
    command -v sudo >/dev/null 2>&1 || die "run as root or install sudo."
    SUDO="sudo"
  fi

  local arch
  case "$(uname -m)" in
    x86_64 | amd64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *) die "unsupported architecture $(uname -m); only x86-64 and arm64 are built." ;;
  esac

  local version="${OBSERVER_VERSION:-}"
  version="${version#v}"
  if [[ -z "$version" ]]; then
    # The redirect of /releases/latest names the tag and avoids API rate limits.
    local url
    url="$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/$REPO/releases/latest")" ||
      die "cannot reach GitHub."
    version="${url##*/v}"
    [[ "$version" =~ ^[0-9][0-9A-Za-z.+-]*$ ]] || die "cannot determine the latest release."
  fi

  local update=0
  if $SUDO test -f "$CONF"; then update=1; fi

  local web_user="" pw1=""
  if [[ $update -eq 0 ]]; then
    # stdin is the script itself when piped from curl, so ask on the terminal.
    if ! { : </dev/tty; } 2>/dev/null; then
      die "no terminal to ask for the web UI password; download the script and run it with bash."
    fi
    read -rp "Web UI user name [admin]: " web_user </dev/tty
    web_user="${web_user:-admin}"
    [[ "$web_user" =~ ^[A-Za-z0-9._-]{1,32}$ ]] ||
      die "user name may contain letters, digits, '.', '_' and '-'."
    local pw2
    while true; do
      read -rsp "Web UI password (min 6 characters): " pw1 </dev/tty; echo
      read -rsp "Repeat password: " pw2 </dev/tty; echo
      if [[ "$pw1" == "$pw2" && ${#pw1} -ge 6 ]]; then break; fi
      echo "Passwords do not match or are too short, try again."
    done
    unset pw2
  fi

  TMP="$(mktemp -d)"
  trap 'rm -rf "$TMP"' EXIT
  local archive="observer_${version}_linux_${arch}.tar.gz"
  local base="https://github.com/$REPO/releases/download/v$version"

  step "Downloading Observer $version for linux/$arch"
  curl -fsSL -o "$TMP/$archive" "$base/$archive" || die "cannot download $base/$archive"
  curl -fsSL -o "$TMP/checksums.txt" "$base/checksums.txt" || die "cannot download checksums.txt"
  (cd "$TMP" && sha256sum -c --ignore-missing --status checksums.txt) || die "checksum mismatch."
  grep -q " $archive\$" "$TMP/checksums.txt" || die "$archive is not listed in checksums.txt."
  tar -xzf "$TMP/$archive" -C "$TMP" observer deploy/observer.service

  step "Installing"
  if ! id observer >/dev/null 2>&1; then
    $SUDO useradd --system --no-create-home --home-dir "$DATA_DIR" --shell /usr/sbin/nologin observer
  fi
  $SUDO usermod -aG video observer
  $SUDO install -d -o observer -g observer -m 0750 "$CONF_DIR" "$DATA_DIR"
  # Replace the binary atomically so a running process is not disturbed.
  $SUDO install -m 0755 "$TMP/observer" "$BIN.new"
  $SUDO mv -f "$BIN.new" "$BIN"
  $SUDO install -m 0644 "$TMP/deploy/observer.service" "$UNIT"

  if [[ $update -eq 0 ]]; then
    printf '%s\n' "$pw1" | "$TMP/observer" hash-password >"$TMP/auth.hash"
    unset pw1
    $SUDO "$BIN" set-auth -config "$CONF" -user "$web_user" -hash-file "$TMP/auth.hash" >/dev/null
  fi
  $SUDO chown observer:observer "$CONF"
  $SUDO chmod 0600 "$CONF"

  step "Starting the service"
  $SUDO systemctl daemon-reload
  $SUDO systemctl enable observer >/dev/null 2>&1
  $SUDO systemctl restart observer
  sleep 2
  if ! $SUDO systemctl is-active --quiet observer; then
    $SUDO journalctl -u observer -n 30 --no-pager >&2 || true
    die "Observer failed to start."
  fi

  if command -v ufw >/dev/null 2>&1 && $SUDO ufw status 2>/dev/null | grep -q "Status: active"; then
    if ! $SUDO ufw status | grep -q "^$PORT"; then
      echo "Note: ufw is active. To open the web UI on the local network run:"
      echo "  sudo ufw allow from 192.168.0.0/16 to any port $PORT proto tcp"
    fi
  fi

  local ip
  ip="$(hostname -I 2>/dev/null | awk '{print $1}')"
  if [[ $update -eq 1 ]]; then
    step "Observer updated to $version. Configuration and records are kept."
  else
    step "Observer $version installed. Log in as '$web_user'."
  fi
  echo "Web UI: http://${ip:-<server-ip>}:$PORT/"
}

main "$@"
