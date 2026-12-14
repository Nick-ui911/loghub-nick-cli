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

## What the pipeline does

All component labels start with `loghub`, so they cannot collide with other
pipelines in the same Alloy. The four write components come first in the file.

- **Logs**: `discovery.docker` (unix:///var/run/docker.sock), then
  `discovery.relabel`, then `loki.source.docker`, then `loki.write`. The relabel
  step maps container label `loghub.service` to `service_name`,
  `loghub.environment` to `environment`, and the container name to `container`.
- **Metrics**: host metrics flow from `prometheus.exporter.unix` through
  `prometheus.scrape` to `prometheus.remote_write`. App OTLP metrics go through
  `otelcol.exporter.prometheus` to the same remote-write.
- **Traces**: `otelcol.receiver.otlp` listens on gRPC `0.0.0.0:4317` and HTTP
  `0.0.0.0:4318`, then `otelcol.processor.batch`, then `otelcol.exporter.otlphttp`
  to Tempo. OTLP logs are not exported, because apps log to stdout, which the
  docker pipeline already collects.
- **CPU profiles**: `pyroscope.ebpf` profiles the docker containers, with the same
  `service_name` and `environment` labels, and sends to `pyroscope.write`.

## What install does, in order

Nothing on the host changes until every pre-check passes.

1. **Validate destinations** (see above).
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
   - Back up the managed config, the env file and the drop-in, in memory.
   - Record `systemctl is-active alloy` and `systemctl is-enabled alloy`.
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
```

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
`loghub install`.

## Rollback

If activation fails (a file write fails, a `systemctl` step fails, or Alloy does
not stay active), loghub:

1. Restores every file it had already written from the in-memory backup, and
   deletes files that did not exist before.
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

`loghub install --dry-run` prints the plan without changing anything: whether
Alloy would be installed, the target paths and whether each would be created or
updated, the new `CONFIG_FILE`, and any conflicts (conflicts still return an
error). It runs only `systemctl list-unit-files` (when `alloy` is not on PATH)
and `alloy fmt` on a temp file. On a host without Alloy the `alloy fmt` check is
skipped.

## Finding the managed config

`alloy.FindManagedConfig(root)` reads `CONFIG_FILE` from the env file and
returns `<dir>/loghub.alloy`, where `<dir>` is `CONFIG_FILE` itself if it is a
directory, else its parent. Without an env file it returns
`/etc/alloy/loghub.alloy`.

## What has been verified

- The rendered template (`internal/alloy/testdata/loghub.alloy.golden`, fixture
  `.test` URLs) was checked with the official `grafana/alloy:v1.22.1` image:
  - `alloy fmt` exits 0 and its output equals the file byte for byte.
  - `alloy run` for about 15 s completes graph evaluation of all 13 `loghub`
    components with no evaluation errors, and starts the OTLP gRPC (4317) and
    HTTP (4318) servers. In the container, only runtime errors appear: no docker
    socket, eBPF not permitted, no udev data.
  - A negative control (a misspelled attribute) is rejected by `alloy run` and
    accepted by `alloy fmt`, which is why fmt is only a syntax gate.
- The install, conflict, rollback and dry-run logic is covered by unit tests,
  using a fake runner and a temp-dir root.

Not yet verified:

- Real package install from the Grafana repositories.
- Real systemd activation with the drop-in.
- eBPF profiling on a real kernel.
- Docker log collection.
- Delivery to real Loki, Prometheus, Tempo and Pyroscope endpoints.
- Whether another process on the host already holds port 4317 or 4318.
