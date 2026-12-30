# loghub.toml

## What it is

`loghub.toml` is one optional file that holds all LogHub settings for a service, the way
`newrelic.ini` does for New Relic. You write it yourself and commit it with the service, next to
`requirements.txt` and the `Dockerfile`:

```
billing-api/
├── app.py
├── requirements.txt
├── Dockerfile
└── loghub.toml
```

Without the file, LogHub works exactly as it does today, from environment variables only.

### Why a file

With environment variables only:

- settings are spread across the Dockerfile, docker-compose and CI;
- long values such as `LOGHUB_TRACE_FUNCTIONS` sit on one hard-to-read line;
- a typo such as `LOGHUB_SERVCE_NAME` is silently ignored.

The file keeps everything in one place, allows comments and lists, and rejects unknown keys.

## Example

```toml
# loghub.toml: all LogHub settings for this service

service_name  = "billing-api"
environment   = "staging"
otlp_endpoint = "http://172.17.0.1:4318"

# functions to trace that have no library instrumentation (module:qualname)
trace_functions = [
  "app.jobs:sync_orders",
  "app.reports:build_daily",
]

# instrumentors to switch off for this service (entry point names)
disabled_instrumentations = ["jinja2", "pymemcache"]

# used only by `sudo loghub install` on the host
[host]
loki_url       = "http://loghub.example.com:3100/loki/api/v1/push"
prometheus_url = "http://loghub.example.com:9009/api/v1/push"
tempo_url      = "http://loghub.example.com:4318"
pyroscope_url  = "http://loghub.example.com:4040"
```

Top-level keys are for the app (`loghub run python`, `loghub install python`). Keys under
`[host]` are for the host (`sudo loghub install`). In TOML, every key after the `[host]` line
belongs to that table, so keep app keys above it.

## Settings

Each key becomes the environment variable LogHub already reads.

| Key | Environment variable | Used by |
|---|---|---|
| `service_name` | `LOGHUB_SERVICE_NAME` | `loghub run python` |
| `environment` | `LOGHUB_ENVIRONMENT` | `loghub run python` |
| `otlp_endpoint` | `LOGHUB_OTLP_ENDPOINT` | `loghub run python` |
| `trace_functions` (list) | `LOGHUB_TRACE_FUNCTIONS` (joined with commas) | the app, through loghub-instrumentation |
| `disabled_instrumentations` (list) | `OTEL_PYTHON_DISABLED_INSTRUMENTATIONS` (joined with commas) | the app, through opentelemetry-instrument |
| `disabled = true` | `LOGHUB_DISABLED=true` | `loghub run python` (starts the app without LogHub) |
| `logs = false` | `LOGHUB_LOGS=false` | `loghub run python` (keeps the app's log records out of OTLP; on by default) |
| `python` | `LOGHUB_PYTHON` | `loghub install python`, `loghub doctor python` |

Under `[host]`:

| Key | Environment variable | Used by |
|---|---|---|
| `loki_url` | `LOGHUB_LOKI_URL` | `sudo loghub install` on the host |
| `prometheus_url` | `LOGHUB_PROMETHEUS_URL` | `sudo loghub install` |
| `tempo_url` | `LOGHUB_TEMPO_URL` | `sudo loghub install` |
| `pyroscope_url` | `LOGHUB_PYROSCOPE_URL` | `sudo loghub install` |
| `tenant_id` | `LOGHUB_TENANT_ID` | `sudo loghub install` (X-Scope-OrgID on all four destinations) |
| `otlp_listen` | `LOGHUB_OTLP_LISTEN` | `sudo loghub install` (an IP or an interface such as `docker0`) |
| `labels` (table) | `LOGHUB_LABELS` (`name=value` joined with commas) | `sudo loghub install` (static labels) |
| `[[host.log_files]]` (`path`, `job`, other labels such as `log_type`, `namespace`) | `LOGHUB_LOG_FILES` (entries joined with `;`) | `sudo loghub install` (extra log files) |
| `take_over = true` | `LOGHUB_TAKE_OVER=true` | `sudo loghub install` (move conflicting configs aside) |
| `eb_logs = false` | `LOGHUB_EB_LOGS=false` | `sudo loghub install` (Elastic Beanstalk log preset; on by default on EB hosts) |

`loghub install` also takes the `env` and `service_name` labels from the top-level
`environment` and `service_name`. On Elastic Beanstalk, `LOGHUB_*` environment
properties rank between variables and this file.

What each one does, with a full example: [docs/alloy.md](alloy.md#options).

`disabled_instrumentations` takes OpenTelemetry entry point names, which are not always the
package name: `kafka-python` is `kafka`, `boto3sqs` is `boto3`.

## How LogHub finds and uses the file

Every `loghub` command reads the file first, so `run python`, `install python`, `install`
and `doctor` all see its settings.

```
loghub run python -- gunicorn app:app
        │
        ▼
1. Find the file: $LOGHUB_CONFIG if set, otherwise loghub.toml in the current folder
        │
        ▼
2. Read it. An unknown key or a wrong type stops LogHub with an error naming the key.
        │
        ▼
3. Turn each key into its environment variable (table above)
        │
        ▼
4. Continue exactly as today
```

- **No file in the current folder:** fine, LogHub uses environment variables only.
- **`LOGHUB_CONFIG` names a file that does not exist:** error. You asked for that file, so a
  missing one is a mistake, not a default.
- **Any error in the file** (unknown key, wrong type, broken syntax) stops every command
  with exit code 1 before it does anything:

  ```
  Error: config loghub.toml: unknown setting servce_name
  ```

- **One exception: an unknown key under `[host]`** stops only `sudo loghub install`. The app
  commands ignore it. A newer loghub may add host settings, and an app image built with an
  older loghub must keep starting when the shared file gains one. The host install still
  refuses, because it cannot apply a setting it does not know:

  ```
  Error: config loghub.toml: unknown setting host.tenant_id (this loghub is older than the file; upgrade it)
  ```

`loghub doctor python` checks the values that came from the file, the same as values set as
environment variables.

### Environment variables win

When a setting is in both the file and an environment variable, the environment variable is used.
A variable that is set but empty counts as not set, so the file's value is used.
Keep the normal values in the file, and override one value per server when needed:

```yaml
# docker-compose on the production server
environment:
  LOGHUB_ENVIRONMENT: production   # replaces "staging" from loghub.toml
```

## Using it

### In a Python Docker image

```dockerfile
WORKDIR /app
COPY loghub.toml /app/loghub.toml
CMD ["loghub", "run", "python", "--", "gunicorn", "app:app"]
```

`loghub run python` looks in the current folder, which is the image's `WORKDIR`.

### On the host

```sh
cd /etc/loghub && sudo loghub install
# or
sudo LOGHUB_CONFIG=/etc/loghub/loghub.toml loghub install
```

`sudo` drops most environment variables by default, so `export LOGHUB_CONFIG=...` followed by
`sudo loghub install` does not pass it on. Put the variable after `sudo`, or run from the file's
folder.

---

## Behind the scenes: how LogHub reads TOML

This part is for people working on LogHub's code. The loader is `internal/cli/config.go`.
`Run()` calls it before any command, because flag defaults and commands read `Deps.Environ`.
It decodes the file into a struct with the `BurntSushi/toml` library, rejects keys the struct
does not have, and appends one `KEY=value` entry per setting whose variable is not already
set. A set variable is never duplicated: with two copies, C programs (`getenv`) would read
the first and Python the last.

### What TOML is

**TOML** means **Tom's Obvious, Minimal Language**. Tom Preston-Werner, a co-founder of GitHub,
created it in 2013 as a settings format that is easy to read and has few rules. Python's
`pyproject.toml` and Rust's `Cargo.toml` use it too.

The same settings in three formats:

```toml
# TOML: comments allowed, no indentation rules
service_name = "billing-api"
trace_functions = ["app.jobs:sync_orders"]
```

```json
{
  "service_name": "billing-api",
  "trace_functions": ["app.jobs:sync_orders"]
}
```

```yaml
# YAML: indentation matters
service_name: billing-api
trace_functions:
  - app.jobs:sync_orders
```

JSON allows no comments. In YAML a wrong indent changes the meaning. TOML avoids both problems.

### Three different things

| Thing | What it is | Installed? |
|---|---|---|
| TOML | A writing format, like JSON or CSV | Nothing to install |
| `loghub.toml` | Your settings file | No, you write it in your project |
| `github.com/BurntSushi/toml` | The Go library that reads TOML files | Downloaded only when LogHub is built, then compiled into the binary |

A server or Docker image that runs LogHub needs nothing extra. The TOML reader is inside the
`loghub` binary.

### go.mod: the list of libraries

Go code that LogHub uses but did not write is called a dependency. `go.mod`, in the repository
root, lists them with exact versions, like `requirements.txt` in Python or `package.json` in
Node.js:

```
module github.com/Nick-ui911/loghub-nick-cli

go 1.27.5

require (
	github.com/BurntSushi/toml v1.6.0
	github.com/spf13/cobra v1.10.2
)

require (
	github.com/inconshreveable/mousetrap v1.1.0 // indirect
	github.com/spf13/pflag v1.0.9 // indirect
)
```

| Line | Meaning |
|---|---|
| `module ...` | This project's name. LogHub's packages import each other with it, for example `github.com/Nick-ui911/loghub-nick-cli/internal/python`. |
| `go 1.27.5` | The Go version the project needs. `scripts/go.sh` uses the same version. |
| `github.com/spf13/cobra v1.10.2` | LogHub needs Cobra, version 1.10.2 exactly. Every build uses that version. `github.com/BurntSushi/toml v1.6.0` is the library that reads `loghub.toml`. |
| `// indirect` | LogHub's own code does not import it directly. pflag and mousetrap come with Cobra. When toml was first added it was marked indirect too, until `internal/cli/config.go` imported it and `go mod tidy` moved it to the first list. |

Because the versions are exact, a laptop, GitHub CI and the release build all compile the same code.

### go.sum: the fingerprints

`go.sum` stores a fingerprint (a cryptographic hash) of every library version:

```
github.com/BurntSushi/toml v1.6.0 h1:dRaEfpa2VI55EwlIW72hMRHdWouJeRF7TPYhI+AUQjk=
github.com/BurntSushi/toml v1.6.0/go.mod h1:ukJfTF/6rtPPRCnwkur4qwRxa8vTRFBF0uk2lLoLwho=
```

The first line fingerprints the library's code, the second its own `go.mod`. On every download Go
checks the fingerprint. If one character of the library differs from what was recorded, the build
stops. This protects against a tampered download.

### Where the libraries come from

A Go library's name is also its address: `github.com/BurntSushi/toml` means the code lives at
github.com/BurntSushi/toml. A version is a git tag such as `v1.6.0`.

Go does not usually go to GitHub directly. It asks Go's official mirror first:

```
go build ──► proxy.golang.org ──(first request only)──► github.com/BurntSushi/toml
              keeps a copy
```

- If an author deletes a library from GitHub, the mirror still has it, and builds keep working.
- Fingerprints are also checked against Go's public checksum database, `sum.golang.org`, so
  everyone gets the same code for the same version.
- After the first download, the library stays in a cache on the build machine. With
  `scripts/go.sh` on Windows or macOS this is the Docker volume `loghub-gomod`; on a Linux host it
  is `.cache/mod` in the repository (ignored by git). Library code is never committed.

All four of LogHub's libraries happen to be on GitHub. Others can live anywhere: `golang.org/x/sys`
(the Go team's server), `gopkg.in/yaml.v3`, `go.uber.org/zap`, `gitlab.com/...`.

### Go compared with Node.js and Python

Node.js and Python have a central store that authors upload to. Go has no central store and no
upload step.

```
Node.js:  author ── npm publish ──► registry.npmjs.org ◄── npm install express
Python:   author ── twine upload ─► pypi.org           ◄── pip install flask
Go:       author ── git tag v1.6.0 (on GitHub)          ◄── go get github.com/BurntSushi/toml@v1.6.0
                                     (proxy.golang.org copies it automatically)
```

| | Node.js | Python | Go |
|---|---|---|---|
| Central store | npm (registry.npmjs.org) | PyPI (pypi.org) | None; an automatic mirror (proxy.golang.org) |
| How a version is released | `npm publish` (upload) | `twine upload` (upload) | Push a git tag |
| Package name | Short: `express` | Short: `flask` | Full address: `github.com/spf13/cobra` |
| List of dependencies | `package.json` | `requirements.txt` / `pyproject.toml` | `go.mod` |
| Fingerprints | `package-lock.json` (`integrity`) | hashes in lock files | `go.sum` |
| Where libraries are stored | `node_modules/` in the project | `site-packages` | A shared cache outside the project |
| Separate install step | `npm install` | `pip install` | None; `go build` downloads what is missing |

LogHub itself follows the Go rule: its name is `github.com/Nick-ui911/loghub-nick-cli`, so a git
tag on that repository is a Go release. The `loghub-cli` package on PyPI is separate. It carries
the built binary for people who install with `pip`.

### What happens when LogHub is built

```
scripts/go.sh build ./cmd/loghub
        │
        ▼
1. Read go.mod: cobra 1.10.2, pflag 1.0.9, mousetrap 1.1.0, toml 1.6.0
        │
        ▼
2. In the cache? Use it. Not there? Download it through proxy.golang.org.
        │
        ▼
3. Check each library against go.sum. A mismatch stops the build.
        │
        ▼
4. Compile LogHub and its libraries into one file: the loghub binary
```

### Working with go.mod and go.sum

Go commands update both files; do not edit them by hand.

| Command | What it does |
|---|---|
| `scripts/go.sh get github.com/BurntSushi/toml@latest` | Adds a library, or upgrades it, and updates both files. This is how toml was added. |
| `scripts/go.sh mod tidy` | Removes libraries no longer used and fixes the `// indirect` marks. |

- Commit `go.mod` and `go.sum` together with the code that needs them.
- Never delete `go.sum`; without it, downloads are not checked.
