package cli

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"example.com/loghub-cli/internal/alloy"
	"example.com/loghub-cli/internal/hostexec"
	"example.com/loghub-cli/internal/python"
)

// run executes the CLI with d (Stdout/Stderr are replaced) and returns code, stdout, stderr.
func run(d Deps, args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	d.Stdout, d.Stderr = &out, &errb
	code := Run("v1.2.3", args, d)
	return code, out.String(), errb.String()
}

func TestVersion(t *testing.T) {
	code, out, _ := run(Deps{}, "version")
	if want := "loghub v1.2.3 (" + runtime.GOOS + "/" + runtime.GOARCH + ")\n"; code != 0 || out != want {
		t.Fatalf("got %d %q, want %q", code, out, want)
	}
}

func TestUsageErrors(t *testing.T) {
	const dash = "put the application command after --, e.g. loghub run python -- gunicorn app:app"
	for _, tc := range []struct {
		args       []string
		msg, usage string
	}{
		{[]string{"bogus"}, `unknown command "bogus" for "loghub"`, "loghub"},
		{[]string{"version", "extra"}, `unknown command "extra" for "loghub version"`, "loghub version"},
		{[]string{"install", "foo"}, `unknown command "foo" for "loghub install"`, "loghub install"},
		{[]string{"install", "--bogus"}, "unknown flag: --bogus", "loghub install"},
		{[]string{"install", "python", "--python"}, "flag needs an argument: --python", "loghub install python"},
		{[]string{"doctor", "python", "--root", "/x"}, "unknown flag: --root", "loghub doctor python"},
		{[]string{"doctor", "extra"}, `unknown command "extra" for "loghub doctor"`, "loghub doctor"},
		{[]string{"run"}, "missing subcommand", "loghub run"},
		{[]string{"run", "java"}, `unknown command "java" for "loghub run"`, "loghub run"},
		{[]string{"run", "python"}, dash, "loghub run python"},
		{[]string{"run", "python", "--"}, dash, "loghub run python"},
		{[]string{"run", "python", "gunicorn"}, dash, "loghub run python"},
		{[]string{"run", "python", "gunicorn", "--", "app:app"}, dash, "loghub run python"},
		{[]string{"run", "python", "--bogus", "--", "app"}, "unknown flag: --bogus", "loghub run python"},
	} {
		code, out, errOut := run(Deps{}, tc.args...)
		if code != 2 || out != "" ||
			!strings.HasPrefix(errOut, "Error: ") || !strings.Contains(errOut, tc.msg) ||
			!strings.HasSuffix(errOut, "\nRun '"+tc.usage+" --help' for usage.\n") {
			t.Errorf("%q: code %d stdout %q stderr %q", tc.args, code, out, errOut)
		}
	}
}

func TestHelp(t *testing.T) {
	d := Deps{Environ: []string{"LOGHUB_LOKI_URL=https://loki.example/push"}}
	code, out, _ := run(d, "install", "--help")
	if code != 0 {
		t.Fatalf("code %d", code)
	}
	for _, s := range []string{"--loki-url", "env LOGHUB_LOKI_URL", "env LOGHUB_PROMETHEUS_URL", "env LOGHUB_TEMPO_URL",
		"env LOGHUB_PYROSCOPE_URL", "--dry-run", `(default "https://loki.example/push")`, "python"} {
		if !strings.Contains(out, s) {
			t.Errorf("install help lacks %q:\n%s", s, out)
		}
	}
	for _, args := range [][]string{{"install", "--help"}, {"doctor", "--help"}} {
		if _, out, _ := run(d, args...); strings.Contains(out, "--root") {
			t.Errorf("%q shows hidden --root:\n%s", args, out)
		}
	}
	if code, out, _ := run(d, "--help"); code != 0 || !strings.Contains(out, "doctor") || !strings.Contains(out, "Pyroscope") {
		t.Errorf("root help: %d\n%s", code, out)
	}
	if code, out, _ := run(d, "run", "python", "--help"); code != 0 || !strings.Contains(out, "loghub run python -- gunicorn app:app") {
		t.Errorf("run python help: %d\n%s", code, out)
	}
}

func TestInstall(t *testing.T) {
	var got alloy.Options
	d := Deps{
		Environ: []string{
			"LOGHUB_LOKI_URL=https://loki/push", "LOGHUB_PROMETHEUS_URL=https://prom/write",
			"LOGHUB_TEMPO_URL=https://tempo:4318", "LOGHUB_PYROSCOPE_URL=https://pyro",
		},
		Euid:   0,
		Runner: &hostexec.Fake{},
		InstallAlloy: func(_ context.Context, o alloy.Options) (*alloy.Result, error) {
			got = o
			return &alloy.Result{AlloyInstalled: true, Changed: true, ConfigPath: "/etc/alloy/loghub.alloy"}, nil
		},
	}
	code, out, _ := run(d, "install")
	want := alloy.Destinations{LokiURL: "https://loki/push", PrometheusURL: "https://prom/write", TempoURL: "https://tempo:4318", PyroscopeURL: "https://pyro"}
	if code != 0 || got.Destinations != want || got.Root != "/" || got.DryRun || got.Runner != d.Runner || got.Out == nil {
		t.Fatalf("code %d opts %+v", code, got)
	}
	if out != "Alloy installed and configured (/etc/alloy/loghub.alloy).\n" {
		t.Errorf("out %q", out)
	}

	d.Euid = 1000
	code, out, _ = run(d, "install", "--loki-url", "https://other/push", "--root", "/tmp/r", "--dry-run")
	if code != 0 || got.Destinations.LokiURL != "https://other/push" || got.Destinations.TempoURL != want.TempoURL ||
		got.Root != "/tmp/r" || !got.DryRun || got.Euid != 1000 || !strings.HasPrefix(out, "Dry run") {
		t.Fatalf("code %d out %q opts %+v", code, out, got)
	}

	d.InstallAlloy = func(context.Context, alloy.Options) (*alloy.Result, error) {
		return nil, errors.New("alloy config invalid")
	}
	if code, out, errOut := run(d, "install"); code != 1 || out != "" || errOut != "Error: alloy config invalid\n" {
		t.Errorf("failure: %d %q %q", code, out, errOut)
	}
}

func TestInstallPython(t *testing.T) {
	var got python.InstallOptions
	d := Deps{InstallPython: func(_ context.Context, o python.InstallOptions) (*python.InstallResult, error) {
		got = o
		return &python.InstallResult{
			Python: "/venv/bin/python", PythonVersion: "3.12.4",
			Selected: []python.Package{{Name: "opentelemetry-distro", Version: "0.50b0"}},
			Skipped:  []string{"opentelemetry-instrumentation-foo: not approved"},
		}, nil
	}}
	code, out, _ := run(d, "install", "python", "--python", "/venv/bin/python")
	want := "Python 3.12.4 (/venv/bin/python)\nSelected:\n  opentelemetry-distro==0.50b0\nSkipped:\n  opentelemetry-instrumentation-foo: not approved\n"
	if code != 0 || got.Python != "/venv/bin/python" || out != want {
		t.Fatalf("code %d python %q out %q", code, got.Python, out)
	}
	d.InstallPython = func(context.Context, python.InstallOptions) (*python.InstallResult, error) {
		return nil, errors.New("pip failed")
	}
	if code, _, errOut := run(d, "install", "python"); code != 1 || errOut != "Error: pip failed\n" {
		t.Errorf("failure: %d %q", code, errOut)
	}
}

func TestRunPythonForwardsArgs(t *testing.T) {
	for _, app := range [][]string{
		{"gunicorn", "app:app"},
		{"gunicorn", "--help"},
		{"-h"},
		{"--help"},
		{"python", "--version"},
		{"app", "--", "--flag", "-x"},
		{"sh", "-c", `echo "a b" 'c'`},
		{"uvicorn", "main:app", "--host=0.0.0.0", "--root", "/srv"},
	} {
		var got []string
		var opts python.RunOptions
		d := Deps{
			Environ:  []string{"LOGHUB_SERVICE_NAME=api"},
			LookPath: func(string) (string, error) { return "", nil },
			Exec:     func(string, []string, []string) error { return nil },
			RunPython: func(argv []string, o python.RunOptions) error {
				got, opts = argv, o
				return nil
			},
		}
		code, out, errOut := run(d, append([]string{"run", "python", "--"}, app...)...)
		if code != 0 || out != "" || errOut != "" || !slices.Equal(got, app) {
			t.Errorf("%q: code %d argv %q out %q err %q", app, code, got, out, errOut)
		}
		if !slices.Equal(opts.Environ, d.Environ) || opts.LookPath == nil || opts.Exec == nil || opts.Stderr == nil {
			t.Errorf("%q: opts %+v", app, opts)
		}
	}
}

func TestRunPythonExitCodes(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
	}{
		{&python.ExecError{Code: 127, Err: errors.New("gunicorn: not found")}, 127},
		{&python.ExecError{Code: 126, Err: errors.New("app: permission denied")}, 126},
		{errors.New("LOGHUB_SERVICE_NAME is not set"), 1},
	} {
		d := Deps{RunPython: func([]string, python.RunOptions) error { return tc.err }}
		code, _, errOut := run(d, "run", "python", "--", "gunicorn")
		if code != tc.code || errOut != "Error: "+tc.err.Error()+"\n" {
			t.Errorf("%v: code %d stderr %q", tc.err, code, errOut)
		}
	}
}

func TestDoctor(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{"etc/alloy/loghub.alloy", "var/run/docker.sock"} {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	d := Deps{
		Runner: &hostexec.Fake{Handlers: map[string]hostexec.Handler{
			"alloy":     hostexec.Out("alloy, version v1.5.0\n"),
			"systemctl": hostexec.Out("active\n"),
		}},
		Dial: func(context.Context, string, string) (net.Conn, error) {
			c, s := net.Pipe()
			s.Close()
			return c, nil
		},
		FindManagedConfig: func(string) (string, error) { return "/etc/alloy/loghub.alloy", nil },
	}
	code, out, errOut := run(d, "doctor", "--root", root)
	if code != 0 || errOut != "" || strings.Count(out, "\nOK ") != 4 || !strings.HasPrefix(out, "OK ") {
		t.Fatalf("ok path: %d\n%s%s", code, out, errOut)
	}

	d.Runner = &hostexec.Fake{}
	d.Dial = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("connection refused") }
	d.FindManagedConfig = func(string) (string, error) { return "", errors.New("alloy.FindManagedConfig: not implemented") }
	code, out, errOut = run(d, "doctor", "--root", t.TempDir())
	if code != 1 || strings.Count(out, "FAIL") != 4 || !strings.Contains(out, "WARN") || errOut != "Error: 4 check(s) failed\n" {
		t.Fatalf("fail path: %d\n%s%s", code, out, errOut)
	}

	code, out, errOut = run(d, "doctor", "python")
	if code != 1 || !strings.Contains(out, "FAIL  LOGHUB_SERVICE_NAME") || !strings.Contains(out, "SKIP") || errOut != "Error: 5 check(s) failed\n" {
		t.Fatalf("python fail path: %d\n%s%s", code, out, errOut)
	}
}
