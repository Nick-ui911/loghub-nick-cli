// Package integration runs the real loghub binary against fake host tools.
//
// TestMain builds ./cmd/loghub once. Each test gets a temp "bin" dir of fake
// tools (see fakeTool) put first on PATH, so loghub never touches the real host.
package integration

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const testVersion = "v9.9.9-it"

var loghubBin string

func TestMain(m *testing.M) {
	if runtime.GOOS != "linux" {
		fmt.Println("skipping loghub integration tests: they need Linux (fake tools are /bin/sh scripts, install targets Linux hosts)")
		os.Exit(0)
	}
	dir, err := os.MkdirTemp("", "loghub-it-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	loghubBin = filepath.Join(dir, "loghub")
	build := exec.Command("go", "build", "-ldflags", "-X main.version="+testVersion, "-o", loghubBin, "github.com/Nick-ui911/loghub-nick-cli/cmd/loghub")
	build.Stdout, build.Stderr = os.Stderr, os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "building loghub:", err)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type result struct {
	code           int
	pid            int
	stdout, stderr string
}

// runLoghub runs the binary with exactly env and returns its exit status and output.
func runLoghub(t *testing.T, env []string, args ...string) result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, loghubBin, args...)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatalf("running loghub %q: %v", args, err)
	}
	r := result{code: cmd.ProcessState.ExitCode(), pid: cmd.Process.Pid, stdout: stdout.String(), stderr: stderr.String()}
	t.Logf("loghub %q -> exit %d\n--- stdout:\n%s--- stderr:\n%s", args, r.code, r.stdout, r.stderr)
	return r
}

// baseEnv is the test process environment without PATH or any LOGHUB_*/OTEL_*
// variable, plus PATH=path and extra ("K=V").
func baseEnv(path string, extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "PATH=") || strings.HasPrefix(kv, "LOGHUB_") || strings.HasPrefix(kv, "OTEL_") {
			continue
		}
		env = append(env, kv)
	}
	return append(append(env, "PATH="+path), extra...)
}

// fakeTool is the body of every fake host tool. It appends "<name> <args>" to
// $d/calls.log, then uses optional control files in $d, where <key> is the
// first argument not starting with "-" (else the first argument), e.g.
// "restart" for `systemctl restart alloy`, "fmt" for `alloy fmt f`,
// "--version" for `alloy --version`:
//
//	<name>.<key>.sh   or <name>.sh    sourced first (may exec, exit or print; "$@" are the tool's args)
//	<name>.<key>.out  or <name>.out   printed to stdout
//	<name>.<key>.exit or <name>.exit  exit status (default 0)
//
// The control dir is baked in so it works even if loghub scrubs the environment.
const fakeTool = `#!/bin/sh
# fake host tool written by loghub integration tests
d='%s'
n=${0##*/}
printf '%%s\n' "$n $*" >> "$d/calls.log"
k=
for a in "$@"; do case $a in -*) ;; *) k=$a; break ;; esac; done
[ -n "$k" ] || k=${1:-}
show() { while IFS= read -r l || [ -n "$l" ]; do printf '%%s\n' "$l"; done < "$1"; }
if [ -f "$d/$n.$k.sh" ]; then . "$d/$n.$k.sh"; elif [ -f "$d/$n.sh" ]; then . "$d/$n.sh"; fi
if [ -f "$d/$n.$k.out" ]; then show "$d/$n.$k.out"; elif [ -f "$d/$n.out" ]; then show "$d/$n.out"; fi
c=0
if [ -f "$d/$n.$k.exit" ]; then read -r c < "$d/$n.$k.exit"; elif [ -f "$d/$n.exit" ]; then read -r c < "$d/$n.exit"; fi
exit "$c"
`

// fakes is a bin dir of fake tools plus their control dir.
type fakes struct{ bin, dir string }

func newFakes(t *testing.T, tools ...string) *fakes {
	t.Helper()
	f := &fakes{bin: t.TempDir(), dir: t.TempDir()}
	script := fmt.Sprintf(fakeTool, f.dir)
	for _, name := range tools {
		if err := os.WriteFile(filepath.Join(f.bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// set writes a control file, e.g. set("systemctl.restart.exit", "1").
func (f *fakes) set(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// path is the fake bin dir followed by the real PATH (for sh, sleep, ...).
func (f *fakes) path() string { return f.bin + string(os.PathListSeparator) + os.Getenv("PATH") }

func (f *fakes) calls(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, "calls.log"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

func (f *fakes) resetCalls(t *testing.T) {
	t.Helper()
	if err := os.Remove(filepath.Join(f.dir, "calls.log")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
}

// callsMatching returns recorded calls of tool whose args contain every word.
func callsMatching(calls []string, tool string, words ...string) []string {
	var out []string
	for _, c := range calls {
		f := strings.Fields(c)
		if len(f) == 0 || f[0] != tool {
			continue
		}
		ok := true
		for _, w := range words {
			found := false
			for _, a := range f[1:] {
				if a == w || strings.TrimSuffix(a, ".service") == w {
					found = true
					break
				}
			}
			ok = ok && found
		}
		if ok {
			out = append(out, c)
		}
	}
	return out
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// snapshot maps every regular file under root (relative path) to its content.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	m := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		m[rel] = readFile(t, p)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func assertSameTree(t *testing.T, want, got map[string]string) {
	t.Helper()
	for p, w := range want {
		if g, ok := got[p]; !ok {
			t.Errorf("%s was removed", p)
		} else if g != w {
			t.Errorf("%s changed:\n--- want\n%s\n--- got\n%s", p, w, g)
		}
	}
	for p := range got {
		if _, ok := want[p]; !ok {
			t.Errorf("unexpected new file %s", p)
		}
	}
}

func assertCode(t *testing.T, r result, want int) {
	t.Helper()
	if r.code != want {
		t.Errorf("exit code = %d, want %d", r.code, want)
	}
}

// assertFailed checks an operation failure: non-zero, not a usage error, "Error:" on stderr.
func assertFailed(t *testing.T, r result) {
	t.Helper()
	if r.code == 0 || r.code == 2 {
		t.Errorf("exit code = %d, want an operation failure (non-zero, not 2)", r.code)
	}
	if !strings.Contains(r.stderr, "Error:") {
		t.Errorf("stderr lacks %q", "Error:")
	}
}

// TestFakeTool checks the fake-tool mechanics the other tests rely on.
func TestFakeTool(t *testing.T) {
	f := newFakes(t, "systemctl", "alloy")
	f.set(t, "systemctl.is-active.out", "active\n")
	f.set(t, "systemctl.restart.exit", "3")
	f.set(t, "alloy.fmt.sh", `eval "f=\${$#}"; [ -f "$f" ] && show "$f"`+"\n")
	cfg := filepath.Join(t.TempDir(), "x.alloy")
	writeFile(t, cfg, "a = 1\nlast line without newline")

	run := func(name string, args ...string) (string, int) {
		cmd := exec.Command(filepath.Join(f.bin, name), args...)
		out, err := cmd.Output()
		var ee *exec.ExitError
		if err != nil && !errors.As(err, &ee) {
			t.Fatal(err)
		}
		return string(out), cmd.ProcessState.ExitCode()
	}
	if out, code := run("systemctl", "--quiet", "is-active", "alloy"); out != "active\n" || code != 0 {
		t.Errorf("is-active: %q %d", out, code)
	}
	if _, code := run("systemctl", "restart", "alloy.service"); code != 3 {
		t.Errorf("restart exit %d, want 3", code)
	}
	if out, code := run("alloy", "fmt", cfg); out != "a = 1\nlast line without newline\n" || code != 0 {
		t.Errorf("alloy fmt: %q %d", out, code)
	}
	want := []string{"systemctl --quiet is-active alloy", "systemctl restart alloy.service", "alloy fmt " + cfg}
	if got := f.calls(t); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("calls = %q, want %q", got, want)
	}
	if c := callsMatching(f.calls(t), "systemctl", "restart", "alloy"); len(c) != 1 {
		t.Errorf("callsMatching = %q", c)
	}
}
