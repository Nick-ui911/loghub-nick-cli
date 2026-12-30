# Grafana Alloy setup (`loghub install`)

`sudo loghub install` runs once per EC2 host (Linux). It installs Grafana Alloy,
or reuses the Alloy already on the host, and applies one LogHub-managed pipeline
file, `loghub.alloy`. The code is in `internal/alloy`; the pipeline template is
`internal/alloy/loghub.alloy.tmpl`.

## The four destinations

Each one is a write route, not a UI address. All four are required.

| Flag | Env default | What it is | Fixture example |
|------|-------------|------------|-----------------|
| `--loki-url` | `LOGHUB_LOKI_URL` | Loki push API | `https://loki.staging.test/loki/api/v1/push` |
| `--prometheus-url` | `LOGHUB_PROMETHEUS_URL` | Prometheus remote-write | `https://prometheus.staging.test/api/v1/write` |
| `--tempo-url` | `LOGHUB_TEMPO_URL` | Tempo OTLP/HTTP endpoint (Alloy adds `/v1/traces`) | `https://tempo.staging.test:4318` |
| `--pyroscope-url` | `LOGHUB_PYROSCOPE_URL` | Pyroscope base URL | `https://pyroscope.staging.test` |

The production URLs are not decided yet. Grafana's homepage URL is not a write
route, and loghub does not try to guess routes from it.

Destinations are checked before anything else happens: no command runs and no
file is touched. A URL is rejected when:

- it is empty or cannot be parsed;
- its scheme is not `http` or `https`, or it has no host;
- it still contains a placeholder: `REPLACE`, `CHANGE_ME`, `<`, `>`, `{{` or `}}`;
- its host is a reserved placeholder: `*.invalid`, `*.example`, or `example.com`,
  `example.org`, `example.net` and their subdomains.

The error names every bad destination, with its flag and environment variable.

## Options

Each option has a flag, an environment variable and a key under `[host]` in
`loghub.toml`. A flag wins over the variable, which wins over the file. For the
list options, one `--label` or `--log-file` flag replaces the whole list from the
variable or the file.

**On Elastic Beanstalk** (when `/opt/elasticbeanstalk/bin/get-config` exists),
every `loghub` command also reads the environment's `LOGHUB_*` properties. They
rank between real variables and `loghub.toml`, so per-environment values (for
example `LOGHUB_ENVIRONMENT=prod`) need no code in the deploy hook. Other
properties are ignored. If the properties cannot be read, loghub says so on
stderr and goes on without them.

| Flag | Env | `[host]` key | What it does |
|------|-----|--------------|--------------|
| `--tenant-id 15` | `LOGHUB_TENANT_ID` | `tenant_id = "15"` | Sends `X-Scope-OrgID: 15` to all four destinations (`tenant_id` on `loki.write`, a header on the other three). Empty sends none. |
| `--otlp-listen docker0` | `LOGHUB_OTLP_LISTEN` | `otlp_listen = "docker0"` | Where the OTLP receiver listens: an IP, or an interface name resolved to its IPv4 at install time. Empty (the default) is `0.0.0.0`. |
| `--label env=test` (repeatable) | `LOGHUB_LABELS` (`a=1,b=2`) | `labels = { env = "test" }` | Static labels for metrics, logs, spans and profiles. |
| `--log-file path=/x.log,job=x[,name=value...]` (repeatable) | `LOGHUB_LOG_FILES` (entries separated by `;`) | `[[host.log_files]]` with `path`, `job` and any other labels (`log_type`, `namespace`, ...) | Extra log files to tail, each with its own `job` and labels. `path` may be a glob. Read from the end on first sight (`tail_from_end`), so old lines are not sent again. |
| `--take-over` | `LOGHUB_TAKE_OVER=true` | `take_over = true` | Moves existing configs that conflict with LogHub aside instead of stopping. See [Taking over](#taking-over-an-existing-config). |
| `--eb-logs=false` | `LOGHUB_EB_LOGS=false` | `eb_logs = false` | The [Elastic Beanstalk log preset](#elastic-beanstalk-log-preset). On by default on Elastic Beanstalk hosts, off elsewhere. |

Rules the options are checked against (before anything happens, like the URLs):

- tenant: at most 150 characters, no spaces, commas or control characters;
- label names match `[a-zA-Z_][a-zA-Z0-9_]*`, do not start with `__`, appear once,
  and are not `instance` or `service_instance_id` (loghub sets those); values
  are not empty and contain no commas;
- log files have an absolute `path` and a `job`, each path once; their other
  fields follow the label-name rules.

**Interface addresses.** `docker0` is resolved when install runs. If it does not
exist (Docker not started), install prints a `WARNING`, listens on `0.0.0.0` for
now, and binds `docker0` on the next run. With `docker0`, the systemd drop-in
also orders Alloy after Docker (see below): Alloy cannot bind an address that
does not exist yet, and its OTLP receiver exits instead of retrying.

**`env` and `service_name` come from the app settings.** Unless a label gives
them, `loghub install` adds `env` = `environment` and `service_name` =
`service_name` from the top of the same `loghub.toml` (or `LOGHUB_ENVIRONMENT` /
`LOGHUB_SERVICE_NAME`). So the fixed labels are the only ones to write in `[host]`.

**How labels are added.** A static label is added only where the data does not
already have it; nothing is overwritten. So a container's `environment` or
`service_name` (from its `loghub.*` Docker labels) stays as it is, and `env`
from `--label` is a separate label. `instance` is always this host's name. App
OTLP metrics arrive with `instance` set to the app's `service.instance.id`; it is
kept as `service_instance_id`, and `instance` becomes the host name.

| Signal | Where the labels are added | Kind |
|--------|----------------------------|------|
| Metrics (host and app) | `prometheus.relabel "loghub"` | series labels |
| Logs (containers, files and OTLP) | `loki.relabel "loghub"` | stream labels |
| Spans | `otelcol.processor.attributes "loghub"`, action `insert` | **span** attributes (`span.env` in TraceQL), not resource attributes |
| Profiles | `discovery.relabel "loghub_profiles"` | profile labels; host processes (nginx, ...) get `service_name` from the app settings, container processes keep their container's |

### Example: one EB service, settings only in loghub.toml

The service's `loghub.toml` (the app reads the top, `loghub install` reads `[host]`
and takes `env` and `service_name` from the top):

```toml
service_name  = "aws-inventory"
environment   = "test"                  # EB property LOGHUB_ENVIRONMENT overrides it
otlp_endpoint = "http://172.17.0.1:4318"

[host]
loki_url       = "http://loghub.msg91.com:3100/loki/api/v1/push"
prometheus_url = "http://loghub.msg91.com:9009/api/v1/push"
tempo_url      = "http://loghub.msg91.com:4318"
pyroscope_url  = "http://loghub.msg91.com:4040"
tenant_id      = "15"
otlp_listen    = "docker0"
labels         = { company = "Walkover", product = "MSG91", service_type = "test" }
take_over      = true
# No [[host.log_files]]: the app's log records arrive over OTLP, and the
# Elastic Beanstalk preset tails nginx, web.stdout.log, eb-engine.log and messages.
```

The host step is one line, with no logic (an EB `postdeploy` hook, or the
launch template / AMI for all services):

```sh
curl -fsSL https://github.com/Nick-ui911/loghub-nick-cli/releases/latest/download/install.sh | sh && LOGHUB_CONFIG=/var/app/current/loghub.toml loghub install
```

The same with flags only:

```sh
sudo loghub install \
  --loki-url       http://loghub.msg91.com:3100/loki/api/v1/push \
  --prometheus-url http://loghub.msg91.com:9009/api/v1/push \
  --tempo-url      http://loghub.msg91.com:4318 \
  --pyroscope-url  http://loghub.msg91.com:4040 \
  --tenant-id 15 \
  --otlp-listen docker0 \
  --label env=test --label service_name=aws-inventory \
  --label company=Walkover --label product=MSG91 --label service_type=test \
  --take-over
```

With the same inputs, the next run reports "nothing to do" and does not restart
Alloy, so the hook can run on every deploy.

### Elastic Beanstalk log preset

When `/opt/elasticbeanstalk/bin/get-config` exists, install also tails these files:

| Path | `job` | `log_type` | `namespace` |
|------|-------|------------|-------------|
| `/var/log/nginx/access.log` | `nginx` | `access` | `/log/nginx` |
| `/var/log/nginx/error.log` | `nginx` | `error` | `/log/nginx` |
| `/var/log/web.stdout.log` | `celery` | `elastic-beanstalk-logs` | `/var/log/web` |
| `/var/log/eb-engine.log` | `eb-engine` | `elastic-beanstalk-logs` | `/var/log` |
| `/var/log/messages` | `messages` | `elastic-beanstalk-logs` | `/var/log` |

- All five paths go into the config whether or not the files exist. Alloy's
  `local.file_match` checks every 10 s and starts tailing a file once it
  appears, so no reinstall is needed. A path that never appears logs nothing.
- Only "is this an Elastic Beanstalk host" is decided at install time. Turn the
  preset off with `--eb-logs=false`, `LOGHUB_EB_LOGS=false`, the EB property
  `LOGHUB_EB_LOGS=false` or `eb_logs = false` (in that order of precedence), or
  on elsewhere with `--eb-logs`.
- A `[[host.log_files]]` / `--log-file` entry with the same path wins: its labels
  are used and the file is tailed once.
- Like other log files, each is read from its end on first sight. Lines written
  to a new file before Alloy notices it (up to 10 s) are not sent.
- `--dry-run` lists them as `Extra log file: ... [EB preset]`.

### Container logs and OTLP logs

`loghub run python` sends every record the app logs through Python's `logging`
module over OTLP (see [python.md](python.md#app-logs)). Alloy also reads every
container's stdout and stderr. Without more, each logged line would reach Loki
twice. Alloy cannot tell which containers run under LogHub, so the container
says so with a label:

| Container label | Alloy reads from the container | Arrives over OTLP |
|-----------------|--------------------------------|-------------------|
| none | stdout and stderr (as before) | the app's log records, if it runs under `loghub run python` |
| `loghub.logs=otlp` | **stderr only** | the app's log records |

Set the label where the image or container is defined (`LABEL loghub.logs=otlp`
in the Dockerfile, or `labels:` in compose).

The trade-off:

- **stderr is kept** because it carries what never goes through `logging`: an
  uncaught traceback at startup, a crash before LogHub's hook loads, loghub's own
  errors, and Python's fatal errors. These reach Loki from the container output.
- **A handler that writes to stderr still duplicates.** A `logging` handler on
  `sys.stderr` (Python's default `StreamHandler()` and `basicConfig()`) puts each
  of its lines in both places. Point console handlers at `sys.stdout`
  (`stream: ext://sys.stdout` in a dictConfig) to get each line once.
- **`print()` to stdout is not collected** for a labelled container, because it
  does not go through `logging`.
- No label is the safe default: nothing is lost, and lines from `logging` arrive
  twice. The label is read per container, so other containers on the host
  (sidecars, nginx) keep all their output.

In Alloy, a relabel rule marks the stdout lines of labelled containers (a relabel
`drop` would only strip their labels), and the first stage of `loki.process "loghub"`
drops the marked lines.

## What the pipeline does

All component labels start with `loghub`, so they cannot collide with other
pipelines in the same Alloy. The four write components come first in the file.

- **Logs**: `discovery.docker` (unix:///var/run/docker.sock), then
  `discovery.relabel`, then `loki.source.docker`, then `loki.process` (drops the
  stdout of `loghub.logs=otlp` containers, strips ANSI colours), then
  `loki.relabel`, then `loki.write` (retries on HTTP 429). The first relabel step
  maps container label `loghub.service` to `service_name`, `loghub.environment`
  to `environment`, and the container name to `container`. With `--log-file` or
  the EB preset, `local.file_match` and `loki.source.file` (from the end of each
  file on first sight) feed the same `loki.process`. App log records from the
  OTLP receiver go through `otelcol.exporter.loki` and `loki.process
  "loghub_otlp"` into the same `loki.relabel` and `loki.write` (see below).
- **Metrics**: host metrics flow from `prometheus.exporter.unix` (its own
  metrics included; container network devices `veth*`, `cali*` and docker ids
  excluded; filesystem mount timeout 5 s) through `prometheus.scrape` (every
  15 s) and `prometheus.relabel "loghub"` to
  `prometheus.remote_write`. App OTLP metrics go through
  `otelcol.exporter.prometheus` and `prometheus.relabel "loghub_app"`
  (`instance` to `service_instance_id`, then `instance` = host name) into the same
  path.
- **Traces and app metrics**: `otelcol.receiver.otlp` listens on gRPC `:4317` and
  HTTP `:4318` (on `0.0.0.0` unless `--otlp-listen` says otherwise; HTTP bodies
  up to 4 MiB), then
  `otelcol.processor.memory_limiter` (refuses data above 20% of host memory,
  spike limit 4%, checked every 1 s), then `otelcol.processor.attributes` (spans
  only), then `otelcol.processor.batch` (2 s or 1024 items). Traces go to Tempo
  through `otelcol.exporter.otlphttp` with a 10 s request timeout, a queue of 32
  batches and retries given up after 60 s.
- **App logs (OTLP)**: from the same receiver, `memory_limiter` and `batch`,
  `otelcol.exporter.loki` turns each record into a JSON line with `body`,
  `traceid`, `spanid`, `severity`, `attributes` (`code.*`, `exception.*`, ...),
  `resources` and `instrumentation_scope` (the logger name). Labels: `job`
  (`service.name`) and `level` from the exporter; `service_name`, `environment`
  and `env` from the resource (`loki.process "loghub_otlp"`); then `instance` (this
  host) and the static labels as for all logs. The exporter's `exporter` and
  per-process `instance` labels are dropped. Logger names, `code.*` and the
  trace IDs stay in the line, not labels. This works with any Loki version.
  To link logs and traces in Grafana, add a derived field on the Loki data
  source with the regex `"traceid":"(\w+)"` pointing at Tempo, and in Tempo's
  "Trace to logs" use the `service_name` label.
- **CPU profiles**: `pyroscope.ebpf` profiles every process on the host
  (`discovery.process`), joined with the container targets so a container's
  processes keep its `service_name`, `environment` and `container` labels. All
  processes get `instance` and the static labels where missing
  (`discovery.relabel "loghub_profiles"`), so host processes such as nginx are
  stored under this service's `service_name`. It sends to `pyroscope.write`.

## What install does, in order

Nothing on the host changes until every pre-check passes.

1. **Validate destinations and options** (see above), then resolve an interface
   name given to `--otlp-listen`.
2. **Check for root.** On a real host (`--root /`) a non-root user gets an error
   telling them to use `sudo`.
3. **Detect the OS** from `/etc/os-release` (`ID`, then `ID_LIKE`). The apt
   family is `ubuntu` and `debian`; the rpm family is `amzn`, `rhel`, `centos`,
   `rocky`, `almalinux` and `fedora`. Anything else is unsupported.
4. **Detect Alloy.** It counts as installed if `alloy` is on `PATH` or
   `systemctl list-unit-files alloy.service` lists the unit.
5. **Choose the target and check for conflicts.** Alloy's env file is
   `/etc/default/alloy` (apt) or `/etc/sysconfig/alloy` (rpm). Its
   `CONFIG_FILE` decides where loghub writes:
   - `CONFIG_FILE` is a directory: write `<dir>/loghub.alloy`. Alloy loads every
     `*.alloy` file in a directory.
   - `CONFIG_FILE` is a file `F`: write `dir(F)/loghub.alloy` and switch
     `CONFIG_FILE` to `dir(F)`. `F` keeps loading, so the existing pipeline is
     preserved. This is only allowed when `dir(F)` holds no other `*.alloy`
     files.
   - On a fresh install, `CONFIG_FILE` points straight at
     `/etc/alloy/loghub.alloy`. The package's sample `config.alloy`, which
     writes to localhost:9090, is left on disk but not loaded.
   - With `--take-over`, conflicts caused by one existing config file become a
     plan to move that file aside (see below).
6. **Install Alloy on a fresh host**, from Grafana's package repository:
   - apt: the key from `https://apt.grafana.com/gpg.key` goes to
     `/etc/apt/keyrings/grafana.gpg`, the repo line
     `deb [signed-by=/etc/apt/keyrings/grafana.gpg] https://apt.grafana.com stable main`
     goes to `/etc/apt/sources.list.d/grafana.list`, then `apt-get update` and
     `apt-get install -y alloy`.
   - rpm: `/etc/yum.repos.d/grafana.repo` points at `https://rpm.grafana.com`,
     then `dnf install -y alloy` (or `yum` when there is no `dnf`).
7. **Validate the config.** The rendered config is written to a temp file
   outside the config directory and checked with `alloy fmt`. If that fails,
   nothing is written. `alloy fmt` checks syntax only, not component
   arguments; the template's arguments were checked against Alloy v1.22.1
   during development (see below).
8. **Skip if nothing changed.** When the managed file, the env file and the
   drop-in already match, and the service is active and enabled, install
   reports "nothing to do" and does not restart (`Result.Changed=false`).
9. **Activate**, in this order:
   - Back up every file it will touch, in memory: the managed config, the env
     file, the drop-in, and with `--take-over` each file it moves and its
     `.loghub-disabled` copy.
   - Record `systemctl is-active alloy` and `systemctl is-enabled alloy`.
   - With `--take-over`, write each `<file>.loghub-disabled` copy and then remove
     `<file>`.
   - Write each file atomically (a hidden temp file, then rename). The order is
     config, then drop-in, then env file, so `CONFIG_FILE` only moves once the
     config exists.
   - Run `systemctl daemon-reload`, `systemctl enable alloy` and
     `systemctl restart alloy`.
   - Confirm `systemctl is-active alloy` says `active` twice in a row, polling
     up to 6 times about 2 s apart.

Host commands run in this order, all by bare name (never absolute paths):

```
systemctl list-unit-files alloy.service            # only if `alloy` is not on PATH
curl -fsSL https://apt.grafana.com/gpg.key         # fresh apt host
gpg --batch --yes --dearmor -o <root>/etc/apt/keyrings/grafana.gpg <tmp>
apt-get update
apt-get install -y alloy                           # rpm instead: dnf|yum install -y alloy
alloy fmt <tmp>
systemctl is-active alloy
systemctl is-enabled alloy
systemctl daemon-reload                            # the rest is skipped when nothing changed
systemctl enable alloy
systemctl restart alloy
systemctl is-active alloy                          # repeated until active twice in a row (max 6)
```

## The systemd drop-in

loghub writes `/etc/systemd/system/alloy.service.d/loghub.conf`:

```
[Service]
User=root
Restart=always
RestartSec=5
```

With `--otlp-listen docker0` it also has:

```
[Unit]
After=docker.service
Wants=docker.service
```

so after a reboot Alloy starts once Docker has created `docker0`.

The packaged unit runs as the unprivileged `alloy` user. `pyroscope.ebpf` has to
load eBPF programs, which needs root, and the docker pipelines read
`/var/run/docker.sock`. Running Alloy as root gives it full access to the host,
so treat the host's Alloy config as root-level code.

## CONFIG CONFLICT rules

On a host that already has Alloy, install stops with `CONFIG CONFLICT` and
changes nothing when any of these is true. Every conflict found is listed.

1. The env file is missing, has no `CONFIG_FILE`, or `CONFIG_FILE` points to a
   path that does not exist.
2. `CUSTOM_ARGS` mentions `.alloy` or `/etc/alloy`, so a config path is passed
   outside `CONFIG_FILE`.
3. `CONFIG_FILE` is a file, and its directory holds other `*.alloy` files that
   would start loading once loghub switches to the directory.
4. A config Alloy already loads declares `otelcol.receiver.otlp`.
5. A config Alloy already loads mentions `:4317` or `:4318`. This rule is
   deliberately conservative: even an exporter to a local collector counts,
   because that collector would hold the port.
6. A config Alloy already loads uses a component label starting with `loghub`.
7. A `loghub.alloy` exists that does not start with loghub's header, so loghub
   did not write it.

Lines starting with `//` are ignored for rules 4 to 6. To resolve a conflict,
edit the existing config by hand (or move the extra files away), then re-run
`loghub install`, or use `--take-over` for rules 3 to 7.

### Taking over an existing config

`--take-over` is opt-in; without it, the rules above stop install. With it, each
file named by rules 3 to 7 is moved aside: its content is written to
`<file>.loghub-disabled` (Alloy loads only `*.alloy` files) and the file is
removed. Install prints the top-level blocks that stop loading with it, for
example:

```
Taking over: /etc/alloy/config.alloy moves to /etc/alloy/config.alloy.loghub-disabled; these blocks stop loading: logging, otelcol.receiver.otlp "default"
```

Files that do not conflict keep loading. Rules 1 and 2 (the service setup)
still stop install, because moving a file cannot fix them. On the next run there
is nothing left to move, so it is a no-op. If whatever wrote the old config (an
older deploy script) writes it again, the next run moves it aside again and
restarts Alloy, so remove that script in the same change.

An earlier `.loghub-disabled` copy of the same file is replaced; a failed
activation restores it (see Rollback).

## Rollback

If activation fails (a file write fails, a `systemctl` step fails, or Alloy does
not stay active), loghub:

1. Restores every file it had already written or removed from the in-memory
   backup, and deletes files that did not exist before. Files moved by
   `--take-over` are back, and an earlier `.loghub-disabled` copy is restored.
2. If it had already touched the service: runs `systemctl daemon-reload`,
   restores enabled/disabled, and restores the run state (`restart` if Alloy was
   active before, `stop` if it was not).

The error says the changes were rolled back. If the rollback itself fails, the
error says `ROLLBACK ALSO FAILED` and includes both errors. A write failure caused
by permissions (EACCES) reports `permission denied writing <path>` and rolls back
the same way.

A package installed by a failed run is not removed. Likewise the Grafana repo
and keyring files stay in place if the package install fails.

## Dry run

`loghub install --dry-run` prints the plan without changing anything: the OTLP
listen address (and the interface it came from), whether a tenant is set (the
value is masked as `*`), the labels, the extra log files (EB preset files marked
`[EB preset]`), whether Alloy would be
installed, the target paths and whether each would be created, updated or
removed, the new `CONFIG_FILE`, what `--take-over` would move, and any conflicts
(conflicts still return an error). It runs only `systemctl list-unit-files` (when `alloy` is not on PATH)
and `alloy fmt` on a temp file. On a host without Alloy the `alloy fmt` check is
skipped.

## Finding the managed config

`alloy.FindManagedConfig(root)` reads `CONFIG_FILE` from the env file and
returns `<dir>/loghub.alloy`, where `<dir>` is `CONFIG_FILE` itself if it is a
directory, else its parent. Without an env file it returns
`/etc/alloy/loghub.alloy`.

## What has been verified

- The rendered template, without options (`testdata/loghub.alloy.golden`, 23
  components), with every option (`testdata/loghub-options.alloy.golden`, 25
  components) and for an EB host with no `[[host.log_files]]`
  (`testdata/loghub-eb.alloy.golden`, 25 components), was checked with the
  official `grafana/alloy:v1.22.1` and `v1.12.2` images (1.12.2 is what the EB
  hosts pin today):
  - `alloy fmt` exits 0 and its output equals the file byte for byte.
  - `alloy run` for about 15 s evaluates every `loghub` component with no
    evaluation errors. In the container, only runtime errors appear: no docker
    socket, eBPF not permitted, no udev data.
  - With `--network host` on the Docker VM, the receiver binds `172.17.0.1`
    (docker0), accepts `POST /v1/traces` (HTTP 200), and refuses
    `127.0.0.1:4318`. Without docker0 the receiver component exits, which is
    why the drop-in orders Alloy after Docker.
  - The `prometheus.exporter.unix` target already carries `instance` = host
    name, so "add where missing" keeps it.
  - A relabel probe showed the "add where missing" rule (`regex = "^$"`) keeps
    an existing value and fills a missing one, with `$` kept literally.
  - A negative control (a misspelled attribute) is rejected by `alloy run` and
    accepted by `alloy fmt`, which is why fmt is only a syntax gate.
- End to end on both versions, with the EB config, a local `grafana/loki:3.5.0`
  (no auth) and the Docker socket: OTLP log records from `loghub run python`
  reach Loki with `service_name`, `env`, `environment`, `level`, `job`, the static
  labels and `instance`, and `traceid`/`spanid` in the line. A `loghub.logs=otlp`
  container sends only its stderr (a startup traceback arrived); each logged line
  arrives once; an unlabelled container keeps stdout and stderr. An EB preset
  file created after Alloy started was tailed without a reinstall, and the four
  missing preset paths logged nothing for the whole run.
- The relabel `drop` on a `loki.source.docker` line removes its labels but still
  forwards the line (both versions), which is why stdout lines are marked and
  dropped in `loki.process` instead.
- The install, conflict, rollback and dry-run logic is covered by unit tests,
  using a fake runner and a temp-dir root.

Not yet verified:

- Real package install from the Grafana repositories.
- Real systemd activation with the drop-in.
- eBPF profiling on a real kernel.
- Docker log collection on a real EC2/EB host (verified only on Docker Desktop).
- Delivery to the real Loki, Prometheus, Tempo and Pyroscope endpoints, and that
  they accept the tenant header.
- The labels as they arrive in the real Loki, Prometheus, Tempo and Pyroscope.
- Whole-host process discovery: in an unprivileged container it sees only its
  own process (`/proc/<pid>/exe` is not readable); on a host Alloy runs as root.
- Reading Elastic Beanstalk properties with `get-config environment` on a real
  EB instance (tested with a fake only).
- Whether another process on the host already holds port 4317 or 4318.
