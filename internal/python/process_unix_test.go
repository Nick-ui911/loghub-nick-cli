//go:build unix

package python

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const helperEnv = "LOGHUB_PYTHON_TEST_RUN_HELPER"

// TestMain lets tests re-exec this binary as `loghub run python -- <args>` with the real hooks.
func TestMain(m *testing.M) {
	if os.Getenv(helperEnv) == "1" {
		err := Run(os.Args[1:], RunOptions{})
		fmt.Fprintln(os.Stderr, "run:", err)
		var ee *ExecError
		if errors.As(err, &ee) {
			os.Exit(ee.Code)
		}
		os.Exit(1)
	}
	os.Exit(m.Run())
}

const fakeApp = `#!/bin/sh
echo "pid=$$"
for a in "$@"; do echo "arg=[$a]"; done
echo "svc=$OTEL_SERVICE_NAME logs=$OTEL_LOGS_EXPORTER"
if [ "$1" = wait ]; then
  trap 'echo got-TERM; exit 42' TERM
  echo ready
  while :; do sleep 0.05; done
fi
exit 42
`

// helper returns a command running Run in a child process with a fake
// opentelemetry-instrument (`exec "$@"`) and fakeApp on PATH.
func helper(t *testing.T, extraEnv []string, args ...string) *exec.Cmd {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	for name, body := range map[string]string{
		"opentelemetry-instrument": "#!/bin/sh\nexec \"$@\"\n",
		"app":                      fakeApp,
		"notexec":                  "\x7fnot a program\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), helperEnv+"=1", "PATH="+dir+":"+os.Getenv("PATH"),
		EnvServiceName+"=checkout", EnvEnvironment+"=test", EnvOTLPEndpoint+"=http://127.0.0.1:4318")
	cmd.Env = append(cmd.Env, extraEnv...)
	return cmd
}

func exitCode(t *testing.T, err error) int {
	t.Helper()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("want exit error, got %v", err)
	}
	return ee.ExitCode()
}

func TestProcessExitStatusAndArgv(t *testing.T) {
	cmd := helper(t, nil, "app", "a b", "--", "-h", `"q" 'x'`, "")
	out, err := cmd.Output()
	if code := exitCode(t, err); code != 42 {
		t.Fatalf("exit %d, want 42; out:\n%s", code, out)
	}
	want := fmt.Sprintf("pid=%d\narg=[a b]\narg=[--]\narg=[-h]\narg=[\"q\" 'x']\narg=[]\nsvc=checkout logs=none\n", cmd.Process.Pid)
	if string(out) != want {
		t.Errorf("out:\n%s\nwant:\n%s", out, want)
	}
}

func TestProcessSignalReachesApp(t *testing.T) {
	cmd := helper(t, nil, "app", "wait")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var lines []string
	sc := bufio.NewScanner(stdout)
	for sc.Scan() && sc.Text() != "ready" {
		lines = append(lines, sc.Text())
	}
	if len(lines) == 0 || lines[0] != fmt.Sprintf("pid=%d", cmd.Process.Pid) {
		t.Errorf("app pid differs from child pid %d: %q", cmd.Process.Pid, lines)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	sc.Scan()
	if sc.Text() != "got-TERM" {
		t.Errorf("app did not see SIGTERM: %q", sc.Text())
	}
	if code := exitCode(t, cmd.Wait()); code != 42 {
		t.Errorf("exit %d, want 42", code)
	}
}

func TestProcessExecErrors(t *testing.T) {
	cmd := helper(t, nil, "no-such-command")
	out, err := cmd.CombinedOutput()
	if code := exitCode(t, err); code != 127 {
		t.Errorf("not found: exit %d; %s", code, out)
	}
	// Disabled: the app is exec'd directly, so ENOEXEC reaches Run (a shell wrapper would run it as a script).
	cmd = helper(t, []string{"LOGHUB_DISABLED=true"}, "notexec")
	out, err = cmd.CombinedOutput()
	if code := exitCode(t, err); code != 126 || !strings.Contains(string(out), "exec format error") {
		t.Errorf("not executable: exit %d; %s", code, out)
	}
}
