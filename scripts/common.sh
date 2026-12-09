# Shared helpers for install.sh and update.sh. Not meant to be run directly.

BOOTSTRAP_VERSION="5.3.3"
BOOTSTRAP_CSS_SRI="QWTKZyjpPEjISv5WaRU9OFeRpok6YctnYmDr5pNlyT2bRjXh0JMhjY6hW+ALEwIH"
BOOTSTRAP_JS_SRI="YvpcrYf0tY3lHB60NNkmXc5s9fDVZLESaAA55NDzOxhy9GkcIdslK1eN7N6jIeHz"
STATIC_DIR="internal/web/static"

die() {
  echo "error: $*" >&2
  exit 1
}

step() {
  echo "==> $*"
}

need() {
  command -v "$1" >/dev/null 2>&1 || die "'$1' is required but not installed"
}

sha384_b64() {
  openssl dgst -sha384 -binary "$1" | openssl base64 -A
}

# Downloads Bootstrap once and verifies it against the official SRI hashes.
# The files are embedded into the binary, so the server needs no internet.
fetch_asset() {
  local name="$1" sri="$2"
  local file="$STATIC_DIR/$name"
  if [[ -f "$file" && "$(sha384_b64 "$file")" == "$sri" ]]; then
    return
  fi
  step "Downloading $name (Bootstrap $BOOTSTRAP_VERSION)"
  curl -fsSL --retry 3 -o "$file.tmp" \
    "https://cdn.jsdelivr.net/npm/bootstrap@$BOOTSTRAP_VERSION/dist/$3/$name" ||
    die "cannot download $name"
  if [[ "$(sha384_b64 "$file.tmp")" != "$sri" ]]; then
    rm -f "$file.tmp"
    die "$name checksum mismatch"
  fi
  mv "$file.tmp" "$file"
}

fetch_assets() {
  need curl
  need openssl
  fetch_asset bootstrap.min.css "$BOOTSTRAP_CSS_SRI" css
  fetch_asset bootstrap.bundle.min.js "$BOOTSTRAP_JS_SRI" js
}

build() {
  need go
  local version
  version="$(date +%Y.%m.%d-%H%M)"
  step "Building observer $version for linux/${GOARCH:-amd64}"
  go test ./... >/dev/null || die "tests failed"
  CGO_ENABLED=0 GOOS=linux GOARCH="${GOARCH:-amd64}" \
    go build -trimpath -ldflags "-s -w -X main.version=$version" -o build/observer ./cmd/observer
}

# Copies the binary, unit and remote script plus extra files to a temp dir on
# the server and runs the remote script there with sudo.
deploy() {
  local server="$1" mode="$2"
  shift 2
  # Extra files are passed as "$@" directly: macOS ships bash 3.2, where an
  # empty array expansion fails under "set -u".
  step "Uploading to $server"
  local remote_dir
  remote_dir="$(ssh "$server" 'mktemp -d /tmp/observer.XXXXXX')" || die "cannot connect to $server"
  scp -q build/observer deploy/observer.service deploy/remote.sh "$@" "$server:$remote_dir/" ||
    die "upload failed"
  step "Running $mode on $server (sudo may ask for your password)"
  ssh -t "$server" "sudo bash '$remote_dir/remote.sh' '$mode'; rc=\$?; rm -rf '$remote_dir'; exit \$rc" ||
    die "remote $mode failed"
}
