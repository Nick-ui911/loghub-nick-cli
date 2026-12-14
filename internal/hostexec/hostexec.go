// Package hostexec runs host commands behind an interface so tests can inject fakes.
//
// Production code must call host tools by bare name (e.g. "systemctl", "alloy",
// "python3") through a Runner, never by absolute path, so binary-level tests can
// put fake executables first on PATH.
package hostexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
)

// Runner executes host commands.
type Runner interface {
	// Run executes name (resolved via PATH) with args and returns its stdout.
	// A command that starts but exits non-zero returns an *ExitError.
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
	// LookPath reports where name resolves on PATH.
	LookPath(name string) (string, error)
}

// ExitError is a command that ran and exited non-zero.
type ExitError struct {
	Cmd    string // command line, for messages
	Code   int
	Stderr string
}

func (e *ExitError) Error() string {
	msg := fmt.Sprintf("%s: exit status %d", e.Cmd, e.Code)
	if s := strings.TrimSpace(e.Stderr); s != "" {
		msg += ": " + tail(s, 2000)
	}
	return msg
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "..." + s[len(s)-n:]
}

// OS runs real commands.
type OS struct{}

func (OS) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out, &ExitError{Cmd: commandLine(name, args), Code: ee.ExitCode(), Stderr: stderr.String()}
	}
	return out, err
}

func (OS) LookPath(name string) (string, error) { return exec.LookPath(name) }

// Handler fakes one command. args excludes the command name.
type Handler func(args []string) ([]byte, error)

// Fake is a scripted Runner for unit tests. Commands without a handler fail as
// "not found" from both Run and LookPath.
type Fake struct {
	mu       sync.Mutex
	Handlers map[string]Handler
	calls    []string
}

// Run records the call and dispatches to the command's handler.
func (f *Fake) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, commandLine(name, args))
	h := f.Handlers[name]
	f.mu.Unlock()
	if h == nil {
		return nil, &exec.Error{Name: name, Err: exec.ErrNotFound}
	}
	return h(args)
}

// LookPath succeeds for any command that has a handler.
func (f *Fake) LookPath(name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Handlers[name] == nil {
		return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
	}
	return "/fake/bin/" + name, nil
}

// Calls returns each recorded call as "name arg1 arg2".
func (f *Fake) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// Out is a Handler that prints s and succeeds.
func Out(s string) Handler { return func([]string) ([]byte, error) { return []byte(s), nil } }

// Fail is a Handler that exits with code and stderr.
func Fail(code int, stderr string) Handler {
	return func(args []string) ([]byte, error) {
		return nil, &ExitError{Cmd: "fake", Code: code, Stderr: stderr}
	}
}

func commandLine(name string, args []string) string {
	return strings.TrimSpace(name + " " + strings.Join(args, " "))
}
