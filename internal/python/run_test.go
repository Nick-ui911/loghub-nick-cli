package python

import (
	"bytes"
	"errors"
	"io/fs"
	"os/exec"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

var baseEnv = []string{
	"PATH=/usr/bin",
	EnvServiceName + "=checkout",
	EnvEnvironment + "=production",
	EnvOTLPEndpoint + "=http://172.17.0.1:4318",
}

func with(extra ...string) []string { return append(append([]string(nil), baseEnv...), extra...) }

func TestMapEnv(t *testing.T) {
	defaults := []string{
		"OTEL_SERVICE_NAME=checkout",
		"OTEL_RESOURCE_ATTRIBUTES=deployment.environment=production,deployment.environment.name=production",
		"OTEL_EXPORTER_OTLP_ENDPOINT=http://172.17.0.1:4318",
		"OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf",
		"OTEL_TRACES_EXPORTER=otlp",
		"OTEL_METRICS_EXPORTER=otlp",
		"OTEL_LOGS_EXPORTER=otlp",
		"OTEL_PYTHON_LOG_AUTO_INSTRUMENTATION=false",
	}
	cases := []struct {
		name         string
		env          []string
		want         []string // full expected env
		warnContains []string
	}{
		{"defaults", with(), append(with(), defaults...), nil},
		{"merges resource attributes in place, LogHub wins",
			with("OTEL_RESOURCE_ATTRIBUTES=team=payments, deployment.environment=staging,service.name=other,region=eu%2Cwest"),
			append(with("OTEL_RESOURCE_ATTRIBUTES=team=payments,region=eu%2Cwest,deployment.environment=production,deployment.environment.name=production"),
				"OTEL_SERVICE_NAME=checkout", "OTEL_EXPORTER_OTLP_ENDPOINT=http://172.17.0.1:4318", "OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf",
				"OTEL_TRACES_EXPORTER=otlp", "OTEL_METRICS_EXPORTER=otlp", "OTEL_LOGS_EXPORTER=otlp", "OTEL_PYTHON_LOG_AUTO_INSTRUMENTATION=false"),
			[]string{`deployment.environment="staging"`, `service.name="other"`}},
		{"user exporter choices kept, LogHub settings override",
			with("OTEL_TRACES_EXPORTER=console", "OTEL_METRICS_EXPORTER=none", "OTEL_EXPORTER_OTLP_PROTOCOL=grpc", "OTEL_LOGS_EXPORTER=console", "OTEL_SERVICE_NAME=checkout", "OTEL_PYTHON_LOG_AUTO_INSTRUMENTATION=true"),
			append(with("OTEL_TRACES_EXPORTER=console", "OTEL_METRICS_EXPORTER=none", "OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf", "OTEL_LOGS_EXPORTER=otlp", "OTEL_SERVICE_NAME=checkout", "OTEL_PYTHON_LOG_AUTO_INSTRUMENTATION=false"),
				"OTEL_RESOURCE_ATTRIBUTES=deployment.environment=production,deployment.environment.name=production", "OTEL_EXPORTER_OTLP_ENDPOINT=http://172.17.0.1:4318"),
			[]string{`OTEL_EXPORTER_OTLP_PROTOCOL="grpc"`, `OTEL_LOGS_EXPORTER="console"`, `OTEL_PYTHON_LOG_AUTO_INSTRUMENTATION="true"`}},
		{"LOGHUB_LOGS=false turns log export off",
			with(EnvLogs + "=false"),
			append(with(EnvLogs+"=false"), append(defaults[:6:6], "OTEL_LOGS_EXPORTER=none", "OTEL_PYTHON_LOG_AUTO_INSTRUMENTATION=false")...), nil},
		{"environment value is percent-encoded",
			[]string{EnvServiceName + "=svc", EnvEnvironment + "=eu prod,1", EnvOTLPEndpoint + "=https://alloy:4318"},
			[]string{EnvServiceName + "=svc", EnvEnvironment + "=eu prod,1", EnvOTLPEndpoint + "=https://alloy:4318",
				"OTEL_SERVICE_NAME=svc", "OTEL_RESOURCE_ATTRIBUTES=deployment.environment=eu%20prod%2C1,deployment.environment.name=eu%20prod%2C1",
				"OTEL_EXPORTER_OTLP_ENDPOINT=https://alloy:4318", "OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf",
				"OTEL_TRACES_EXPORTER=otlp", "OTEL_METRICS_EXPORTER=otlp", "OTEL_LOGS_EXPORTER=otlp", "OTEL_PYTHON_LOG_AUTO_INSTRUMENTATION=false"}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, warnings, err := mapEnv(c.env)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("env:\n got %q\nwant %q", got, c.want)
			}
			if len(warnings) != len(c.warnContains) {
				t.Errorf("warnings %q", warnings)
			}
			for _, w := range c.warnContains {
				if !strings.Contains(strings.Join(warnings, "\n"), w) {
					t.Errorf("warnings %q lack %q", warnings, w)
				}
			}
		})
	}
}

func TestMapEnvErrors(t *testing.T) {
	cases := []struct {
		env  []string
		want string
	}{
		{[]string{"PATH=/bin", EnvEnvironment + "=x"}, "missing required environment variables: LOGHUB_SERVICE_NAME, LOGHUB_OTLP_ENDPOINT"},
		{[]string{EnvServiceName + "= ", EnvEnvironment + "=", EnvOTLPEndpoint + "=http://h:4318"}, "missing required environment variables: LOGHUB_SERVICE_NAME, LOGHUB_ENVIRONMENT"},
		{with(EnvOTLPEndpoint + "=172.17.0.1:4318"), "must be an http(s) URL with a host"},
		{with(EnvOTLPEndpoint + "=grpc://alloy:4317"), "must be an http(s) URL with a host"},
		{with(EnvOTLPEndpoint + "=http://"), "must be an http(s) URL with a host"},
		{with(EnvLogs + "=sometimes"), `LOGHUB_LOGS="sometimes" is not true or false`},
	}
	for _, c := range cases {
		if _, err := MapEnv(c.env); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: got %v, want %q", c.env, err, c.want)
		}
	}
}

type execCall struct {
	argv0      string
	argv, envv []string
}

// fakeRun runs Run with fake hooks; found lists the commands LookPath resolves.
func fakeRun(argv, env []string, found map[string]string, execErr error) (*execCall, string, error) {
	var call *execCall
	var stderr bytes.Buffer
	err := Run(argv, RunOptions{
		Environ: env,
		LookPath: func(name string) (string, error) {
			if p, ok := found[name]; ok {
				return p, nil
			}
			return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
		},
		Exec: func(argv0 string, argv, envv []string) error {
			call = &execCall{argv0, argv, envv}
			return execErr
		},
		Stderr: &stderr,
	})
	return call, stderr.String(), err
}

var installed = map[string]string{
	"gunicorn":                 "/usr/local/bin/gunicorn",
	"opentelemetry-instrument": "/usr/local/bin/opentelemetry-instrument",
}

func TestRunWrapsAndForwardsArgs(t *testing.T) {
	argv := []string{"gunicorn", "-h", "--", "app:create_app()", "--bind", "0.0.0.0:8000", "a b", `"quoted" 'x'`, ""}
	call, stderr, err := fakeRun(argv, with(), installed, nil)
	if err != nil {
		t.Fatal(err)
	}
	if call.argv0 != "/usr/local/bin/opentelemetry-instrument" {
		t.Errorf("argv0 %q", call.argv0)
	}
	if want := append([]string{"opentelemetry-instrument"}, argv...); !reflect.DeepEqual(call.argv, want) {
		t.Errorf("argv %q", call.argv)
	}
	if !contains(call.envv, "OTEL_SERVICE_NAME=checkout") || !contains(call.envv, "OTEL_LOGS_EXPORTER=otlp") {
		t.Errorf("env not mapped: %q", call.envv)
	}
	if stderr != "" {
		t.Errorf("stderr %q", stderr)
	}
}

func TestRunWarnsOnOverride(t *testing.T) {
	_, stderr, err := fakeRun([]string{"gunicorn"}, with("OTEL_RESOURCE_ATTRIBUTES=deployment.environment=dev"), installed, nil)
	if err != nil || !strings.Contains(stderr, `loghub: warning: OTEL_RESOURCE_ATTRIBUTES deployment.environment="dev" overridden with "production"`) {
		t.Errorf("err %v stderr %q", err, stderr)
	}
}

func TestRunAlreadyWrapped(t *testing.T) {
	for name, c := range map[string]struct {
		argv []string
		env  []string
	}{
		"argv0 is the wrapper": {[]string{"/venv/bin/opentelemetry-instrument", "gunicorn", "app:app"}, with()},
		"PYTHONPATH has auto_instrumentation": {[]string{"gunicorn", "app:app"},
			with("PYTHONPATH=/app:/usr/local/lib/python3.12/site-packages/opentelemetry/instrumentation/auto_instrumentation")},
	} {
		t.Run(name, func(t *testing.T) {
			found := map[string]string{"gunicorn": "/usr/local/bin/gunicorn", c.argv[0]: c.argv[0]}
			call, _, err := fakeRun(c.argv, c.env, found, nil) // wrapper not on PATH: must not be needed
			if err != nil {
				t.Fatal(err)
			}
			if call.argv0 != found[c.argv[0]] || !reflect.DeepEqual(call.argv, c.argv) {
				t.Errorf("exec %q %q", call.argv0, call.argv)
			}
			if !contains(call.envv, "OTEL_SERVICE_NAME=checkout") {
				t.Errorf("env not mapped: %q", call.envv)
			}
		})
	}
}

func TestRunDisabled(t *testing.T) {
	env := []string{"PATH=/usr/bin", "LOGHUB_DISABLED=true"} // no LOGHUB_* config needed
	call, _, err := fakeRun([]string{"gunicorn", "app:app"}, env, map[string]string{"gunicorn": "/usr/local/bin/gunicorn"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if call.argv0 != "/usr/local/bin/gunicorn" || !reflect.DeepEqual(call.argv, []string{"gunicorn", "app:app"}) || !reflect.DeepEqual(call.envv, env) {
		t.Errorf("exec %+v", call)
	}
}

func TestRunErrors(t *testing.T) {
	t.Run("not installed", func(t *testing.T) {
		_, _, err := fakeRun([]string{"gunicorn"}, with(), map[string]string{"gunicorn": "/usr/local/bin/gunicorn"}, nil)
		var ee *ExecError
		if err == nil || errors.As(err, &ee) || !strings.Contains(err.Error(), "loghub install python") || !strings.Contains(err.Error(), "LOGHUB_DISABLED=true") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("missing config", func(t *testing.T) {
		_, _, err := fakeRun([]string{"gunicorn"}, []string{"PATH=/bin"}, installed, nil)
		if err == nil || !strings.Contains(err.Error(), "LOGHUB_SERVICE_NAME, LOGHUB_ENVIRONMENT, LOGHUB_OTLP_ENDPOINT") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("no command", func(t *testing.T) {
		if _, _, err := fakeRun(nil, with(), installed, nil); err == nil {
			t.Error("no error")
		}
	})
	codes := []struct {
		name    string
		argv0   string
		execErr error
		code    int
	}{
		{"command not found", "nope", nil, 127},
		{"exec ENOENT", "gunicorn", syscall.ENOENT, 127},
		{"exec EACCES", "gunicorn", syscall.EACCES, 126},
		{"exec ENOEXEC", "gunicorn", syscall.ENOEXEC, 126},
		{"lookpath permission", "./app.sh", nil, 126},
	}
	for _, c := range codes {
		t.Run(c.name, func(t *testing.T) {
			var err error
			if c.argv0 == "./app.sh" {
				err = Run([]string{c.argv0}, RunOptions{Environ: with(),
					LookPath: func(string) (string, error) { return "", &exec.Error{Name: "./app.sh", Err: fs.ErrPermission} },
					Exec:     func(string, []string, []string) error { return nil }})
			} else {
				_, _, err = fakeRun([]string{c.argv0}, with(), installed, c.execErr)
			}
			var ee *ExecError
			if !errors.As(err, &ee) || ee.Code != c.code {
				t.Errorf("got %v, want ExecError %d", err, c.code)
			}
		})
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
