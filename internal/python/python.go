// Package python installs OpenTelemetry instrumentation into an application's
// Python environment and launches the application with it. Owned by the Python workstream.
package python

import (
	"context"
	"errors"
	"io"

	"example.com/loghub-cli/internal/hostexec"
)

// The three deployment variables loghub maps to OpenTelemetry settings.
const (
	EnvServiceName  = "LOGHUB_SERVICE_NAME"
	EnvEnvironment  = "LOGHUB_ENVIRONMENT"
	EnvOTLPEndpoint = "LOGHUB_OTLP_ENDPOINT"
)

// InstallOptions configures Install.
type InstallOptions struct {
	Runner hostexec.Runner
	Python string    // interpreter; empty means $LOGHUB_PYTHON, then python3, then python on PATH
	Out    io.Writer // progress and the selection report
}

// Package is a pinned distribution.
type Package struct{ Name, Version string }

// InstallResult reports what Install selected.
type InstallResult struct {
	Python        string    // interpreter used
	PythonVersion string    // e.g. "3.12.4"
	Selected      []Package // everything installed: core packages plus approved instrumentors
	Skipped       []string  // bootstrap candidates that are not approved, with reason
}

// Install inspects the environment, selects approved instrumentors from the
// OpenTelemetry bootstrap candidates and installs tested versions.
func Install(ctx context.Context, opts InstallOptions) (*InstallResult, error) {
	return nil, errors.New("python.Install: not implemented")
}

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
func Run(argv []string, opts RunOptions) error { return errors.New("python.Run: not implemented") }

// MapEnv returns environ with the OpenTelemetry settings derived from LOGHUB_* applied.
func MapEnv(environ []string) ([]string, error) { return nil, errors.New("not implemented") }
