package integration

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const otelInstrument = "opentelemetry-instrument"

// pythonFakes provides an opentelemetry-instrument that logs its call and execs its args.
func pythonFakes(t *testing.T) *fakes {
	t.Helper()
	f := newFakes(t, otelInstrument)
	f.set(t, otelInstrument+".sh", `exec "$@"`+"\n")
	return f
}

var loghubVars = []string{
	"LOGHUB_SERVICE_NAME=checkout",
	"LOGHUB_ENVIRONMENT=staging",
	"LOGHUB_OTLP_ENDPOINT=http://collector.loghub.test:4318",
}

// printApp prints its pid, the OTEL settings and each argument, then exits 7.
const printApp = `echo "PID=$$"
echo "SVC=$OTEL_SERVICE_NAME"
echo "RES=$OTEL_RESOURCE_ATTRIBUTES"
echo "EP=$OTEL_EXPORTER_OTLP_ENDPOINT"
echo "PROTO=$OTEL_EXPORTER_OTLP_PROTOCOL"
echo "LOGS=$OTEL_LOGS_EXPORTER"
for a in "$@"; do echo "ARG=[$a]"; done
exit 7`

func lineWith(out, prefix string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, prefix) {
			return strings.TrimPrefix(l, prefix)
		}
	}
	return "<missing>"
}

func TestRunPythonMapsEnvAndExecs(t *testing.T) {
	f := pythonFakes(t)
	r := runLoghub(t, baseEnv(f.path(), loghubVars...),
		"run", "python", "--", "sh", "-c", printApp, "app", "hello world", "  two  spaces ", "--flag=x")
	assertCode(t, r, 7)

	for prefix, want := range map[string]string{
		"SVC=":   "checkout",
		"EP=":    "http://collector.loghub.test:4318",
		"PROTO=": "http/protobuf",
		"LOGS=":  "none",
		"PID=":   strconv.Itoa(r.pid), // loghub exec()ed: the app is the loghub process
	} {
		if got := lineWith(r.stdout, prefix); got != want {
			t.Errorf("%s%q, want %q", prefix, got, want)
		}
	}
	if res := lineWith(r.stdout, "RES="); !strings.Contains(res, "deployment.environment=staging") {
		t.Errorf("OTEL_RESOURCE_ATTRIBUTES = %q, want deployment.environment=staging", res)
	}
	if !strings.Contains(r.stdout, "ARG=[hello world]\nARG=[  two  spaces ]\nARG=[--flag=x]\n") {
		t.Errorf("app arguments were not passed through intact")
	}
	calls := callsMatching(f.calls(t), otelInstrument)
	if len(calls) != 1 || !strings.HasPrefix(calls[0], otelInstrument+" sh -c ") {
		t.Errorf("want exactly one `opentelemetry-instrument sh -c ...` call, got %q", calls)
	}
}

func TestRunPythonDoesNotDoubleWrap(t *testing.T) {
	f := pythonFakes(t)
	r := runLoghub(t, baseEnv(f.path(), loghubVars...),
		"run", "python", "--", otelInstrument, "sh", "-c", "echo wrapped-ok")
	assertCode(t, r, 0)
	if !strings.Contains(r.stdout, "wrapped-ok") {
		t.Errorf("app did not run")
	}
	if calls := callsMatching(f.calls(t), otelInstrument); len(calls) != 1 {
		t.Errorf("opentelemetry-instrument ran %d times, want 1: %q", len(calls), calls)
	}
}

func TestRunPythonMissingEnvNeverStartsApp(t *testing.T) {
	for i, v := range loghubVars {
		name := strings.SplitN(v, "=", 2)[0]
		t.Run(name, func(t *testing.T) {
			f := pythonFakes(t)
			env := append(append([]string(nil), loghubVars[:i]...), loghubVars[i+1:]...)
			marker := filepath.Join(t.TempDir(), "app-ran")
			r := runLoghub(t, baseEnv(f.path(), env...), "run", "python", "--", "sh", "-c", `: > "$1"`, "app", marker)
			assertCode(t, r, 1)
			if !strings.Contains(r.stderr, "Error:") || !strings.Contains(r.stderr, name) {
				t.Errorf("stderr should be an Error: naming %s", name)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Errorf("the app ran")
			}
			if c := f.calls(t); len(c) != 0 {
				t.Errorf("opentelemetry-instrument ran: %q", c)
			}
		})
	}
}

func TestRunPythonDisabledExecsUntouched(t *testing.T) {
	f := pythonFakes(t)
	r := runLoghub(t, baseEnv(f.path(), "LOGHUB_DISABLED=true"),
		"run", "python", "--", "sh", "-c", `echo "SVC=$OTEL_SERVICE_NAME"; exit 3`)
	assertCode(t, r, 3)
	if got := lineWith(r.stdout, "SVC="); got != "" {
		t.Errorf("OTEL_SERVICE_NAME = %q, want unset", got)
	}
	if c := f.calls(t); len(c) != 0 {
		t.Errorf("disabled but opentelemetry-instrument ran: %q", c)
	}
}

func TestRunPythonExecFailures(t *testing.T) {
	notExec := filepath.Join(t.TempDir(), "app")
	writeFile(t, notExec, "#!/bin/sh\necho should-not-run\n") // mode 0644
	for name, tc := range map[string]struct {
		cmd  string
		code int
	}{
		"not found":      {"loghub-it-no-such-command", 127},
		"not executable": {notExec, 126},
	} {
		t.Run(name, func(t *testing.T) {
			f := pythonFakes(t)
			r := runLoghub(t, baseEnv(f.path(), loghubVars...), "run", "python", "--", tc.cmd)
			assertCode(t, r, tc.code)
			if !strings.Contains(r.stderr, "Error:") {
				t.Errorf("stderr lacks %q", "Error:")
			}
			if c := f.calls(t); len(c) != 0 {
				t.Errorf("opentelemetry-instrument ran for an unrunnable command: %q", c)
			}
		})
	}
}

func TestRunPythonSignalReachesApp(t *testing.T) {
	f := pythonFakes(t)
	cmd := exec.Command(loghubBin, "run", "python", "--", "sh", "-c",
		`trap 'echo got-term; exit 42' TERM; echo ready; while :; do sleep 0.1; done`)
	cmd.Env = baseEnv(f.path(), loghubVars...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()

	lines := make(chan string, 100)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	waitFor := func(want string) {
		t.Helper()
		deadline := time.After(20 * time.Second)
		for {
			select {
			case l, ok := <-lines:
				if !ok {
					t.Fatalf("app output ended before %q; stderr: %s", want, stderr.String())
				}
				if l == want {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %q; stderr: %s", want, stderr.String())
			}
		}
	}

	waitFor("ready")
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitFor("got-term")
	for range lines { // drain so Wait can finish
	}
	cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 42 {
		t.Errorf("exit code = %d, want 42 (the app's trap)", code)
	}
}
