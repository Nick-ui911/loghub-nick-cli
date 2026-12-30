package python

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	envDisabled = "LOGHUB_DISABLED"
	wrapperName = "opentelemetry-instrument"
	// opentelemetry-instrument prepends this package dir to PYTHONPATH (its sitecustomize).
	autoInstrDir = "opentelemetry/instrumentation/auto_instrumentation"
)

// RunOptions holds the process hooks Run uses; tests replace them.
type RunOptions struct {
	Environ  []string                                      // usually os.Environ()
	LookPath func(string) (string, error)                  // usually exec.LookPath
	Exec     func(argv0 string, argv, envv []string) error // usually syscall.Exec
	Stderr   io.Writer
}

// ExecError is a failure to resolve or start the application command.
// Code is the conventional shell status: 127 not found, 126 not executable.
type ExecError struct {
	Code int
	Err  error
}

func (e *ExecError) Error() string { return e.Err.Error() }
func (e *ExecError) Unwrap() error { return e.Err }

// Run maps LOGHUB_* to OTEL_* and replaces the current process with argv,
// wrapped by opentelemetry-instrument. It returns only on failure: an
// *ExecError when the command cannot be resolved or started, otherwise a
// configuration error.
func Run(argv []string, opts RunOptions) error {
	if opts.Environ == nil {
		opts.Environ = os.Environ()
	}
	if opts.LookPath == nil {
		opts.LookPath = exec.LookPath
	}
	if opts.Exec == nil {
		opts.Exec = sysExec
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	if len(argv) == 0 {
		return errors.New("no command given: use loghub run python -- <command> [args...]")
	}
	app, err := opts.LookPath(argv[0])
	if err != nil {
		return execError(argv[0], err)
	}
	if v, _ := strconv.ParseBool(getenv(opts.Environ, envDisabled)); v {
		return execError(argv[0], opts.Exec(app, argv, opts.Environ))
	}

	env, warnings, err := mapEnv(opts.Environ)
	if err != nil {
		return err
	}
	for _, w := range warnings {
		fmt.Fprintf(opts.Stderr, "loghub: warning: %s\n", w)
	}
	if alreadyWrapped(argv[0], getenv(env, "PYTHONPATH")) {
		return execError(argv[0], opts.Exec(app, argv, env))
	}
	wrapper, err := opts.LookPath(wrapperName)
	if err != nil {
		return fmt.Errorf("%s not found on PATH: run `loghub install python` in the image build after installing the app's dependencies (or set %s=true to start without instrumentation): %w", wrapperName, envDisabled, err)
	}
	return execError(wrapperName, opts.Exec(wrapper, append([]string{wrapperName}, argv...), env))
}

// alreadyWrapped reports whether the command already loads OpenTelemetry
// auto-instrumentation, so wrapping again would instrument twice.
func alreadyWrapped(argv0, pythonPath string) bool {
	if filepath.Base(argv0) == wrapperName {
		return true
	}
	for _, p := range filepath.SplitList(pythonPath) {
		if strings.Contains(filepath.ToSlash(p), autoInstrDir) {
			return true
		}
	}
	return false
}

func execError(name string, err error) error {
	if err == nil {
		return nil
	}
	code := 127
	if !errors.Is(err, exec.ErrNotFound) && !errors.Is(err, fs.ErrNotExist) {
		code = 126 // found but not executable: EACCES, ENOEXEC, ...
	}
	return &ExecError{Code: code, Err: fmt.Errorf("%s: %w", name, err)}
}

// MapEnv returns environ with the OpenTelemetry settings derived from LOGHUB_* applied.
func MapEnv(environ []string) ([]string, error) {
	env, _, err := mapEnv(environ)
	return env, err
}

func mapEnv(environ []string) (env, warnings []string, err error) {
	service := strings.TrimSpace(getenv(environ, EnvServiceName))
	environment := strings.TrimSpace(getenv(environ, EnvEnvironment))
	endpoint := strings.TrimSpace(getenv(environ, EnvOTLPEndpoint))
	var missing []string
	for _, kv := range [][2]string{{EnvServiceName, service}, {EnvEnvironment, environment}, {EnvOTLPEndpoint, endpoint}} {
		if kv[1] == "" {
			missing = append(missing, kv[0])
		}
	}
	if len(missing) > 0 {
		return nil, nil, fmt.Errorf("missing required environment variables: %s (or set %s=true to start without instrumentation)", strings.Join(missing, ", "), envDisabled)
	}
	if u, err := url.Parse(endpoint); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, nil, fmt.Errorf("%s=%q must be an http(s) URL with a host, e.g. http://172.17.0.1:4318", EnvOTLPEndpoint, endpoint)
	}
	logs := "otlp"
	if v := strings.TrimSpace(getenv(environ, EnvLogs)); v != "" {
		on, err := strconv.ParseBool(v)
		if err != nil {
			return nil, nil, fmt.Errorf("%s=%q is not true or false", EnvLogs, v)
		}
		if !on {
			logs = "none"
		}
	}

	// Existing keys are updated in place and new ones appended in a fixed order.
	env = append([]string(nil), environ...)
	put := func(key, val string) {
		found := false
		for i, kv := range env {
			if strings.HasPrefix(kv, key+"=") {
				env[i], found = key+"="+val, true
			}
		}
		if !found {
			env = append(env, key+"="+val)
		}
	}
	override := func(key, val string) {
		if old := getenv(env, key); old != "" && old != val {
			warnings = append(warnings, fmt.Sprintf("%s=%q overridden with %q from LogHub", key, old, val))
		}
		put(key, val)
	}
	setDefault := func(key, val string) {
		if getenv(env, key) == "" {
			put(key, val)
		}
	}

	override("OTEL_SERVICE_NAME", service)
	attrs, attrWarnings := mergeResourceAttributes(getenv(env, "OTEL_RESOURCE_ATTRIBUTES"), service, environment)
	warnings = append(warnings, attrWarnings...)
	put("OTEL_RESOURCE_ATTRIBUTES", attrs)
	override("OTEL_EXPORTER_OTLP_ENDPOINT", endpoint)
	override("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
	setDefault("OTEL_TRACES_EXPORTER", "otlp")
	setDefault("OTEL_METRICS_EXPORTER", "otlp")
	// loghub-instrumentation exports every logger's records; the logging instrumentor's
	// own root-logger handler would send the root ones twice.
	override("OTEL_LOGS_EXPORTER", logs)
	override("OTEL_PYTHON_LOG_AUTO_INSTRUMENTATION", "false")
	return env, warnings, nil
}

// mergeResourceAttributes keeps the user's attributes and sets the deployment
// environment ones; LogHub wins on conflict.
func mergeResourceAttributes(existing, service, environment string) (string, []string) {
	owned := map[string]string{
		"deployment.environment":      environment,
		"deployment.environment.name": environment,
		"service.name":                service, // OTEL_SERVICE_NAME wins in the SDK; drop a conflicting copy
	}
	var out, warnings []string
	for _, part := range strings.Split(existing, ",") {
		k, v, _ := strings.Cut(part, "=")
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		want, isOwned := owned[k]
		if !isOwned {
			out = append(out, strings.TrimSpace(part))
			continue
		}
		if dec, err := url.PathUnescape(strings.TrimSpace(v)); err != nil || dec != want {
			warnings = append(warnings, fmt.Sprintf("OTEL_RESOURCE_ATTRIBUTES %s=%q overridden with %q from LogHub", k, strings.TrimSpace(v), want))
		}
	}
	esc := url.PathEscape(environment)
	out = append(out, "deployment.environment="+esc, "deployment.environment.name="+esc)
	return strings.Join(out, ","), warnings
}

// getenv returns the last value of key in environ, like the C getenv on a deduplicated env.
func getenv(environ []string, key string) string {
	for i := len(environ) - 1; i >= 0; i-- {
		if k, v, ok := strings.Cut(environ[i], "="); ok && k == key {
			return v
		}
	}
	return ""
}
