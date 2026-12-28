package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
python = "/app/.venv/bin/python"
loki_url = "https://loki.example/push"
prometheus_url = "https://prom.example/write"
tempo_url = "https://tempo.example"
pyroscope_url = "https://pyro.example"
`

func TestConfigAllSettings(t *testing.T) {
	p := writeConfig(t, t.TempDir(), fullConfig)
	in := []string{"PATH=/bin", ConfigEnv + "=" + p}
	got, err := withConfig(in)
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
		"LOGHUB_PYTHON=/app/.venv/bin/python",
		"LOGHUB_LOKI_URL=https://loki.example/push",
		"LOGHUB_PROMETHEUS_URL=https://prom.example/write",
		"LOGHUB_TEMPO_URL=https://tempo.example",
		"LOGHUB_PYROSCOPE_URL=https://pyro.example",
	)
	if !slices.Equal(got, want) {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestConfigEnvWins(t *testing.T) {
	p := writeConfig(t, t.TempDir(), "service_name = \"from-file\"\nenvironment = \"staging\"\n")
	in := make([]string, 3, 10) // spare capacity: the caller's array must not be written
	copy(in, []string{ConfigEnv + "=" + p, "LOGHUB_ENVIRONMENT=production", "LOGHUB_SERVICE_NAME="})
	got, err := withConfig(in)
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
	if got, err := withConfig(in); err != nil || !slices.Equal(got, in) {
		t.Fatalf("no file: got %q %v", got, err)
	}
	writeConfig(t, dir, `service_name = "api"`)
	if got, err := withConfig(in); err != nil || !slices.Equal(got, append(slices.Clone(in), "LOGHUB_SERVICE_NAME=api")) {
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
	} {
		p := writeConfig(t, dir, tc.body)
		_, err := withConfig([]string{ConfigEnv + "=" + p})
		if err == nil || !strings.HasPrefix(err.Error(), "config "+p+": ") || !strings.Contains(err.Error(), tc.msg) {
			t.Errorf("%q: got %v, want %q", tc.body, err, tc.msg)
		}
	}
	missing := filepath.Join(dir, "nope.toml")
	if _, err := withConfig([]string{ConfigEnv + "=" + missing}); err == nil || !strings.Contains(err.Error(), missing) {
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
