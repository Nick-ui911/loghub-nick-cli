package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Nick-ui911/loghub-nick-cli/internal/alloy"
	"github.com/Nick-ui911/loghub-nick-cli/internal/hostexec"
	"github.com/Nick-ui911/loghub-nick-cli/internal/python"
)

func writeConfig(t *testing.T, dir, body string) string {
	t.Helper()
	p := filepath.Join(dir, "loghub.toml")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

const fullConfig = `# every setting
service_name  = "billing-api"
environment   = "staging"
otlp_endpoint = "http://172.17.0.1:4318"
trace_functions = [
  "app.jobs:sync_orders",
  "app.reports:Report.build",
]
disabled_instrumentations = ["jinja2", "kafka"]
disabled = true
logs = false
python = "/app/.venv/bin/python"

[host]
loki_url = "https://loki.example/push"
prometheus_url = "https://prom.example/write"
tempo_url = "https://tempo.example"
pyroscope_url = "https://pyro.example"
tenant_id = "15"
otlp_listen = "docker0"
labels = { env = "test", company = "Walkover" }
take_over = true
eb_logs = true

[[host.log_files]]
path = "/var/app/current/logs/app.log"
job = "billing"
namespace = "/log/billing"

[[host.log_files]]
path = "/var/log/billing/*.err"
job = "billing"
log_type = "error"
`

func TestConfigAllSettings(t *testing.T) {
	p := writeConfig(t, t.TempDir(), fullConfig)
	in := []string{"PATH=/bin", ConfigEnv + "=" + p}
	got, _, err := withConfig(in)
	if err != nil {
		t.Fatal(err)
	}
	want := append(slices.Clone(in),
		"LOGHUB_SERVICE_NAME=billing-api",
		"LOGHUB_ENVIRONMENT=staging",
		"LOGHUB_OTLP_ENDPOINT=http://172.17.0.1:4318",
		"LOGHUB_TRACE_FUNCTIONS=app.jobs:sync_orders,app.reports:Report.build",
		"OTEL_PYTHON_DISABLED_INSTRUMENTATIONS=jinja2,kafka",
		"LOGHUB_DISABLED=true",
		"LOGHUB_LOGS=false",
		"LOGHUB_PYTHON=/app/.venv/bin/python",
		"LOGHUB_LOKI_URL=https://loki.example/push",
		"LOGHUB_PROMETHEUS_URL=https://prom.example/write",
		"LOGHUB_TEMPO_URL=https://tempo.example",
		"LOGHUB_PYROSCOPE_URL=https://pyro.example",
		"LOGHUB_TENANT_ID=15",
		"LOGHUB_OTLP_LISTEN=docker0",
		"LOGHUB_LABELS=company=Walkover,env=test",
		"LOGHUB_LOG_FILES=path=/var/app/current/logs/app.log,job=billing,namespace=/log/billing;path=/var/log/billing/*.err,job=billing,log_type=error",
		"LOGHUB_TAKE_OVER=true",
		"LOGHUB_EB_LOGS=true",
	)
	if !slices.Equal(got, want) {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestConfigEnvWins(t *testing.T) {
	p := writeConfig(t, t.TempDir(), "service_name = \"from-file\"\nenvironment = \"staging\"\n")
	in := make([]string, 3, 10) // spare capacity: the caller's array must not be written
	copy(in, []string{ConfigEnv + "=" + p, "LOGHUB_ENVIRONMENT=production", "LOGHUB_SERVICE_NAME="})
	got, _, err := withConfig(in)
	if err != nil {
		t.Fatal(err)
	}
	// set wins; set-but-empty counts as unset
	if want := append(slices.Clone(in), "LOGHUB_SERVICE_NAME=from-file"); !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	if extra := in[:4][3]; extra != "" {
		t.Fatalf("caller's array was written: %q", extra)
	}
}

func TestConfigDefaultFile(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	in := []string{"PATH=/bin"}
	if got, _, err := withConfig(in); err != nil || !slices.Equal(got, in) {
		t.Fatalf("no file: got %q %v", got, err)
	}
	writeConfig(t, dir, `service_name = "api"`)
	if got, _, err := withConfig(in); err != nil || !slices.Equal(got, append(slices.Clone(in), "LOGHUB_SERVICE_NAME=api")) {
		t.Fatalf("./loghub.toml: got %q %v", got, err)
	}
}

func TestConfigErrors(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct{ body, msg string }{
		{`servce_name = "api"`, "unknown setting servce_name"},
		{"[extra]\nfoo = 1", "unknown setting extra"},
		{"[python]\nversion = \"3.12\"", "python"},
		{`trace_functions = "app:f"`, "trace_functions"},
		{`disabled = "yes"`, "disabled"},
		{`service_name = "api`, "line 1"},
		{`loki_url = "https://loki.example"`, "unknown setting loki_url"}, // belongs under [host]
		{`host = "x"`, "host"},
	} {
		p := writeConfig(t, dir, tc.body)
		_, _, err := withConfig([]string{ConfigEnv + "=" + p})
		if err == nil || !strings.HasPrefix(err.Error(), "config "+p+": ") || !strings.Contains(err.Error(), tc.msg) {
			t.Errorf("%q: got %v, want %q", tc.body, err, tc.msg)
		}
	}
	missing := filepath.Join(dir, "nope.toml")
	if _, _, err := withConfig([]string{ConfigEnv + "=" + missing}); err == nil || !strings.Contains(err.Error(), missing) {
		t.Errorf("named missing file: got %v", err)
	}
}

func TestConfigReachesCommands(t *testing.T) {
	p := writeConfig(t, t.TempDir(), fullConfig)
	var opts python.RunOptions
	d := Deps{
		Environ:   []string{ConfigEnv + "=" + p, "LOGHUB_ENVIRONMENT=production"},
		RunPython: func(_ []string, o python.RunOptions) error { opts = o; return nil },
	}
	if code, _, errOut := run(d, "run", "python", "--", "gunicorn"); code != 0 {
		t.Fatalf("code %d: %s", code, errOut)
	}
	for _, kv := range []string{"LOGHUB_TRACE_FUNCTIONS=app.jobs:sync_orders,app.reports:Report.build", "LOGHUB_ENVIRONMENT=production"} {
		if !slices.Contains(opts.Environ, kv) {
			t.Errorf("run python environ lacks %q: %q", kv, opts.Environ)
		}
	}
	if slices.Contains(opts.Environ, "LOGHUB_ENVIRONMENT=staging") {
		t.Errorf("file value added next to the env one: %q", opts.Environ)
	}
	// install flags take their defaults from the file too
	if _, out, _ := run(d, "install", "--help"); !strings.Contains(out, `(default "https://loki.example/push")`) {
		t.Errorf("install help lacks the file's loki_url:\n%s", out)
	}
}

func TestConfigErrorExitsBeforeCommands(t *testing.T) {
	p := writeConfig(t, t.TempDir(), `servce_name = "api"`)
	called := false
	d := Deps{
		Environ:   []string{ConfigEnv + "=" + p},
		RunPython: func([]string, python.RunOptions) error { called = true; return nil },
	}
	code, out, errOut := run(d, "run", "python", "--", "gunicorn")
	if code != 1 || out != "" || called || errOut != "Error: config "+p+": unknown setting servce_name\n" {
		t.Fatalf("code %d out %q called %v stderr %q", code, out, called, errOut)
	}
}

// An unknown [host] key (one a newer loghub adds) must not stop the app, only install.
func TestConfigUnknownHostKey(t *testing.T) {
	p := writeConfig(t, t.TempDir(), "service_name = \"api\"\n[host]\nloki_url = \"https://loki.example/push\"\nfuture_setting = \"x\"\n")
	env, hostErr, err := withConfig([]string{ConfigEnv + "=" + p})
	if err != nil || !slices.Contains(env, "LOGHUB_LOKI_URL=https://loki.example/push") {
		t.Fatalf("env %q err %v", env, err)
	}
	if hostErr == nil || !strings.Contains(hostErr.Error(), "unknown setting host.future_setting") {
		t.Fatalf("hostErr %v", hostErr)
	}

	installed := false
	d := Deps{
		Environ:   []string{ConfigEnv + "=" + p},
		RunPython: func([]string, python.RunOptions) error { return nil },
		InstallPython: func(context.Context, python.InstallOptions) (*python.InstallResult, error) {
			return &python.InstallResult{}, nil
		},
		InstallAlloy: func(context.Context, alloy.Options) (*alloy.Result, error) {
			installed = true
			return &alloy.Result{}, nil
		},
	}
	for _, args := range [][]string{{"run", "python", "--", "gunicorn"}, {"install", "python"}} {
		if code, _, errOut := run(d, args...); code != 0 {
			t.Errorf("%v: code %d: %s", args, code, errOut)
		}
	}
	for _, args := range [][]string{{"install"}, {"install", "--dry-run"}} {
		code, _, errOut := run(d, args...)
		if code != 1 || installed || !strings.Contains(errOut, "unknown setting host.future_setting") {
			t.Errorf("%v: code %d installed %v stderr %q", args, code, installed, errOut)
		}
	}
}

// The [host] settings reach alloy.Install through the env; a flag replaces them.
func TestInstallOptions(t *testing.T) {
	p := writeConfig(t, t.TempDir(), fullConfig)
	var got alloy.Options
	d := Deps{
		Environ:      []string{ConfigEnv + "=" + p},
		InstallAlloy: func(_ context.Context, o alloy.Options) (*alloy.Result, error) { got = o; return &alloy.Result{}, nil },
	}
	if code, _, errOut := run(d, "install"); code != 0 {
		t.Fatalf("code %d: %s", code, errOut)
	}
	want := alloy.Pipeline{
		TenantID: "15",
		Listen:   "docker0",
		// env is given in [host] labels; service_name comes from the app's service_name.
		Labels:   []string{"company=Walkover", "env=test", "service_name=billing-api"},
		LogFiles: []string{"path=/var/app/current/logs/app.log,job=billing,namespace=/log/billing", "path=/var/log/billing/*.err,job=billing,log_type=error"},
		EBLogs:   true, // eb_logs = true, though this is not an Elastic Beanstalk host
	}
	if fmt.Sprint(got.Pipeline) != fmt.Sprint(want) || !got.TakeOver || got.InterfaceIP != nil {
		t.Errorf("from file: %+v take-over %v", got.Pipeline, got.TakeOver)
	}

	_, _, _ = run(d, "install", "--tenant-id", "42", "--otlp-listen", "10.0.0.5", "--label", "env=prod", "--label", "product=MSG91",
		"--log-file", "path=/x.log,job=x", "--take-over=false", "--eb-logs=false")
	want = alloy.Pipeline{TenantID: "42", Listen: "10.0.0.5", Labels: []string{"env=prod", "product=MSG91", "service_name=billing-api"}, LogFiles: []string{"path=/x.log,job=x"}}
	if fmt.Sprint(got.Pipeline) != fmt.Sprint(want) || got.TakeOver {
		t.Errorf("flags: %+v take-over %v", got.Pipeline, got.TakeOver)
	}

	if _, out, _ := run(d, "install", "--help"); strings.Contains(out, "15") {
		t.Errorf("--help shows the tenant:\n%s", out)
	}
	d.Environ = []string{"LOGHUB_TAKE_OVER=yes please"}
	if code, _, errOut := run(d, "install"); code != 2 || !strings.Contains(errOut, `LOGHUB_TAKE_OVER="yes please" is not true or false`) {
		t.Errorf("bad LOGHUB_TAKE_OVER: code %d %q", code, errOut)
	}
}

// On Elastic Beanstalk, LOGHUB_* properties rank between real variables and the file.
func TestEBProperties(t *testing.T) {
	p := writeConfig(t, t.TempDir(), "service_name = \"api\"\nenvironment = \"staging\"\n[host]\ntenant_id = \"1\"\neb_logs = true\n")
	var got alloy.Options
	props := `{"LOGHUB_ENVIRONMENT": "prod", "LOGHUB_TENANT_ID": "7", "LOGHUB_OTLP_LISTEN": "docker0", "LOGHUB_EB_LOGS": "false", "SERVICE_NAME": "ignored"}`
	f := &hostexec.Fake{Handlers: map[string]hostexec.Handler{ebGetConfig: hostexec.Out(props)}}
	d := Deps{
		Environ:      []string{ConfigEnv + "=" + p, "LOGHUB_TENANT_ID=9"},
		Runner:       f,
		InstallAlloy: func(_ context.Context, o alloy.Options) (*alloy.Result, error) { got = o; return &alloy.Result{}, nil },
	}
	if code, _, errOut := run(d, "install"); code != 0 {
		t.Fatalf("code %d: %s", code, errOut)
	}
	// variable 9 beats property 7 beats file 1; property prod beats file staging; property eb_logs false beats file true
	want := alloy.Pipeline{TenantID: "9", Listen: "docker0", Labels: []string{"env=prod", "service_name=api"}}
	if fmt.Sprint(got.Pipeline) != fmt.Sprint(want) {
		t.Errorf("got %+v, want %+v", got.Pipeline, want)
	}
	if c := f.Calls(); len(c) != 1 || c[0] != ebGetConfig+" environment" {
		t.Errorf("calls %q", c)
	}

	// eb_logs: flag > variable > property
	d.Environ = append(d.Environ, "LOGHUB_EB_LOGS=true")
	if _, _, _ = run(d, "install"); !got.Pipeline.EBLogs {
		t.Error("LOGHUB_EB_LOGS=true lost to the property")
	}
	if _, _, _ = run(d, "install", "--eb-logs=false"); got.Pipeline.EBLogs {
		t.Error("--eb-logs=false lost to LOGHUB_EB_LOGS")
	}

	// Unreadable properties: still an Elastic Beanstalk host, so the preset is on by default.
	d.Environ = []string{"LOGHUB_TENANT_ID=9"}
	f.Handlers[ebGetConfig] = hostexec.Out("not json")
	code, _, errOut := run(d, "install")
	if code != 0 || !strings.Contains(errOut, "ignoring Elastic Beanstalk environment properties") || got.Pipeline.TenantID != "9" || !got.Pipeline.EBLogs {
		t.Errorf("bad properties: code %d stderr %q eb_logs %v", code, errOut, got.Pipeline.EBLogs)
	}
}
