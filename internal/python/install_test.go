package python

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/Nick-ui911/loghub-nick-cli/internal/hostexec"
)

const fakeBootstrap = `opentelemetry-instrumentation-asyncio==0.67b1
opentelemetry-instrumentation-logging==0.67b1
opentelemetry-instrumentation-wsgi==0.67b1
opentelemetry-instrumentation-flask==0.67b1
opentelemetry-instrumentation-jinja2==0.67b1
opentelemetry-instrumentation-requests==0.67b1
`

// scenario scripts a fake python3; zero value is a healthy 3.12 system Python.
type scenario struct {
	version      string
	noPip        bool
	installFail  string // substring of the pip install args that fails
	checkFailOut string
}

func (s scenario) runner() *hostexec.Fake {
	if s.version == "" {
		s.version = "3.12.4"
	}
	py := func(args []string) ([]byte, error) {
		cmd := strings.Join(args, " ")
		switch {
		case strings.Contains(cmd, "# loghub:inspect"):
			return []byte(`{"version":"` + s.version + `","executable":"/usr/local/bin/python3","prefix":"/usr/local","venv":false,"scripts":"/fake/bin"}` + "\n"), nil
		case strings.Contains(cmd, "# loghub:bootstrap"):
			return []byte(fakeBootstrap), nil
		case strings.Contains(cmd, "# loghub:verify"):
			return []byte("/fake/bin/opentelemetry-instrument\n"), nil
		case cmd == "-m pip --version":
			if s.noPip {
				return nil, &hostexec.ExitError{Cmd: "python3 -m pip --version", Code: 1, Stderr: "No module named pip"}
			}
			return []byte("pip 24.0 from /usr/local/lib/python3.12/site-packages/pip (python 3.12)\n"), nil
		case strings.HasPrefix(cmd, "-m pip install"):
			if s.installFail != "" && strings.Contains(cmd, s.installFail) {
				return nil, &hostexec.ExitError{Cmd: "python3 " + cmd, Code: 1, Stderr: "ERROR: No matching distribution found"}
			}
			return nil, nil
		case cmd == "-m pip check":
			if s.checkFailOut != "" {
				return []byte(s.checkFailOut), &hostexec.ExitError{Cmd: "python3 -m pip check", Code: 1}
			}
			return []byte("No broken requirements found.\n"), nil
		}
		return nil, &hostexec.ExitError{Cmd: "python3 " + cmd, Code: 2, Stderr: "unexpected call"}
	}
	return &hostexec.Fake{Handlers: map[string]hostexec.Handler{
		"python3":                  py,
		"opentelemetry-instrument": hostexec.Out(""), // makes LookPath find it
	}}
}

func TestInstallSuccess(t *testing.T) {
	t.Setenv("LOGHUB_PYTHON", "")
	f := scenario{}.runner()
	wheelExisted := false
	py := f.Handlers["python3"]
	f.Handlers["python3"] = func(args []string) ([]byte, error) {
		if last := args[len(args)-1]; strings.HasSuffix(last, ".whl") {
			_, err := os.Stat(last)
			wheelExisted = err == nil
		}
		return py(args)
	}
	var out bytes.Buffer
	res, err := Install(context.Background(), InstallOptions{Runner: f, Out: &out})
	if err != nil {
		t.Fatal(err)
	}
	if !wheelExisted {
		t.Error("pip install did not get an existing loghub-instrumentation wheel")
	}
	if res.Python != "/usr/local/bin/python3" || res.PythonVersion != "3.12.4" {
		t.Errorf("interpreter: %+v", res)
	}
	wantInstr := []Package{
		{"opentelemetry-instrumentation-logging", ContribVersion},
		{"opentelemetry-instrumentation-wsgi", ContribVersion},
		{"opentelemetry-instrumentation-flask", ContribVersion},
		{"opentelemetry-instrumentation-requests", ContribVersion},
		{InstrumentationName, instrumentationVersion()},
	}
	if want := append(append([]Package(nil), corePackages...), wantInstr...); !reflect.DeepEqual(res.Selected, want) {
		t.Errorf("selected:\n got %v\nwant %v", res.Selected, want)
	}
	wantSkipped := []string{
		"opentelemetry-instrumentation-asyncio: not on the LogHub approved list",
		"opentelemetry-instrumentation-jinja2: not on the LogHub approved list",
	}
	if !reflect.DeepEqual(res.Skipped, wantSkipped) {
		t.Errorf("skipped: %q", res.Skipped)
	}

	const pipInstall = "python3 -m pip install --no-input --disable-pip-version-check "
	wantCalls := []string{
		"python3 -c " + inspectScript,
		"python3 -m pip --version",
		pipInstall + "opentelemetry-api==1.46.1 opentelemetry-sdk==1.46.1 opentelemetry-exporter-otlp-proto-http==1.46.1 opentelemetry-distro==0.67b1 opentelemetry-instrumentation==0.67b1",
		"python3 -c " + bootstrapScript,
		pipInstall + "opentelemetry-instrumentation-logging==0.67b1 opentelemetry-instrumentation-wsgi==0.67b1 opentelemetry-instrumentation-flask==0.67b1 opentelemetry-instrumentation-requests==0.67b1 WHEEL",
		"python3 -m pip check",
		"python3 -c " + verifyScript,
	}
	got := f.Calls()
	for i := range got {
		got[i] = regexp.MustCompile(`\S+loghub_instrumentation-\S+-py3-none-any\.whl$`).ReplaceAllString(got[i], "WHEEL")
	}
	if !reflect.DeepEqual(got, wantCalls) {
		t.Errorf("calls:\n got %q\nwant %q", got, wantCalls)
	}

	for _, s := range []string{
		"interpreter: /usr/local/bin/python3 (Python 3.12.4, system)",
		"launcher:    /fake/bin/opentelemetry-instrument",
		"    opentelemetry-sdk==1.46.1\n",
		"    opentelemetry-instrumentation-flask==0.67b1\n",
		"    loghub-instrumentation==1.0.0+g",
		"  skipped:\n    opentelemetry-instrumentation-asyncio: not on the LogHub approved list\n",
	} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("report missing %q:\n%s", s, out.String())
		}
	}
	if strings.Contains(out.String(), "warning") {
		t.Errorf("unexpected warning:\n%s", out.String())
	}
}

func TestInstallTempDirFailure(t *testing.T) {
	t.Setenv("LOGHUB_PYTHON", "")
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	if _, err := Install(context.Background(), InstallOptions{Runner: scenario{}.runner()}); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Errorf("want a temp dir error, got %v", err)
	}
}

func TestInstallInterpreterChoice(t *testing.T) {
	t.Setenv("LOGHUB_PYTHON", "")
	f := &hostexec.Fake{Handlers: map[string]hostexec.Handler{"python": hostexec.Fail(9, "stop")}}
	if _, err := Install(context.Background(), InstallOptions{Runner: f}); err == nil || f.Calls()[0] != "python -c "+inspectScript {
		t.Errorf("python fallback: %v %q", err, f.Calls())
	}

	t.Setenv("LOGHUB_PYTHON", "/opt/venv/bin/python")
	f = &hostexec.Fake{Handlers: map[string]hostexec.Handler{"/opt/venv/bin/python": hostexec.Fail(9, "stop"), "python3": hostexec.Fail(9, "")}}
	if _, err := Install(context.Background(), InstallOptions{Runner: f}); err == nil || !strings.HasPrefix(f.Calls()[0], "/opt/venv/bin/python -c") {
		t.Errorf("LOGHUB_PYTHON: %v %q", err, f.Calls())
	}

	f = &hostexec.Fake{Handlers: map[string]hostexec.Handler{"py-opt": hostexec.Fail(9, "stop")}}
	if _, err := Install(context.Background(), InstallOptions{Runner: f, Python: "py-opt"}); err == nil || !strings.HasPrefix(f.Calls()[0], "py-opt -c") {
		t.Errorf("opts.Python: %v %q", err, f.Calls())
	}
}

func TestInstallErrors(t *testing.T) {
	t.Setenv("LOGHUB_PYTHON", "")
	cases := []struct {
		name   string
		runner *hostexec.Fake
		want   []string
	}{
		{"no interpreter", &hostexec.Fake{}, []string{"no Python interpreter found", "LOGHUB_PYTHON"}},
		{"too old", scenario{version: "3.9.18"}.runner(), []string{"Python 3.9.18", "too old", ">= 3.10"}},
		{"python2", scenario{version: "2.7.18"}.runner(), []string{"too old"}},
		{"no pip", scenario{noPip: true}.runner(), []string{"pip is not available", "No module named pip"}},
		{"core install fails", scenario{installFail: "opentelemetry-sdk"}.runner(), []string{"pip install failed", "No matching distribution"}},
		{"instrumentor install fails", scenario{installFail: "instrumentation-flask"}.runner(), []string{"pip install failed", "No matching distribution"}},
		{"pip check", scenario{checkFailOut: "opentelemetry-instrumentation-flask 0.67b1 has requirement flask>=1.0, but you have flask 0.9.\n"}.runner(),
			[]string{"incompatible (pip check)", "has requirement flask>=1.0"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Install(context.Background(), InstallOptions{Runner: c.runner})
			if err == nil {
				t.Fatal("no error")
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
		})
	}
}

func TestInstallWarnsWhenLauncherNotOnPath(t *testing.T) {
	t.Setenv("LOGHUB_PYTHON", "")
	f := scenario{}.runner()
	delete(f.Handlers, "opentelemetry-instrument")
	var out bytes.Buffer
	if _, err := Install(context.Background(), InstallOptions{Runner: f, Out: &out}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "warning: /fake/bin/opentelemetry-instrument is not the opentelemetry-instrument found on PATH") {
		t.Errorf("no PATH warning:\n%s", out.String())
	}
}

func TestSelectInstrumentors(t *testing.T) {
	sel, skip := selectInstrumentors("# comment\n\nopentelemetry_instrumentation_Redis==0.67b1\nopentelemetry-instrumentation-redis==0.67b1\nopentelemetry-instrumentation-tortoiseorm>=0.1\nopentelemetry-instrumentation-threading==0.67b1\n")
	if !reflect.DeepEqual(sel, []Package{{"opentelemetry-instrumentation-redis", ContribVersion}, {"opentelemetry-instrumentation-threading", ContribVersion}}) {
		t.Errorf("selected %v", sel)
	}
	if !reflect.DeepEqual(skip, []string{"opentelemetry-instrumentation-tortoiseorm: not on the LogHub approved list"}) {
		t.Errorf("skipped %q", skip)
	}
}
