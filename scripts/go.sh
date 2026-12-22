#!/usr/bin/env bash
# Runs the pinned Go toolchain against this checkout.
# Uses a local `go` only if it is exactly the pinned version; otherwise runs the
# pinned official Go image with the checkout mounted at /src.
#   scripts/go.sh test ./...
#   GOOS=linux GOARCH=arm64 CGO_ENABLED=0 scripts/go.sh build -o dist/loghub-linux-arm64 ./cmd/loghub
set -euo pipefail

GO_VERSION=1.27.5 # keep in sync with the go.mod `go` line and .github/workflows/*.yml
GO_IMAGE="golang:${GO_VERSION}-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f"

root="$(cd "$(dirname "$0")/.." && pwd)"

if command -v go >/dev/null 2>&1 && go version | grep -q "go${GO_VERSION} "; then
  cd "$root"
  exec go "$@"
fi

export MSYS_NO_PATHCONV=1 # stop Git Bash rewriting /src
host_root="$root"
if command -v cygpath >/dev/null 2>&1; then host_root="$(cygpath -m "$root")"; fi

args=(--rm -i -v "${host_root}:/src" -w /src
  -e GOFLAGS="${GOFLAGS:--buildvcs=false}" # worktrees point at a Windows .git path the container cannot read
  -e GOOS -e GOARCH -e CGO_ENABLED -e GOTOOLCHAIN=local)

if [ "$(uname -s)" = Linux ]; then
  # Linux host: run as the calling user so generated files stay theirs; caches live in the (ignored) .cache dir.
  args+=(-u "$(id -u):$(id -g)" -e HOME=/tmp -e GOCACHE=/src/.cache/go-build -e GOMODCACHE=/src/.cache/mod)
else
  # Docker Desktop maps bind-mount ownership to the host user; keep caches in named volumes for speed.
  args+=(-v loghub-gomod:/go/pkg/mod -v loghub-gocache:/root/.cache/go-build)
fi

exec docker run "${args[@]}" "$GO_IMAGE" go "$@"
