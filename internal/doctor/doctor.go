// Package doctor runs local diagnostics. Owned by the CLI workstream.
package doctor

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Nick-ui911/loghub-nick-cli/internal/hostexec"
	"github.com/Nick-ui911/loghub-nick-cli/internal/python"
)

// Status is a check outcome. Only Fail makes the doctor command fail.
type Status string

const (
	OK   Status = "OK"
	Warn Status = "WARN"
	Fail Status = "FAIL"
	Skip Status = "SKIP"
)

// Result is one check line.
type Result struct {
	Name   string
	Status Status
	Detail string
}

// Options holds every host interaction the checks use.
type Options struct {
	Runner            hostexec.Runner
	Root              string // filesystem prefix for host paths; "/" on a real host
	Environ           []string
	Dial              func(ctx context.Context, network, addr string) (net.Conn, error)
	FindManagedConfig func(root string) (string, error) // usually alloy.FindManagedConfig
}

const timeout = 3 * time.Second

// LocalOTLP is the Alloy OTLP/HTTP receiver apps send to.
const LocalOTLP = "127.0.0.1:4318"

// Host checks the Alloy installation on this host.
func Host(ctx context.Context, o Options) []Result {
	var rs []Result

	if out, err := o.run(ctx, "alloy", "--version"); err != nil {
		rs = append(rs, Result{"alloy binary", Fail, err.Error()})
	} else {
		rs = append(rs, Result{"alloy binary", OK, firstLine(out)})
	}

	// is-active prints the state on stdout even when it exits non-zero.
	out, err := o.run(ctx, "systemctl", "is-active", "alloy")
	switch state := firstLine(out); {
	case err == nil && state == "active":
		rs = append(rs, Result{"alloy service", OK, "active"})
	case state != "":
		rs = append(rs, Result{"alloy service", Fail, "alloy.service is " + state})
	default:
		rs = append(rs, Result{"alloy service", Fail, err.Error()})
	}

	if p, err := o.FindManagedConfig(o.Root); err != nil {
		rs = append(rs, Result{"managed config", Fail, err.Error()})
	} else if _, err := os.Stat(filepath.Join(o.Root, p)); err != nil {
		rs = append(rs, Result{"managed config", Fail, p + " not found; run 'loghub install'"})
	} else {
		rs = append(rs, Result{"managed config", OK, p})
	}

	if err := o.dial(ctx, LocalOTLP); err != nil {
		rs = append(rs, Result{"otlp receiver", Fail, err.Error()})
	} else {
		rs = append(rs, Result{"otlp receiver", OK, LocalOTLP + " reachable"})
	}

	const sock = "/var/run/docker.sock"
	if _, err := os.Stat(filepath.Join(o.Root, sock)); err != nil {
		rs = append(rs, Result{"docker socket", Warn, sock + " not found; container logs and profiles need Docker"})
	} else {
		rs = append(rs, Result{"docker socket", OK, sock})
	}
	return rs
}

// Python checks an application container's instrumentation setup.
func Python(ctx context.Context, o Options) []Result {
	var rs []Result
	for _, k := range []string{python.EnvServiceName, python.EnvEnvironment, python.EnvOTLPEndpoint} {
		if v := o.getenv(k); v == "" {
			rs = append(rs, Result{k, Fail, "not set"})
		} else {
			rs = append(rs, Result{k, OK, v})
		}
	}
	rs = append(rs, o.otelOverrides(), o.traceFunctions(), o.logExport())

	if p, err := o.Runner.LookPath("opentelemetry-instrument"); err != nil {
		rs = append(rs, Result{"opentelemetry-instrument", Fail, "not on PATH; run 'loghub install python'"})
	} else {
		rs = append(rs, Result{"opentelemetry-instrument", OK, p})
	}

	py := o.getenv("LOGHUB_PYTHON")
	if py == "" {
		py = "python3"
	}
	if _, err := o.run(ctx, py, "-c", "import opentelemetry.instrumentation"); err != nil {
		rs = append(rs, Result{"otel packages", Fail, err.Error()})
	} else {
		rs = append(rs, Result{"otel packages", OK, py + " imports opentelemetry.instrumentation"})
	}

	ep := o.getenv(python.EnvOTLPEndpoint)
	if ep == "" {
		return append(rs, Result{"collector", Skip, python.EnvOTLPEndpoint + " not set"})
	}
	addr, err := endpointAddr(ep)
	if err == nil {
		err = o.dial(ctx, addr)
	}
	if err != nil {
		return append(rs, Result{"collector", Fail, err.Error()})
	}
	return append(rs, Result{"collector", OK, addr + " reachable"})
}

// overrideVars win over what `loghub run python` sets, without any message from
// the SDK. OTEL_CONFIG_FILE replaces env-based config entirely.
var overrideVars = []string{
	"OTEL_CONFIG_FILE",
	"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
	"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT",
	"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL",
	"OTEL_EXPORTER_OTLP_METRICS_PROTOCOL",
	"OTEL_SDK_DISABLED", // only "true" (any case) disables the SDK
}

func (o Options) otelOverrides() Result {
	var found []string
	for _, k := range overrideVars {
		v := o.getenv(k)
		if v == "" || (k == "OTEL_SDK_DISABLED" && !strings.EqualFold(strings.TrimSpace(v), "true")) {
			continue
		}
		found = append(found, fmt.Sprintf("%s=%q", k, v))
	}
	if len(found) == 0 {
		return Result{"otel overrides", OK, "none set"}
	}
	return Result{"otel overrides", Warn, strings.Join(found, ", ") + " take precedence over LogHub's settings"}
}

// traceEntry is the LOGHUB_TRACE_FUNCTIONS entry syntax: module:qualname, dotted identifiers.
var traceEntry = regexp.MustCompile(`^[\p{L}_][\p{L}\p{N}_]*(\.[\p{L}_][\p{L}\p{N}_]*)*:[\p{L}_][\p{L}\p{N}_]*(\.[\p{L}_][\p{L}\p{N}_]*)*$`)

// traceFunctions checks LOGHUB_TRACE_FUNCTIONS syntax only; it imports nothing.
func (o Options) traceFunctions() Result {
	const name = "trace functions"
	entries := strings.FieldsFunc(o.getenv(python.EnvTraceFunctions), func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
	if len(entries) == 0 {
		return Result{name, Skip, python.EnvTraceFunctions + " not set"}
	}
	var bad []string
	for _, e := range entries {
		if !traceEntry.MatchString(e) {
			bad = append(bad, strconv.Quote(e))
		}
	}
	if len(bad) > 0 {
		return Result{name, Warn, fmt.Sprintf("%d of %d entries malformed (want module:function or module:Class.method): %s", len(bad), len(entries), strings.Join(bad, ", "))}
	}
	return Result{name, OK, fmt.Sprintf("%d entries", len(entries))}
}

// logExport reports whether loghub run python exports app log records over OTLP.
func (o Options) logExport() Result {
	const name = "log export"
	v := strings.TrimSpace(o.getenv(python.EnvLogs))
	if v == "" {
		return Result{name, OK, "on: log records go over OTLP with their trace context (" + python.EnvLogs + " not set)"}
	}
	switch on, err := strconv.ParseBool(v); {
	case err != nil:
		return Result{name, Fail, fmt.Sprintf("%s=%q is not true or false", python.EnvLogs, v)}
	case on:
		return Result{name, OK, "on: log records go over OTLP with their trace context"}
	}
	return Result{name, Skip, "off (" + python.EnvLogs + "=false): app logs reach Loki only as container output"}
}

// Print writes one line per result and returns how many failed.
func Print(w io.Writer, rs []Result) (failed int) {
	for _, r := range rs {
		fmt.Fprintf(w, "%-4s  %-24s  %s\n", r.Status, r.Name, r.Detail)
		if r.Status == Fail {
			failed++
		}
	}
	return failed
}

// endpointAddr returns host:port for an OTLP/HTTP endpoint URL.
func endpointAddr(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	port := u.Port()
	switch u.Scheme {
	case "http":
		if port == "" {
			port = "4318"
		}
	case "https":
		if port == "" {
			port = "443"
		}
	default:
		return "", fmt.Errorf("%s=%q: want an http:// or https:// URL", python.EnvOTLPEndpoint, raw)
	}
	if u.Hostname() == "" {
		return "", fmt.Errorf("%s=%q: missing host", python.EnvOTLPEndpoint, raw)
	}
	return net.JoinHostPort(u.Hostname(), port), nil
}

func (o Options) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return o.Runner.Run(ctx, name, args...)
}

func (o Options) dial(ctx context.Context, addr string) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c, err := o.Dial(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return c.Close()
}

func (o Options) getenv(key string) string {
	return Getenv(o.Environ, key)
}

// Getenv looks key up in environ; the last entry wins, as with exec.
func Getenv(environ []string, key string) (v string) {
	for _, kv := range environ {
		if k, val, ok := strings.Cut(kv, "="); ok && k == key {
			v = val
		}
	}
	return v
}

func firstLine(b []byte) string {
	s, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	return s
}
