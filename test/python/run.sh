#!/usr/bin/env bash
# Tests for LogHub's Python package (internal/python/loghub_instrumentation), in Docker.
# Run from anywhere in the repo:  test/python/run.sh
#
# Matrix: python:3.11-slim and python:3.12-slim, each with
#   APScheduler 3.10.4 + clickhouse-connect 0.7.0, and the latest APScheduler 3.x + latest clickhouse-connect,
# against a real ClickHouse server. The package is installed the real way, by `loghub install python`.
# Everything it creates (containers, network, temp dir) is removed on exit.
set -uo pipefail
export MSYS_NO_PATHCONV=1 # Git Bash: do not rewrite container paths

cd "$(dirname "$0")/../.." || exit 1
id="loghub-pytest-$$"
net="$id-net" ch="$id-ch"
clickhouse=clickhouse/clickhouse-server:24.8
tmp="$(mktemp -d)"
host_path() { if command -v cygpath >/dev/null 2>&1; then cygpath -m "$1"; else echo "$1"; fi; }

# shellcheck disable=SC2329 # invoked by the EXIT trap
cleanup() {
  docker rm -f "$ch" >/dev/null 2>&1
  docker network rm "$net" >/dev/null 2>&1
  rm -rf "$tmp"
}
trap cleanup EXIT

# scripts/go.sh may build inside a container that only sees the repo, so build into dist/ first.
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 scripts/go.sh build -trimpath -o dist/loghub-pytest ./cmd/loghub || exit 1
mv dist/loghub-pytest "$tmp/loghub"
cp test/python/test_instrumentation.py "$tmp/"

docker network create "$net" >/dev/null
docker run -d --name "$ch" --network "$net" -e CLICKHOUSE_PASSWORD=test "$clickhouse" >/dev/null
for _ in $(seq 60); do docker exec "$ch" clickhouse-client --password test -q 'SELECT 1' >/dev/null 2>&1 && break; sleep 1; done

failures=0 results=()
for py in 3.11 3.12; do
  for libs in "apscheduler==3.10.4 clickhouse-connect==0.7.0" "apscheduler<4 clickhouse-connect"; do
    name="python $py, $libs"
    echo "######## $name"
    if docker run --rm --network "$net" -v "$(host_path "$tmp"):/t:ro" -e WANT_APSCHEDULER=1 \
      -e CLICKHOUSE_HOST="$ch" -e CLICKHOUSE_PASSWORD=test --workdir / "python:$py-slim" sh -ec "
        pip install -q --root-user-action=ignore --disable-pip-version-check '${libs// /\' \'}' requests pandas
        pip list 2>/dev/null | grep -iE '^(apscheduler|clickhouse-connect) '
        /t/loghub install python > /tmp/install.txt || { cat /tmp/install.txt; exit 1; }
        sed -n '/selected:/,\$p' /tmp/install.txt
        python /t/test_instrumentation.py"; then
      results+=("PASS  $name")
    else
      results+=("FAIL  $name")
      failures=$((failures + 1))
    fi
  done
done

echo
printf '%s\n' "${results[@]}"
[ "$failures" -eq 0 ] && echo "RESULT: PASS" && exit 0
echo "RESULT: FAIL ($failures failed)"
exit 1
