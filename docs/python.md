# Python instrumentation

LogHub instruments Python apps with OpenTelemetry auto-instrumentation in two steps:

1. **Build time:** the CI template runs `loghub install python` after the app's Python
   dependencies are installed. This installs pinned OpenTelemetry packages into the app's
   Python environment.
2. **Run time:** the container starts as `loghub run python -- <original command>`, for
   example `loghub run python -- gunicorn -w 4 -b 0.0.0.0:8000 app:app`. LogHub maps the
   `LOGHUB_*` variables to `OTEL_*` variables and then replaces itself with
   `opentelemetry-instrument <original command>`.

Startup makes no network calls and installs nothing, so a built image starts offline.

## `loghub install python`

### Interpreter

LogHub uses the first of these that it finds:

1. the interpreter passed by the CLI (`InstallOptions.Python`)
2. `$LOGHUB_PYTHON`, for example `/app/.venv/bin/python`
3. `python3` on `PATH`
4. `python` on `PATH`

It needs Python 3.10 or newer (the `Requires-Python` of the pinned release) and a working
`pip`. Packages go into whatever environment that interpreter uses: a venv or the system
site-packages. On a Debian system Python that is "externally managed" (PEP 668), pip
refuses to install. Use a venv, or the official `python:*` images.

### Pinned versions

The OpenTelemetry release we tested, pinned exactly:

| Package | Version |
|---|---|
| opentelemetry-api | 1.46.1 |
| opentelemetry-sdk | 1.46.1 |
| opentelemetry-exporter-otlp-proto-http | 1.46.1 |
| opentelemetry-distro | 0.67b1 |
| opentelemetry-instrumentation | 0.67b1 |
| approved `opentelemetry-instrumentation-*` | 0.67b1 |

### Approved instrumentors

`opentelemetry-bootstrap` lists an instrumentor for each supported library it finds in the
environment. LogHub installs only the candidates on this list. Every other candidate is
reported as skipped. The whole list was installed together with the core pins on
`python:3.12-slim`, and `pip check` reported no problems.

- Web frameworks and servers: `flask`, `django`, `fastapi`, `starlette`, `asgi`, `wsgi`,
  `tornado`, `falcon`, `pyramid`, `aiohttp-server`
- HTTP clients: `requests`, `urllib`, `urllib3`, `httpx`, `aiohttp-client`
- Databases and caches: `sqlalchemy`, `psycopg2`, `psycopg`, `pymysql`, `pymongo`, `redis`,
  `asyncpg`, `aiopg`, `mysql`, `mysqlclient`, `pymssql`, `cassandra`, `tortoiseorm`, `sqlite3`,
  `dbapi`, `pymemcache`
- Messaging: `kafka-python`, `confluent-kafka`, `aiokafka`, `pika`, `aio-pika`, `boto3sqs`
- Templates: `jinja2`
- Other: `botocore`, `celery`, `grpc`, `logging`, `threading`

`threading` carries trace context into threads and thread pools; it adds no spans. Without
it, spans created in `threading.Thread` or `concurrent.futures.ThreadPoolExecutor` workers
(for example botocore or requests calls) start new traces instead of joining the request's.
It was also install-tested on `python:3.11-slim`.

The names added after the first list (from `tornado` on in each group, plus messaging and
templates) were tested on `python:3.11-slim` and `python:3.12-slim` with their libraries
installed at the versions bootstrap expects. `loghub install python` selected all of them,
`pip check` reported no problems, every one loaded under `opentelemetry-instrument`, and a
SQLite query produced a span.

Each name stands for `opentelemetry-instrumentation-<name>`.

Deliberately not approved:

- `click`, `asyncclick`: they skip only `flask run` and `uvicorn`, so `celery worker` would
  become one span with every task inside it.
- `structlog`, `exceptions`: they emit their own OpenTelemetry log records, which would repeat
  the records LogHub already exports from the `logging` module.
- `asyncio`: traces nothing unless `OTEL_PYTHON_ASYNCIO_*` variables list coroutines.
- `system-metrics`: repeats the host metrics Alloy already collects, once per worker process.
- `openai-v2`, `vertexai`: released on their own version line, not 0.67b1.
- `remoulade`: its newest release (7.2.1) fails on `import remoulade` under Python 3.12, and an
  instrumentor that raises at startup stops the ones after it from loading.

### Libraries and functions without instrumentation

`loghub install python` also installs LogHub's own small package, `loghub-instrumentation`.
Its source is compiled into the `loghub` binary and installed as a wheel, so it needs no
PyPI access of its own and depends only on `opentelemetry-api`,
`opentelemetry-instrumentation` and `wrapt`, which are already there. `opentelemetry-instrument`
loads it like any other instrumentor. It patches a library only once the app imports it,
and any error while patching logs one warning on the `loghub.instrumentation` logger and
leaves the original code in place. To turn it off, set
`OTEL_PYTHON_DISABLED_INSTRUMENTATIONS=loghub`.

**APScheduler 3.x** (tested with 3.10.4 and 3.11.4). Each job run is one span, created in
the thread or event loop that runs the job, so the job's own calls become its children:

- name `job <job id>`, kind INTERNAL, and no parent: every run is its own trace
- attributes `job.id`, `job.name`, `job.func` (the function reference) and
  `job.scheduled_run_time`
- a job that raises gets status ERROR and the recorded exception
- patched: `run_job` and `run_coroutine_job` as imported by the `pool`, `asyncio`, `debug`,
  `gevent`, `tornado` and `twisted` executors
- APScheduler 4.x is not supported. LogHub logs one warning and leaves it alone.

**clickhouse-connect** (tested with 0.7.0 and 1.14.0, sync client; the native async client of
1.x is wrapped the same way but not tested). Each public
client call (`query`, `command`, `insert` and the `_df`, `_np`, `_arrow`, `raw_` and
`_stream` variants) is one span. A call that runs another one inside it, such as
`query_df` calling `query`, still gives a single span:

- name `clickhouse.<method>`, kind CLIENT
- attributes `db.system=clickhouse`, `db.name`, `server.address`, `server.port` and
  `db.statement`: the SQL text, cut to 2000 characters, or `INSERT INTO <table>` for inserts
- a failing call gets status ERROR and the recorded exception
- the urllib3 HTTP request appears as the span's child
- `db.statement` contains the SQL exactly as written. Values passed as query parameters
  are not in it, but literal values written into the SQL are.
- for `_stream` methods the span covers starting the query, not reading the stream

**`LOGHUB_TRACE_FUNCTIONS`** covers anything else, with no code change. List the
functions as `module:function` or `module:Class.method`, separated by commas or spaces:

```sh
LOGHUB_TRACE_FUNCTIONS=app.billing:run_invoices, app.export:Exporter.build
```

- span name `<module>.<qualname>`, kind INTERNAL, attributes `code.namespace` and
  `code.function`
- plain functions, methods, static methods, class methods and `async def` functions work.
  Generators are skipped with a warning.
- an exception is recorded, the span gets status ERROR, and the exception is re-raised
  unchanged
- each function is wrapped right after its module is imported, so a later
  `from app.billing import run_invoices` gets the traced version
- a malformed entry, a module that doesn't exist or a missing name logs one warning, and
  the app starts normally. `loghub doctor python` checks the syntax.
- **limits:** a reference the module stores while it is being imported, for example in a
  dict or a registry, keeps the original function. Spans record the name and timing, not
  the arguments.

Service code is needed only for business attributes, such as an `order_id` on a span,
which no tool can work out on its own.

### What it runs

The commands run in this order. `<py>` is the interpreter chosen above. Each `-c` snippet
starts with a `# loghub:<name>` tag line.

1. `<py> -c '# loghub:inspect …'` prints JSON with the version, `sys.executable`,
   `sys.prefix`, whether it is a venv, and the scripts dir.
2. `<py> -m pip --version`
3. `<py> -m pip install --no-input --disable-pip-version-check <core pins>`
4. `<py> -c '# loghub:bootstrap …'` runs `opentelemetry-bootstrap -a requirements` in-process.
5. `<py> -m pip install --no-input --disable-pip-version-check <approved candidates> <loghub-instrumentation wheel>`.
   The wheel is written to a temp dir from the source inside the binary.
6. `<py> -m pip check`. Any conflict fails the install, and the conflicting packages are
   printed.
7. `<py> -c '# loghub:verify …'` checks that `<scripts dir>/opentelemetry-instrument`
   exists and is executable.

At the end it prints a report: the interpreter, its version, venv or system, the selected
packages, and the skipped packages. If the `opentelemetry-instrument` found on `PATH` is not
the one it just installed, it also prints a warning. For example, a venv whose `bin` dir is
not on `PATH`. In that case, add the venv's `bin` to `PATH` in the runtime image.

## `loghub run python -- <command> [args...]`

### Environment mapping

Required: `LOGHUB_SERVICE_NAME`, `LOGHUB_ENVIRONMENT` and `LOGHUB_OTLP_ENDPOINT`. Each must
be set and not empty. They can also come from `loghub.toml` (`service_name`, `environment`,
`otlp_endpoint`); see [loghub-toml.md](loghub-toml.md). If any are missing, one error names all of them. The endpoint must be
an `http://` or `https://` URL with a host. The Docker labels `loghub.service` and
`loghub.environment` carry the same values.

| Variable | Value | When |
|---|---|---|
| `OTEL_SERVICE_NAME` | `$LOGHUB_SERVICE_NAME` | always (overrides) |
| `OTEL_RESOURCE_ATTRIBUTES` | your attributes + `deployment.environment=$LOGHUB_ENVIRONMENT,deployment.environment.name=$LOGHUB_ENVIRONMENT` | always (merged) |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | `$LOGHUB_OTLP_ENDPOINT` | always (overrides) |
| `OTEL_EXPORTER_OTLP_PROTOCOL` | `http/protobuf` | always (overrides) |
| `OTEL_TRACES_EXPORTER` | `otlp` | only if unset |
| `OTEL_METRICS_EXPORTER` | `otlp` | only if unset |
| `OTEL_LOGS_EXPORTER` | `otlp`, or `none` with `LOGHUB_LOGS=false` | always (overrides) |
| `OTEL_PYTHON_LOG_AUTO_INSTRUMENTATION` | `false` | always (overrides) |

- **Resource attributes:** LogHub keeps your other `OTEL_RESOURCE_ATTRIBUTES` entries. If a
  `deployment.environment`, `deployment.environment.name` or `service.name` entry
  disagrees, LogHub's value wins and a warning goes to stderr. A `service.name` entry is
  dropped, because `OTEL_SERVICE_NAME` sets it. The environment value is percent-encoded.
- **Other overrides:** when LogHub replaces a different value you set, it also prints a
  warning.
- **Logs:** the app's log records go over OTLP; see [App logs](#app-logs).
  `OTEL_PYTHON_LOG_AUTO_INSTRUMENTATION=false` stops the logging instrumentor from adding
  its own root-logger handler, which would send root records a second time.
- **Unchanged variables:** signal-specific settings such as
  `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` are passed through as-is. If you set one, it takes
  precedence in the SDK. So do `OTEL_CONFIG_FILE` (a declarative config file, which replaces
  the `OTEL_*` environment settings entirely) and `OTEL_SDK_DISABLED=true` (which turns
  OpenTelemetry off). `loghub doctor python` reports a WARN naming each of these that is set:
  `OTEL_CONFIG_FILE`, `OTEL_EXPORTER_OTLP_{TRACES,METRICS}_ENDPOINT`,
  `OTEL_EXPORTER_OTLP_{TRACES,METRICS}_PROTOCOL` and `OTEL_SDK_DISABLED=true`. A WARN does not
  change doctor's exit code; only a FAIL does.

### App logs

`loghub-instrumentation` exports every record the app logs through Python's `logging`
module, like New Relic's logs in context. There is nothing to change in the service's code
or logging config.

- **Every logger.** It wraps `logging.Logger.callHandlers`, which each logger runs once per
  record after its level check. So it also gets loggers with `propagate: false` (uvicorn,
  uvicorn.error, uvicorn.access, or the service's own in a dictConfig), whatever their
  handlers. A record below its logger's level is not exported.
- **The app's output is unchanged.** The app's handlers, formatters and levels are not
  touched, and its stdout and files get exactly the same lines as before.
- **Each record carries** the message (`body`, with its `%` arguments applied), severity,
  timestamp, the logger name (as the instrumentation scope), `code.file.path`,
  `code.function.name` and `code.line.number`, `exception.type` / `exception.message` /
  `exception.stacktrace` when there is an exception, `extra=` fields as attributes, and the
  `trace_id` / `span_id` of the span it was logged in. The resource is the same as for
  traces: `service.name`, `deployment.environment`, `service.instance.id`.
- **Never blocks or recurses.** The SDK's batch processor exports from a background thread.
  Its queue holds 2048 records and drops new ones when full (the SDK logs `Queue full,
  dropping Log`). Records from `opentelemetry.*` and `loghub.*` loggers are not exported.
  Anything logged while a record is being exported (such as the SDK's "Invalid type for
  attribute" for an `extra=` object, whose `str()` is exported instead) reaches no handler.
  An error inside the export is reported once as a `LogHub:` warning; the app's handlers
  still run.
- **Pre-fork servers.** Each gunicorn worker exports its own records with its own
  `service.instance.id`; the SDK empties the inherited queue in the child.
- **Off switch:** `LOGHUB_LOGS=false` (or `logs = false` in `loghub.toml`). `loghub doctor
  python` shows whether log export is on.
- **Cost.** Exporting runs in the app process. In a load test that wrote 61 records per
  request, throughput went from 429 to 147 requests/s against traces alone.
  Most apps log far less per request.
- **Last second before a stop.** Records logged in the last second before a SIGTERM may
  be lost when the server re-raises the signal after its own shutdown (uvicorn does): the
  SDK's flush at exit does not run then. Spans have the same limit.

On the host, Alloy turns these records into Loki lines and stops reading the container's
stdout when the container has the label `loghub.logs=otlp`, so each line arrives once.
See [alloy.md](alloy.md#container-logs-and-otlp-logs).

### OTLP endpoint

Traces and metrics go over OTLP **http/protobuf** to the Alloy receiver on the host, at
port **4318**. The SDK appends `/v1/traces` and `/v1/metrics`, so give the base URL only.
The URL must be reachable from inside the container:

- `http://172.17.0.1:4318`: the default Docker bridge gateway. Alloy must listen on that
  address, not only on 127.0.0.1.
- `http://host.docker.internal:4318`: start the container with
  `--add-host=host.docker.internal:host-gateway`.

### Reusing an existing OpenTelemetry launcher

`opentelemetry-instrument` adds its `auto_instrumentation` dir to `PYTHONPATH`. If both
LogHub and your command wrapped the app, it would be instrumented twice. LogHub only maps
the environment and does **not** add a second wrapper when either of these is true:

- the command already starts with `opentelemetry-instrument`, for example
  `loghub run python -- opentelemetry-instrument gunicorn app:app`
- `PYTHONPATH` already contains `opentelemetry/instrumentation/auto_instrumentation`

So an image that already used `opentelemetry-instrument` keeps working: put
`loghub run python --` in front of its command.

### `LOGHUB_DISABLED=true`

This is the escape hatch. LogHub execs the command unchanged: no variable checks, no env
mapping, no wrapper. Use it to rule out instrumentation as a cause of problems, or to run an
image whose build did not run `loghub install python`.

### Signals and exit status

`loghub run python` calls `exec`, which replaces its own process with the wrapper. The
wrapper in turn replaces itself with the app. The app therefore keeps the PID that Docker
started (PID 1 in the container), gets `SIGTERM` from `docker stop` directly, and its exit
status is the container's exit status.

This only holds if nothing sits in between. In a Dockerfile, use JSON (exec) form. If the
command needs environment variables, run it through `sh -c` in JSON form and start it with
`exec`:

```dockerfile
CMD ["sh", "-c", "exec loghub run python -- gunicorn app:app --workers ${WORKERS:-2}"]
```

`sh` expands the variable and then replaces itself, so Gunicorn ends up as PID 1. Shell form
(`CMD sh -c '...'` or `CMD gunicorn ...` without brackets) does not work: Docker wraps it in
another `/bin/sh -c`, that shell stays PID 1, and `SIGTERM` from `docker stop` never reaches
Gunicorn. The same goes for entrypoint scripts: the last line must be
`exec loghub run python -- ...`.

If LogHub cannot start the command, it exits with the usual shell codes:

- 127: command not found
- 126: found but not executable
- 1: configuration errors (missing or invalid variables, or `opentelemetry-instrument` not
  installed)

### gunicorn and other pre-fork servers

The SDK starts in the gunicorn master, and workers are forked from it afterwards. In
SDK 1.46.1 the following run after a fork, through `os.register_at_fork`:

- the batch span and log processors restart their export thread in the child
- `PeriodicExportingMetricReader` restarts its export thread in the child
- the tracer and meter providers reset their locks and refresh process-dependent resource
  attributes

Verified with gunicorn 27.0.1, 2 sync workers, Flask and requests, offline:

- spans were exported from the workers, with one server span per request and the client
  span linked
- each worker reported a different `service.instance.id`

Still to verify in staging:

- **Metrics from several workers.** We have not watched them reach Mimir/Prometheus. Each
  worker should be its own series (distinct `service.instance.id`). Confirm counters do not
  collide or reset.
- **Shutdown when Alloy is unreachable.** The final metrics export retries until the OTLP
  timeout runs out. In the offline test, gunicorn took about 8 s from `SIGTERM` to exit,
  against near-instant with metrics off. That is close to Docker's default 10 s stop grace
  period. Consider `docker stop -t 30` (`stop_grace_period`), or lower
  `OTEL_EXPORTER_OTLP_METRICS_TIMEOUT`. This SDK reads it in **seconds**, with a default of
  10, even though the OTel spec says milliseconds.
- **gunicorn `--preload`.** This loads the app in the master before forking. It is not
  tested yet.
