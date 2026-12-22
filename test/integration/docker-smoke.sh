#!/usr/bin/env bash
# End-to-end smoke test on a Docker host (needs arm64 emulation for the arm64 check).
# Run from anywhere in the repo:  test/integration/docker-smoke.sh
#
#  1. builds linux/amd64 + linux/arm64 loghub with scripts/go.sh
#  2. runs `loghub version` in an amd64 and an arm64 container
#  3. builds a disposable Flask/gunicorn image whose entrypoint is `loghub run python -- gunicorn ...`
#  4. starts it with --network none: it must boot and serve while offline
#  5. starts it next to a fake OTLP/HTTP receiver: the receiver must get POST /v1/traces
#     (/v1/metrics is reported, not required) carrying
#     the Flask request span "GET /", plus LogHub's own spans: the APScheduler job
#     "job heartbeat" and the LOGHUB_TRACE_FUNCTIONS entry "app.tick"
# Everything it creates (containers, network, image, temp dir) is removed on exit.
set -uo pipefail # no -e: every check runs and lands in the summary
export MSYS_NO_PATHCONV=1 # Git Bash: do not rewrite container paths

cd "$(dirname "$0")/../.." || exit 1
fixtures=test/integration/fixtures
version="${LOGHUB_SMOKE_VERSION:-v0.0.0-smoke}"
base=python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016
id="loghub-smoke-$$"
img="$id:app" net="$id-net" recv="$id-recv" app="$id-app" offline="$id-offline"
ctx="$(mktemp -d)"
results=() failures=0

pass() { results+=("PASS  $1"); echo "PASS: $1"; }
fail() { results+=("FAIL  $1"); echo "FAIL: $1" >&2; failures=$((failures + 1)); }
info() { results+=("INFO  $1"); echo "INFO: $1"; }

# shellcheck disable=SC2329 # invoked by the EXIT trap
cleanup() {
  docker rm -f "$recv" "$app" "$offline" >/dev/null 2>&1
  docker network rm "$net" >/dev/null 2>&1
  docker rmi -f "$img" >/dev/null 2>&1
  rm -rf "$ctx"
}
trap cleanup EXIT

finish() {
  echo
  echo "==== docker smoke summary ===="
  printf '%s\n' "${results[@]}"
  if [ "$failures" -eq 0 ]; then echo "RESULT: PASS"; exit 0; fi
  echo "RESULT: FAIL ($failures failed)"
  exit 1
}

# host_path ABS_PATH: the path as the docker CLI wants it (Windows form under Git Bash).
host_path() { if command -v cygpath >/dev/null 2>&1; then cygpath -m "$1"; else echo "$1"; fi; }

# wait_log CONTAINER REGEX SECONDS: succeed once the container's logs match.
wait_log() {
  local i
  for ((i = 0; i < $3; i++)); do
    grep -Eq "$2" <<<"$(docker logs "$1" 2>&1)" && return 0
    sleep 1
  done
  return 1
}

# http_get CONTAINER: GET http://127.0.0.1:8000/ from inside the app container.
http_get() {
  docker exec "$1" python -c 'import urllib.request as u; print(u.urlopen("http://127.0.0.1:8000/", timeout=5).status)'
}

dump() { echo "---- logs of $1:" >&2; docker logs --tail 40 "$1" >&2 2>&1; }

app_env=(-e LOGHUB_SERVICE_NAME=smoke-app -e LOGHUB_ENVIRONMENT=smoke -e LOGHUB_TRACE_FUNCTIONS=app:tick
  --label loghub.service=smoke-app --label loghub.environment=smoke)

# 1-2. Binaries and `version` on both architectures.
for arch in amd64 arm64; do
  if ! GOOS=linux GOARCH="$arch" CGO_ENABLED=0 scripts/go.sh build -trimpath \
    -ldflags "-s -w -X main.version=$version" -o "dist/loghub-linux-$arch" ./cmd/loghub; then
    fail "build linux/$arch"
    finish
  fi
  pass "build linux/$arch"
  out="$(docker run --rm --quiet --platform "linux/$arch" -v "$(host_path "$PWD/dist"):/dist:ro" "$base" "/dist/loghub-linux-$arch" version 2>&1)"
  if [ "$out" = "loghub $version (linux/$arch)" ]; then pass "version on linux/$arch: $out"; else fail "version on linux/$arch: got '$out'"; fi
done

# 3. Disposable app image (amd64; `loghub install python` runs inside the build).
cp "$fixtures"/python-app/* "$ctx"/ && cp dist/loghub-linux-amd64 "$ctx/loghub"
if docker build --platform linux/amd64 -t "$img" "$(host_path "$ctx")"; then
  pass "app image builds (pip install + loghub install python)"
else
  fail "app image builds (pip install + loghub install python)"
  finish
fi

# 4. Offline start: no network at all, telemetry endpoint unreachable.
docker run -d --name "$offline" --platform linux/amd64 --network none "${app_env[@]}" \
  -e LOGHUB_OTLP_ENDPOINT=http://127.0.0.1:4318 "$img" >/dev/null
if wait_log "$offline" 'Booting worker' 60 && sleep 5 &&
  [ "$(docker inspect -f '{{.State.Running}}' "$offline")" = true ] && [ "$(http_get "$offline")" = 200 ]; then
  pass "offline (--network none): gunicorn booted, stayed up, served /"
else
  fail "offline (--network none): gunicorn booted, stayed up, served /"
  dump "$offline"
fi

# 5. Export to a fake OTLP/HTTP receiver.
docker network create "$net" >/dev/null
docker run -d --name "$recv" --network "$net" "$base" python -u -c "$(cat "$fixtures/otlp-receiver.py")" >/dev/null
wait_log "$recv" 'listening' 30 || fail "fake OTLP receiver started"
docker run -d --name "$app" --platform linux/amd64 --network "$net" "${app_env[@]}" \
  -e "LOGHUB_OTLP_ENDPOINT=http://$recv:4318" \
  -e OTEL_BSP_SCHEDULE_DELAY=1000 -e OTEL_METRIC_EXPORT_INTERVAL=5000 "$img" >/dev/null
if wait_log "$app" 'Booting worker' 60; then
  for _ in 1 2 3 4 5; do http_get "$app" >/dev/null || true; sleep 1; done
  if wait_log "$recv" 'OTLP POST /v1/traces' 30; then
    pass "receiver got POST /v1/traces"
  else
    fail "receiver got POST /v1/traces"
    dump "$app"
    dump "$recv"
  fi
  for span in "GET /" "job heartbeat" "app.tick"; do
    if wait_log "$recv" "SPAN $span" 15; then pass "receiver got span \"$span\""; else fail "receiver got span \"$span\""; fi
  done
  if wait_log "$recv" 'OTLP POST /v1/metrics' 15; then info "receiver got POST /v1/metrics"; else info "no POST /v1/metrics within 15s"; fi
  info "receiver paths: $(docker logs "$recv" 2>&1 | awk '/^OTLP/ {print $3}' | sort | uniq -c | tr -s ' \n' ' ')"
else
  fail "app booted on the receiver network"
  dump "$app"
fi

finish
