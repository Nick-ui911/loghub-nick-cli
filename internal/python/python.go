// Package python installs OpenTelemetry instrumentation into an application's
// Python environment and launches the application with it. Owned by the Python workstream.
package python

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/Nick-ui911/loghub-nick-cli/internal/hostexec"
)

// The three deployment variables loghub maps to OpenTelemetry settings.
const (
	EnvServiceName  = "LOGHUB_SERVICE_NAME"
	EnvEnvironment  = "LOGHUB_ENVIRONMENT"
	EnvOTLPEndpoint = "LOGHUB_OTLP_ENDPOINT"
	EnvLogs         = "LOGHUB_LOGS" // false keeps app log records out of OTLP
)

// Tested OpenTelemetry release: core (api/sdk/exporter) and the matching contrib release.
const (
	CoreVersion    = "1.46.1"
	ContribVersion = "0.67b1"
	minPython      = "3.10" // Requires-Python of the pinned release
)

// corePackages are always installed, in this order.
var corePackages = []Package{
	{"opentelemetry-api", CoreVersion},
	{"opentelemetry-sdk", CoreVersion},
	{"opentelemetry-exporter-otlp-proto-http", CoreVersion},
	{"opentelemetry-distro", ContribVersion},
	{"opentelemetry-instrumentation", ContribVersion},
}

// approved lists the instrumentors LogHub installs when bootstrap detects their
// library, all at ContribVersion. Each was install-tested together with the core
// pins on python:3.12-slim (pip check clean); threading also on python:3.11-slim.
var approved = map[string]bool{
	// web frameworks / servers
	"opentelemetry-instrumentation-flask":     true,
	"opentelemetry-instrumentation-django":    true,
	"opentelemetry-instrumentation-fastapi":   true,
	"opentelemetry-instrumentation-starlette": true,
	"opentelemetry-instrumentation-asgi":      true,
	"opentelemetry-instrumentation-wsgi":      true,
	// HTTP clients
	"opentelemetry-instrumentation-requests":       true,
	"opentelemetry-instrumentation-urllib":         true,
	"opentelemetry-instrumentation-urllib3":        true,
	"opentelemetry-instrumentation-httpx":          true,
	"opentelemetry-instrumentation-aiohttp-client": true,
	// databases / caches
	"opentelemetry-instrumentation-sqlalchemy": true,
	"opentelemetry-instrumentation-psycopg2":   true,
	"opentelemetry-instrumentation-psycopg":    true,
	"opentelemetry-instrumentation-pymysql":    true,
	"opentelemetry-instrumentation-pymongo":    true,
	"opentelemetry-instrumentation-redis":      true,
	// other
	"opentelemetry-instrumentation-botocore": true,
	"opentelemetry-instrumentation-celery":   true,
	"opentelemetry-instrumentation-grpc":     true,
	"opentelemetry-instrumentation-logging":  true,
	// carries trace context into threads and thread pools; adds no spans
	"opentelemetry-instrumentation-threading": true,

	// Added after a load test with their libraries on python:3.11-slim and 3.12-slim.
	// web servers
	"opentelemetry-instrumentation-tornado":        true,
	"opentelemetry-instrumentation-falcon":         true,
	"opentelemetry-instrumentation-pyramid":        true,
	"opentelemetry-instrumentation-aiohttp-server": true,
	// messaging
	"opentelemetry-instrumentation-kafka-python":    true,
	"opentelemetry-instrumentation-confluent-kafka": true,
	"opentelemetry-instrumentation-aiokafka":        true,
	"opentelemetry-instrumentation-pika":            true,
	"opentelemetry-instrumentation-aio-pika":        true,
	"opentelemetry-instrumentation-boto3sqs":        true,
	// databases / caches
	"opentelemetry-instrumentation-asyncpg":     true,
	"opentelemetry-instrumentation-aiopg":       true,
	"opentelemetry-instrumentation-mysql":       true,
	"opentelemetry-instrumentation-mysqlclient": true,
	"opentelemetry-instrumentation-pymssql":     true,
	"opentelemetry-instrumentation-cassandra":   true,
	"opentelemetry-instrumentation-tortoiseorm": true,
	"opentelemetry-instrumentation-sqlite3":     true,
	"opentelemetry-instrumentation-dbapi":       true,
	"opentelemetry-instrumentation-pymemcache":  true,
	// templates
	"opentelemetry-instrumentation-jinja2": true,
	// Deliberately not approved:
	//  click, asyncclick: `celery worker` is not on their server skip list, so the whole
	//    worker would become one span with every task inside it
	//  structlog, exceptions: emit their own OpenTelemetry log records, which would repeat
	//    the records loghub-instrumentation already exports from the logging module
	//  asyncio: traces nothing unless OTEL_PYTHON_ASYNCIO_* lists coroutines
	//  system-metrics: repeats the host metrics Alloy collects, once per worker process
	//  openai-v2, vertexai: released on their own version line, not ContribVersion
	//  remoulade: its newest release (7.2.1) fails on `import remoulade` under Python 3.12,
	//    and an instrumentor that raises at startup stops the ones after it from loading
}

// Python snippets run with `<python> -c`. The first line tags each one so test
// fakes can tell them apart.
const (
	inspectScript = `# loghub:inspect
import json, sys, sysconfig
print(json.dumps({"version": "%d.%d.%d" % tuple(sys.version_info[:3]), "executable": sys.executable,
  "prefix": sys.prefix, "venv": sys.prefix != getattr(sys, "base_prefix", sys.prefix),
  "scripts": sysconfig.get_path("scripts")}))`
	bootstrapScript = `# loghub:bootstrap
import sys
from opentelemetry.instrumentation.bootstrap import run
sys.argv = ["opentelemetry-bootstrap", "-a", "requirements"]
run()`
	verifyScript = `# loghub:verify
import os, sys, sysconfig
p = os.path.join(sysconfig.get_path("scripts"), "opentelemetry-instrument")
if not os.access(p, os.X_OK):
    sys.exit("opentelemetry-instrument not found at " + p)
print(p)`
)

// InstallOptions configures Install.
type InstallOptions struct {
	Runner hostexec.Runner
	Python string    // interpreter; empty means $LOGHUB_PYTHON, then python3, then python on PATH
	Out    io.Writer // progress and the selection report
}

// Package is a pinned distribution.
type Package struct{ Name, Version string }

func (p Package) String() string { return p.Name + "==" + p.Version }

// InstallResult reports what Install selected.
type InstallResult struct {
	Python        string    // interpreter used
	PythonVersion string    // e.g. "3.12.4"
	Selected      []Package // everything installed: core packages, approved instrumentors, loghub-instrumentation
	Skipped       []string  // bootstrap candidates that are not approved, with reason
}

type pyInfo struct {
	Version, Executable, Prefix, Scripts string
	Venv                                 bool
}

// Install inspects the environment, selects approved instrumentors from the
// OpenTelemetry bootstrap candidates and installs tested versions.
func Install(ctx context.Context, opts InstallOptions) (*InstallResult, error) {
	r, out := opts.Runner, opts.Out
	if r == nil {
		r = hostexec.OS{}
	}
	if out == nil {
		out = io.Discard
	}
	py, err := findPython(r, opts.Python)
	if err != nil {
		return nil, err
	}

	raw, err := r.Run(ctx, py, "-c", inspectScript)
	if err != nil {
		return nil, fmt.Errorf("inspect Python interpreter %s: %w", py, err)
	}
	var info pyInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, fmt.Errorf("inspect Python interpreter %s: unexpected output %q: %w", py, raw, err)
	}
	if !atLeast(info.Version, minPython) {
		return nil, fmt.Errorf("Python %s (%s) is too old: OpenTelemetry %s requires Python >= %s", info.Version, py, CoreVersion, minPython)
	}
	if _, err := r.Run(ctx, py, "-m", "pip", "--version"); err != nil {
		return nil, fmt.Errorf("pip is not available for %s (%s -m pip --version: %v): install pip in the image before `loghub install python`", py, py, err)
	}
	envKind := "system"
	if info.Venv {
		envKind = "venv"
	}
	fmt.Fprintf(out, "Python %s at %s (%s, prefix %s)\n", info.Version, info.Executable, envKind, info.Prefix)

	fmt.Fprintf(out, "Installing OpenTelemetry %s / %s core packages...\n", CoreVersion, ContribVersion)
	if err := pipInstall(ctx, r, py, corePackages); err != nil {
		return nil, err
	}

	raw, err = r.Run(ctx, py, "-c", bootstrapScript)
	if err != nil {
		return nil, fmt.Errorf("list instrumentation candidates (opentelemetry-bootstrap): %w", err)
	}
	instr, skipped := selectInstrumentors(string(raw))
	tmp, err := os.MkdirTemp("", "loghub-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	wheel, own, err := writeInstrumentationWheel(tmp)
	if err != nil {
		return nil, fmt.Errorf("write the %s wheel: %w", InstrumentationName, err)
	}
	fmt.Fprintf(out, "Installing %d instrumentation packages...\n", len(instr)+1)
	if err := pipInstall(ctx, r, py, instr, wheel); err != nil {
		return nil, err
	}
	instr = append(instr, own)

	if raw, err := r.Run(ctx, py, "-m", "pip", "check"); err != nil {
		detail := strings.TrimSpace(string(raw))
		if detail == "" {
			detail = err.Error()
		}
		return nil, fmt.Errorf("installed packages are incompatible (pip check):\n%s", detail)
	}
	raw, err = r.Run(ctx, py, "-c", verifyScript)
	if err != nil {
		return nil, fmt.Errorf("opentelemetry-instrument is missing after install: %w", err)
	}
	wrapper := strings.TrimSpace(string(raw))

	res := &InstallResult{
		Python:        info.Executable,
		PythonVersion: info.Version,
		Selected:      append(append([]Package(nil), corePackages...), instr...),
		Skipped:       skipped,
	}
	writeReport(out, res, envKind, wrapper)
	// Run finds the wrapper on PATH, so a venv whose bin dir is not on PATH would fail at startup.
	if p, err := r.LookPath("opentelemetry-instrument"); err != nil || p != wrapper {
		fmt.Fprintf(out, "warning: %s is not the opentelemetry-instrument found on PATH (%s); put %s first on PATH in the runtime image\n", wrapper, p, info.Scripts)
	}
	return res, nil
}

func findPython(r hostexec.Runner, py string) (string, error) {
	if py == "" {
		py = os.Getenv("LOGHUB_PYTHON")
	}
	if py != "" {
		if _, err := r.LookPath(py); err != nil {
			return "", fmt.Errorf("Python interpreter %q not found: %w", py, err)
		}
		return py, nil
	}
	for _, name := range []string{"python3", "python"} {
		if _, err := r.LookPath(name); err == nil {
			return name, nil
		}
	}
	return "", errors.New("no Python interpreter found (tried python3 and python on PATH); set LOGHUB_PYTHON to the application's interpreter")
}

func pipInstall(ctx context.Context, r hostexec.Runner, py string, pkgs []Package, files ...string) error {
	args := []string{"-m", "pip", "install", "--no-input", "--disable-pip-version-check"}
	for _, p := range pkgs {
		args = append(args, p.String())
	}
	args = append(args, files...)
	if _, err := r.Run(ctx, py, args...); err != nil {
		return fmt.Errorf("pip install failed: %w", err)
	}
	return nil
}

// selectInstrumentors parses `opentelemetry-bootstrap -a requirements` output
// and keeps the approved candidates, in output order.
func selectInstrumentors(reqs string) (selected []Package, skipped []string) {
	seen := map[string]bool{}
	for _, line := range strings.Split(reqs, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name := line
		if i := strings.IndexAny(line, "=<>!~;[ "); i >= 0 {
			name = line[:i]
		}
		name = strings.ToLower(strings.ReplaceAll(name, "_", "-"))
		if seen[name] {
			continue
		}
		seen[name] = true
		if approved[name] {
			selected = append(selected, Package{name, ContribVersion})
		} else {
			skipped = append(skipped, name+": not on the LogHub approved list")
		}
	}
	return selected, skipped
}

func writeReport(w io.Writer, res *InstallResult, envKind, wrapper string) {
	fmt.Fprintf(w, "\nLogHub Python instrumentation installed\n")
	fmt.Fprintf(w, "  interpreter: %s (Python %s, %s)\n", res.Python, res.PythonVersion, envKind)
	fmt.Fprintf(w, "  launcher:    %s\n", wrapper)
	fmt.Fprintf(w, "  selected:\n")
	for _, p := range res.Selected {
		fmt.Fprintf(w, "    %s\n", p)
	}
	if len(res.Skipped) > 0 {
		fmt.Fprintf(w, "  skipped:\n")
		for _, s := range res.Skipped {
			fmt.Fprintf(w, "    %s\n", s)
		}
	}
}

// atLeast reports whether version "X.Y[.Z]" is >= want "X.Y".
func atLeast(version, want string) bool {
	vMaj, vMin := majorMinor(version)
	wMaj, wMin := majorMinor(want)
	return vMaj > wMaj || (vMaj == wMaj && vMin >= wMin)
}

func majorMinor(s string) (int, int) {
	parts := strings.SplitN(s, ".", 3)
	maj, _ := strconv.Atoi(parts[0])
	minor := 0
	if len(parts) > 1 {
		minor, _ = strconv.Atoi(parts[1])
	}
	return maj, minor
}
