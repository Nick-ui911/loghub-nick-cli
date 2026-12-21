#!/bin/sh
# Installs the loghub CLI on a Linux host (amd64 or arm64):
#
#   curl -fsSL https://github.com/Nick-ui911/loghub-nick-cli/releases/latest/download/install.sh | sudo sh
#
# Environment (all optional):
#   LOGHUB_VERSION      release tag to install, e.g. v1.2.0 (default: latest)
#   LOGHUB_BASE_URL     folder holding loghub-linux-<arch> and SHA256SUMS, for an
#                       internal mirror (S3/CloudFront/Artifactory); overrides LOGHUB_VERSION
#   LOGHUB_INSTALL_DIR  where to put the binary (default: /usr/local/bin)
set -eu

REPO="__GITHUB_REPOSITORY__" # filled in by .github/workflows/release.yml

fail() {
  echo "loghub installer: $*" >&2
  exit 1
}

[ "$(uname -s)" = Linux ] || fail "only Linux is supported"
case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  aarch64 | arm64) arch=arm64 ;;
  *) fail "unsupported CPU $(uname -m); loghub ships for x86_64 and aarch64" ;;
esac

version="${LOGHUB_VERSION:-latest}"
if [ -n "${LOGHUB_BASE_URL:-}" ]; then
  base="${LOGHUB_BASE_URL%/}"
else
  case "$REPO" in __*) fail "set LOGHUB_BASE_URL: this install.sh was not published by the release workflow" ;; esac
  if [ "$version" = latest ]; then
    base="https://github.com/$REPO/releases/latest/download"
  else
    base="https://github.com/$REPO/releases/download/$version"
  fi
fi

if command -v curl >/dev/null 2>&1; then
  fetch() { curl -fsSL --retry 3 -o "$2" "$1"; }
elif command -v wget >/dev/null 2>&1; then
  fetch() { wget -q -O "$2" "$1"; }
else
  fail "curl or wget is required"
fi

bin="loghub-linux-$arch"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

echo "Downloading $bin from $base"
fetch "$base/$bin" "$tmp/$bin" || fail "download failed: $base/$bin"
fetch "$base/SHA256SUMS" "$tmp/SHA256SUMS" || fail "download failed: $base/SHA256SUMS"
# Never install a binary whose checksum does not match the release's SHA256SUMS.
(cd "$tmp" && grep "[ *]$bin\$" SHA256SUMS | sha256sum -c - >/dev/null 2>&1) ||
  fail "checksum verification failed for $bin; nothing was installed"

dir="${LOGHUB_INSTALL_DIR:-/usr/local/bin}"
sudo=""
# Only use sudo when the directory can't be created or written without it.
if [ "$(id -u)" != 0 ] && ! { mkdir -p "$dir" 2>/dev/null && [ -w "$dir" ]; }; then
  command -v sudo >/dev/null 2>&1 || fail "$dir is not writable; re-run as root"
  sudo=sudo
fi
$sudo mkdir -p "$dir"
$sudo install -m 0755 "$tmp/$bin" "$dir/loghub"

echo "Installed $("$dir/loghub" version) at $dir/loghub"
echo "Next, on an EC2 host:  sudo loghub install --loki-url ... --prometheus-url ... --tempo-url ... --pyroscope-url ..."
