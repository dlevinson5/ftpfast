#!/bin/sh
# ftpfast installer — downloads prebuilt ftpfast / ftpfastd binaries from GitHub Releases.
#
#   curl -fsSL https://raw.githubusercontent.com/dlevinson5/ftpfast/main/install.sh | sh
#   curl -fsSL https://raw.githubusercontent.com/dlevinson5/ftpfast/main/install.sh | sh -s -- --server
#
# Options:
#   --server            Also install ftpfastd and (on Linux) set up the ftpfast user, directories,
#                       a sample /etc/ftpfast/ftpfastd.yaml, and the systemd unit.
#   --client-only       Install only the ftpfast client (default unless --server is given).
#   --version <tag>     Install a specific release tag (default: latest).
#   --prefix <dir>      Install directory (default: /usr/local/bin).
#
# Environment overrides: FTPFAST_REPO (default dlevinson5/ftpfast), FTPFAST_VERSION, FTPFAST_PREFIX.
set -eu

REPO="${FTPFAST_REPO:-dlevinson5/ftpfast}"
VERSION="${FTPFAST_VERSION:-latest}"
PREFIX="${FTPFAST_PREFIX:-/usr/local/bin}"
WITH_SERVER=0

say() { printf '==> %s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

while [ $# -gt 0 ]; do
  case "$1" in
    --server) WITH_SERVER=1 ;;
    --client-only) WITH_SERVER=0 ;;
    --version)
      [ $# -ge 2 ] || die "--version requires a tag argument"
      VERSION="$2"
      shift
      ;;
    --prefix)
      [ $# -ge 2 ] || die "--prefix requires a directory argument"
      PREFIX="$2"
      shift
      ;;
    -h|--help) sed -n '2,16p' "$0" 2>/dev/null || true; exit 0 ;;
    *) die "unknown option: $1" ;;
  esac
  shift
done

command -v curl >/dev/null 2>&1 || die "curl is required"

os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$os" in
  linux|darwin) ;;
  *) die "unsupported OS: $os (supported: linux, darwin)" ;;
esac

arch=$(uname -m)
case "$arch" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) die "unsupported architecture: $arch (supported: amd64, arm64)" ;;
esac

if [ "$VERSION" = "latest" ]; then
  base="https://github.com/${REPO}/releases/latest/download"
  raw_ref="main"
else
  base="https://github.com/${REPO}/releases/download/${VERSION}"
  raw_ref="${VERSION}"
fi

SUDO=""
if [ ! -w "$PREFIX" ] 2>/dev/null || [ ! -d "$PREFIX" ]; then
  if [ "$(id -u)" -ne 0 ]; then
    command -v sudo >/dev/null 2>&1 || die "$PREFIX is not writable and sudo is unavailable (use --prefix)"
    SUDO="sudo"
  fi
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT INT TERM

# Fetch checksums.txt when published on the release and verify downloaded binaries with SHA-256.
CHECKSUMS_FILE=""
if curl -fsSL -o "$tmp/checksums.txt" "${base}/checksums.txt" 2>/dev/null; then
  CHECKSUMS_FILE="$tmp/checksums.txt"
fi

verify_sha256() {
  asset_name="$1"
  file_path="$2"
  [ -n "$CHECKSUMS_FILE" ] || return 0
  expected=$(awk -v target="$asset_name" '$2 == target || $2 == "*"target { print $1; exit }' "$CHECKSUMS_FILE")
  [ -n "$expected" ] || die "asset ${asset_name} missing from checksums.txt"
  if command -v sha256sum >/dev/null 2>&1; then
    actual=$(sha256sum "$file_path" | awk '{ print $1 }')
  elif command -v shasum >/dev/null 2>&1; then
    actual=$(shasum -a 256 "$file_path" | awk '{ print $1 }')
  else
    die "neither sha256sum nor shasum found to verify ${asset_name}"
  fi
  [ "$actual" = "$expected" ] || die "SHA-256 mismatch for ${asset_name}: got ${actual}, expected ${expected}"
  say "Verified SHA-256 checksum for ${asset_name}"
}

fetch() {
  name="$1-${os}-${arch}"
  say "Downloading ${name} (${VERSION})"
  curl -fSL --retry 3 -o "$tmp/$1" "${base}/${name}" || die "download failed: ${base}/${name}"
  verify_sha256 "$name" "$tmp/$1"
  chmod 0755 "$tmp/$1"
  $SUDO mkdir -p "$PREFIX"
  $SUDO install -m 0755 "$tmp/$1" "$PREFIX/$1"
  say "Installed $PREFIX/$1"
}

fetch ftpfast
[ "$WITH_SERVER" -eq 1 ] && fetch ftpfastd

if [ "$WITH_SERVER" -eq 1 ] && [ "$os" = "linux" ] && command -v systemctl >/dev/null 2>&1; then
  say "Configuring ftpfastd service layout"
  if ! id ftpfast >/dev/null 2>&1; then
    $SUDO useradd --system --home-dir /var/lib/ftpfast --shell /usr/sbin/nologin ftpfast 2>/dev/null \
      || $SUDO useradd -r -d /var/lib/ftpfast -s /sbin/nologin ftpfast
  fi
  $SUDO mkdir -p /etc/ftpfast/tls /var/lib/ftpfast/data /var/lib/ftpfast/manifests
  $SUDO chown -R ftpfast:ftpfast /var/lib/ftpfast
  $SUDO chmod 0750 /var/lib/ftpfast

  if [ ! -f /etc/ftpfast/ftpfastd.yaml ]; then
    curl -fsSL -o "$tmp/ftpfastd.yaml" "https://raw.githubusercontent.com/${REPO}/${raw_ref}/deploy/ftpfastd.example.yaml" \
      && $SUDO install -m 0640 -g ftpfast "$tmp/ftpfastd.yaml" /etc/ftpfast/ftpfastd.yaml \
      && say "Wrote sample /etc/ftpfast/ftpfastd.yaml (edit before starting)"
  fi

  curl -fsSL -o "$tmp/ftpfastd.service" "https://raw.githubusercontent.com/${REPO}/${raw_ref}/deploy/systemd/ftpfastd.service" \
    || die "could not download systemd unit"
  if [ "$PREFIX" != "/usr/local/bin" ]; then
    awk -v pfx="$PREFIX" '{ gsub("/usr/local/bin/ftpfastd", pfx "/ftpfastd"); print }' "$tmp/ftpfastd.service" > "$tmp/ftpfastd.service.new"
    mv "$tmp/ftpfastd.service.new" "$tmp/ftpfastd.service"
  fi
  $SUDO install -m 0644 "$tmp/ftpfastd.service" /etc/systemd/system/ftpfastd.service
  $SUDO systemctl daemon-reload
  say "Installed systemd unit. Next steps:"
  echo "    1. Place TLS cert/key in /etc/ftpfast/tls/ (server.crt, server.key)"
  echo "    2. Generate a password hash:  printf '%s' 'S3cret!' | ftpfastd --hash-password"
  echo "    3. Edit /etc/ftpfast/ftpfastd.yaml (users, passive ports, NAT IP)"
  echo "    4. sudo systemctl enable --now ftpfastd"
fi

if [ "$WITH_SERVER" -eq 1 ] && [ "$os" = "darwin" ]; then
  say "Installed ftpfastd. macOS has no systemd; it runs as your user under launchd. Next steps:"
  echo "    1. mkdir -p ~/.config/ftpfast/tls ~/.local/share/ftpfast/data ~/.local/share/ftpfast/manifests ~/Library/Logs"
  echo "    2. Create a TLS cert/key in ~/.config/ftpfast/tls/ (server.crt, server.key)"
  echo "    3. Download the sample config:"
  echo "         curl -fsSL -o ~/.config/ftpfast/ftpfastd.yaml https://raw.githubusercontent.com/${REPO}/${raw_ref}/cfg/ftpfastd.yaml"
  echo "    4. Generate a password hash:  printf '%s' 'S3cret!' | ftpfastd --hash-password"
  echo "    5. Edit ~/.config/ftpfast/ftpfastd.yaml (cert/key paths, root_dir, state_dir, users)"
  echo "    6. Run it:  ftpfastd --config ~/.config/ftpfast/ftpfastd.yaml"
  echo "       or install the launchd agent; see 'Server setup (macOS)' in the README"
fi

say "Done. Run 'ftpfast --help' to get started."
