# LogHub CLI

`loghub` is one static Linux binary (amd64 and arm64) that puts EC2 hosts and
Python Docker services onto the LogHub telemetry pipeline:

| Signal | Path |
|---|---|
| Logs | app log records (every Python logger, with trace and span IDs) over OTLP, container stdout/stderr and host log files → Alloy → **Loki** |
| Metrics | host metrics (`prometheus.exporter.unix`) + app OTLP metrics → Alloy → **Prometheus remote-write** |
| Traces | app OpenTelemetry → Alloy OTLP receiver (4317 gRPC / 4318 HTTP) → **Tempo** |
| CPU profiles | Alloy eBPF profiler (`pyroscope.ebpf`) → **Pyroscope** |

v1 covers Linux EC2, Docker and Python only. Node.js and npm/pip publishing come later.

## How it is used

1. **Once per EC2 host:** the platform team runs `sudo loghub install ...`, which installs
   or reuses Grafana Alloy and applies the LogHub pipeline.
2. **Image build:** the shared CI/CD template copies in the prebuilt `loghub` binary and
   runs `loghub install python` after the app's Python dependencies are installed.
3. **Deploy:** the template sets `LOGHUB_SERVICE_NAME`, `LOGHUB_ENVIRONMENT` and
   `LOGHUB_OTLP_ENDPOINT`, plus the Docker labels `loghub.service` and
   `loghub.environment`, which carry the same values.
4. **Startup:** the app's existing command runs as `loghub run python -- <original command and args>`.

Microservice repos need no edits when the shared workflow owns the image build and the
start command.

| Command | Where | What it does |
|---|---|---|
| `loghub install [--loki-url --prometheus-url --tempo-url --pyroscope-url] [--tenant-id --otlp-listen --label --log-file --take-over --eb-logs] [--dry-run]` | EC2 host, as root | Install or reuse Alloy, then validate and apply the managed config, rolling back on failure. See [docs/alloy.md](docs/alloy.md#options). |
| `loghub install python [--python PATH]` | image build | Install pinned OpenTelemetry packages and the approved instrumentors. See [docs/python.md](docs/python.md). |
| `loghub run python -- <cmd> [args...]` | container start | Map `LOGHUB_*` to `OTEL_*`, then exec the command under `opentelemetry-instrument`. |
| `loghub doctor` / `loghub doctor python` | host / container | Diagnostics. Exits 1 if any check fails. |
| `loghub version` | anywhere | Print version and platform. |

Exit codes: 0 success, 1 failure, 2 usage error. `run python` exits 127 if the command is
not found and 126 if it is not executable. Once the app starts, its own exit status and
signals apply, because loghub `exec`s into it.

## Build

You need either Go **1.27.5** or Docker. `scripts/go.sh` uses a local Go only if it is
exactly 1.27.5. Otherwise it runs the pinned `golang:1.27.5-bookworm` image (by digest)
with the repo mounted, so contributors don't need Go installed. Cobra is declared in
`go.mod`/`go.sum` and fetched by the toolchain; nothing else is installed system-wide.

```sh
scripts/go.sh test ./...                      # unit + binary-level integration tests (Linux)
scripts/go.sh test -race ./...
scripts/go.sh vet ./...
for arch in amd64 arm64; do
  GOOS=linux GOARCH=$arch CGO_ENABLED=0 scripts/go.sh build -trimpath \
    -ldflags "-s -w -X main.version=v0.1.0" -o dist/loghub-linux-$arch ./cmd/loghub
done
test/integration/docker-smoke.sh              # Docker end-to-end: real pip install, offline start, OTLP delivery
```

CI ([.github/workflows/ci.yml](.github/workflows/ci.yml)) runs gofmt, vet, test, race,
coverage, both builds, an arm64 smoke test under QEMU, and a wheel install.

[.github/workflows/release.yml](.github/workflows/release.yml) runs on `v*` tags. It builds
the binaries with `SHA256SUMS` and `install.sh`, plus the PyPI wheels
(`scripts/build_wheels.py`). Both ways of publishing stay **off** until you set a
repository variable:

| Variable | Publishes |
|---|---|
| `LOGHUB_RELEASE_ENABLED=true` | the GitHub Release: binaries, checksums and installer |
| `LOGHUB_PYPI_ENABLED=true` | `loghub-cli` on public PyPI, through trusted publishing; set up as described in the workflow comments |

With `LOGHUB_RELEASE_ENABLED=true`, every push to `main` also replaces an `edge`
pre-release, versioned like `v1.0.0-2-g0b2e7bf` (last tag, commits since, commit). It is
for test hosts: it is never marked latest and never goes to PyPI, so `releases/latest`
stays on the last `v*` tag. Install it with
`curl -fsSL https://github.com/Nick-ui911/loghub-nick-cli/releases/download/edge/install.sh | sudo LOGHUB_VERSION=edge sh`.

## Install

| Where | Command |
|---|---|
| Any Linux host (EC2) | `curl -fsSL https://github.com/Nick-ui911/loghub-nick-cli/releases/latest/download/install.sh \| sudo sh` |
| Python environment or Docker image | `pip install loghub-cli` |

Both give the same `loghub` binary for Linux x86_64 and arm64. On the PyPI name: the
package is `loghub-cli` because `loghub` already belongs to an unrelated project, but the
command is still `loghub`. System pip on recent distros refuses global installs, so on
hosts use the installer or `pipx install loghub-cli`.

The Go module is `github.com/Nick-ui911/loghub-nick-cli`.

## Prepare the EC2 host (once)

Install the CLI. The installer picks the right binary for x86_64 or Graviton (arm64),
verifies it against the release's `SHA256SUMS`, and puts it in `/usr/local/bin`:

```sh
curl -fsSL https://github.com/Nick-ui911/loghub-nick-cli/releases/latest/download/install.sh | sudo sh
# pin a version:      ... | sudo LOGHUB_VERSION=v1.0.0 sh
# internal mirror:    ... | sudo LOGHUB_BASE_URL=https://<s3-or-artifactory>/loghub/v1.0.0 sh
```

The release workflow attaches `install.sh` to every release, with the repository path
filled in. If the repository is **private**, GitHub release downloads need a token. In
that case copy each release's files (`loghub-linux-*`, `SHA256SUMS`, `install.sh`) to an
internal HTTPS location the hosts can reach, and use `LOGHUB_BASE_URL`. You can also run
the same one-liner from EC2 user data, SSM Run Command, or your AMI build, so new hosts
come up ready.

The four write routes live together at the top of the Alloy template shipped in the
binary ([internal/alloy/loghub.alloy.tmpl](internal/alloy/loghub.alloy.tmpl)). The
production URLs have not been supplied. The Grafana homepage URL alone does not give the
write routes, so get each one from the platform owner:

```sh
sudo loghub install \
  --loki-url       'https://REPLACE_ME_LOKI/loki/api/v1/push' \
  --prometheus-url 'https://REPLACE_ME_PROMETHEUS/api/v1/write' \
  --tempo-url      'https://REPLACE_ME_TEMPO_OTLP_HTTP' \
  --pyroscope-url  'https://REPLACE_ME_PYROSCOPE'
# or set LOGHUB_LOKI_URL / LOGHUB_PROMETHEUS_URL / LOGHUB_TEMPO_URL / LOGHUB_PYROSCOPE_URL
```

The installer rejects unresolved destinations **before it changes anything on the host**.
That covers empty values, `REPLACE`/`CHANGE_ME`/`<>`/`{{}}` markers, and the
`example.*`/`.invalid` domains, so the command above fails as written.

- **`--dry-run`** shows the plan without changing anything.
- **Existing pipelines** are preserved: loghub adds `loghub.alloy` next to them, and stops
  with a CONFIG CONFLICT if it cannot do so safely.
- **Rollback:** a failed activation restores the previous files and service state.
- **Root:** Alloy runs as root through a systemd drop-in, because the eBPF profiler needs
  it.
- **Ports:** Alloy's OTLP receiver listens on `0.0.0.0:4317` and `0.0.0.0:4318`. Keep
  those ports closed to the outside in the security group.

Details are in [docs/alloy.md](docs/alloy.md). Check the host with `sudo loghub doctor`.

Write auth (basic auth or tokens) is not templated yet. If the backends need it, add it
before production.

## Prepare a Python image (shared CI/CD template)

Add these steps after the app's dependencies are installed, using the same interpreter or
venv the app runs with. Set `LOGHUB_PYTHON=/path/to/venv/bin/python` if `python3` on
`PATH` is not that interpreter.

```dockerfile
# ...the app's existing Dockerfile, ending with its dependency install, e.g.
RUN pip install --no-cache-dir -r requirements.txt

# Added by the shared template. The loghub-cli wheel carries the static binary for
# the image's CPU (x86_64 or arm64, glibc or Alpine) and puts `loghub` on PATH.
RUN pip install --no-cache-dir loghub-cli==1.0.0 && loghub install python
```

`pip install loghub-cli` adds no Python dependencies; it only installs the `loghub`
command into the same environment (`/usr/local/bin`, or `<venv>/bin`). Templates that
can't reach PyPI can `COPY` the release binary to `/usr/local/bin/loghub` instead.

`loghub install python` needs network access at build time. It pins OpenTelemetry
**1.46.1 / 0.67b1**, installs only the approved instrumentors that bootstrap recommends
for the installed libraries, runs `pip check`, and prints what it selected and skipped.
The approved list is in [docs/python.md](docs/python.md#approved-instrumentors). It includes
`threading`, which carries trace context into threads and thread pools and adds no spans.

### Libraries and functions without instrumentation

`loghub install python` also installs LogHub's own package, `loghub-instrumentation`, which
adds spans where OpenTelemetry has no instrumentor. It needs no service code:

- **APScheduler 3.x:** one `job <id>` span per job run, with `job.id`, `job.name`,
  `job.func` and `job.scheduled_run_time`. A failing job gets status ERROR.
- **clickhouse-connect:** one `clickhouse.<method>` span per call, with `db.system`,
  `db.name`, `server.address`, `server.port` and `db.statement`. The statement is the SQL,
  including any literal values written into it.
- **Anything else:** `LOGHUB_TRACE_FUNCTIONS=app.billing:run_invoices, app.export:Exporter.build`
  gives one span per call of each listed function or method.

Service code is needed only for business attributes, such as an `order_id`, which no tool
can work out. Supported versions, attributes and limits are in
[docs/python.md](docs/python.md#libraries-and-functions-without-instrumentation).
Startup needs no network.

## Configure and start (deploy)

| Variable | Example (staging) | Becomes |
|---|---|---|
| `LOGHUB_SERVICE_NAME` | `my-api` | `OTEL_SERVICE_NAME` |
| `LOGHUB_ENVIRONMENT` | `staging` | `deployment.environment` and `deployment.environment.name` resource attributes |
| `LOGHUB_OTLP_ENDPOINT` | `http://172.17.0.1:4318` | `OTEL_EXPORTER_OTLP_ENDPOINT` with `OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf` |

**Protocol:** the launcher exports traces, metrics and logs over **OTLP http/protobuf** to
the host Alloy on port **4318**. Give the base URL only; the SDK appends `/v1/traces`,
`/v1/metrics` and `/v1/logs`. Every record the app logs through Python's `logging` module,
from any logger (also those with `propagate: false`), goes to Loki with the trace and span
it was logged in. The app's own log output does not change. `LOGHUB_LOGS=false` (or
`logs = false` in `loghub.toml`) turns log export off. Details:
[docs/python.md](docs/python.md#app-logs).

**Reachability:** the endpoint must be reachable **from inside the app container**.
`127.0.0.1` points at the container itself. Use the Docker bridge gateway
(`172.17.0.1` by default) or `host.docker.internal` with
`--add-host=host.docker.internal:host-gateway`. Check from inside the container with
`loghub doctor python`.

**Settings file:** instead of environment variables, the settings can live in a
`loghub.toml` file in the container's working directory (or the path in `LOGHUB_CONFIG`).
An environment variable that is set wins over the file. Settings for `sudo loghub install`
(the destination URLs) go under a `[host]` table in the same file. Keys, examples and rules:
[docs/loghub-toml.md](docs/loghub-toml.md).

```toml
service_name  = "my-api"
environment   = "staging"
otlp_endpoint = "http://172.17.0.1:4318"
trace_functions = ["myapp.jobs:sync_orders"]
```

**Consistent naming:** set the Docker labels to the same values. Alloy turns them into the
`service_name` and `environment` labels on logs and profiles, so they match the trace and
metric resource.

**Each log line once:** also label the container `loghub.logs=otlp`. Alloy then skips its
stdout, because those lines already arrive over OTLP, and still reads its stderr, which
carries crash output that never goes through `logging`. Without the label, logged lines
arrive twice: once from container output and once over OTLP. See
[docs/alloy.md](docs/alloy.md#container-logs-and-otlp-logs).

### Example: a Gunicorn service

Keep the service's existing Gunicorn arguments exactly as they are and put
`loghub run python --` in front. The command below is an example; copy your service's
real `CMD` verbatim.

```sh
# before
gunicorn myapp.wsgi:application --bind 0.0.0.0:8000 --workers 4 --timeout 120 --access-logfile -

# after
docker run -d --name my-api \
  --label loghub.service=my-api --label loghub.environment=staging --label loghub.logs=otlp \
  -e LOGHUB_SERVICE_NAME=my-api \
  -e LOGHUB_ENVIRONMENT=staging \
  -e LOGHUB_OTLP_ENDPOINT=http://172.17.0.1:4318 \
  --stop-timeout 30 \
  -p 8000:8000 my-api:<tag> \
  loghub run python -- gunicorn myapp.wsgi:application --bind 0.0.0.0:8000 --workers 4 --timeout 120 --access-logfile -
```

In a Dockerfile, use exec form so Gunicorn stays PID 1 and receives `SIGTERM`:
`CMD ["loghub","run","python","--","gunicorn","myapp.wsgi:application","--bind","0.0.0.0:8000","--workers","4","--timeout","120","--access-logfile","-"]`.

If the command needs environment variables, keep JSON form and start the shell command with
`exec`, so `sh` expands the variable and then replaces itself:
`CMD ["sh", "-c", "exec loghub run python -- gunicorn app:app --workers ${WORKERS:-2}"]`.
Shell form (`CMD sh -c '...'`) leaves `/bin/sh` as PID 1, and `SIGTERM` never reaches
Gunicorn. In an entrypoint script, the last line must be `exec loghub run python -- ...`.

- **Existing launcher:** if the command already starts with `opentelemetry-instrument`,
  loghub does not wrap it a second time.
- **Escape hatch:** `LOGHUB_DISABLED=true` starts the app untouched.
- **`--stop-timeout 30`:** this leaves room for the final metrics flush. See the gunicorn
  notes in [docs/python.md](docs/python.md).

## Verify in staging

Send some traffic to the service, then check (using the example names):

| Signal | Where | Query |
|---|---|---|
| Logs | Grafana → Explore → Loki | `{service_name="my-api", environment="staging"}`, including Gunicorn access lines |
| Host metrics | Prometheus/Mimir | `node_load1` and `count by (instance) (node_uname_info)`: one series per EC2 host |
| App metrics | Prometheus/Mimir | `target_info{job="my-api"}` and `count by (__name__) ({job="my-api"})` (Alloy maps `service.name` to `job`) |
| Traces | Tempo (TraceQL) | `{resource.service.name="my-api" && resource.deployment.environment="staging"}`: one server span per request, with outbound HTTP/DB spans as children |
| CPU profiles | Pyroscope | `process_cpu:cpu:nanoseconds:cpu:nanoseconds{service_name="my-api"}`: a flame graph with Python/Gunicorn frames |

Also check:

- `sudo loghub doctor` on the host and `docker exec my-api loghub doctor python`
  in the container. All checks should be OK:

  ```text
  OK    LOGHUB_SERVICE_NAME       my-api
  OK    LOGHUB_ENVIRONMENT        staging
  OK    LOGHUB_OTLP_ENDPOINT      http://172.17.0.1:4318
  OK    otel overrides            none set
  SKIP  trace functions           LOGHUB_TRACE_FUNCTIONS not set
  OK    opentelemetry-instrument  /usr/local/bin/opentelemetry-instrument
  OK    otel packages             python3 imports opentelemetry.instrumentation
  OK    collector                 172.17.0.1:4318 reachable
  ```

  `otel overrides` is a WARN when a variable that wins over LogHub's settings is set, such as
  `OTEL_CONFIG_FILE` or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`. See
  [docs/python.md](docs/python.md). A WARN does not change the exit code.
- The env and labels match: the `service_name`/`environment` labels in Loki and Pyroscope
  equal the trace resource attributes.
- `docker stop my-api` exits cleanly within the stop timeout, and the container's
  exit code is Gunicorn's.

## What has been verified, and what has not

**Verified in this build** (pinned Go 1.27.5 container, Docker Desktop, amd64 host):

- gofmt, vet, test, `-race` and coverage, both as root and as uid 1000.
- Static linux/amd64 and linux/arm64 builds. `version` runs natively on amd64 and under
  emulation on arm64.
- `docker-smoke.sh` on python:3.12-slim:
  - the real `pip` install and instrumentor selection
  - Gunicorn starts with `--network none`
  - a fake OTLP receiver got `POST /v1/traces` and `/v1/metrics`
- `loghub install` inside `grafana/alloy:v1.22.1`, with the real `alloy fmt` and a faked
  `systemctl`:
  - the existing `config.alloy` is kept byte-for-byte
  - the second run is a no-op
  - `alloy run` loaded the existing and LogHub pipelines together with no config errors

**Needs staging (or a disposable EC2) verification:**

- A real apt/dnf install of Alloy from the Grafana repos.
- systemd activation with the `User=root` drop-in, and rollback on a real service.
- eBPF profiling on a real kernel.
- Docker log collection and label mapping against a live daemon.
- Delivery to the real Loki, Prometheus, Tempo and Pyroscope, which also needs the real
  URLs and any auth.
- Metrics from several Gunicorn workers.
- Gunicorn `--preload`.
- Ports 4317/4318 already taken by a non-Alloy process.
- The GitHub Actions workflows (linted with actionlint, never run).
