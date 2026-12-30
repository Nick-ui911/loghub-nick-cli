package doctor

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Nick-ui911/loghub-nick-cli/internal/hostexec"
)

func dialOK(addrs *[]string) func(context.Context, string, string) (net.Conn, error) {
	return func(_ context.Context, _, addr string) (net.Conn, error) {
		*addrs = append(*addrs, addr)
		c, s := net.Pipe()
		s.Close()
		return c, nil
	}
}

func dialFail(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("connection refused")
}

func touch(t *testing.T, root, p string) {
	t.Helper()
	full := filepath.Join(root, p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func statuses(rs []Result) map[string]Status {
	m := map[string]Status{}
	for _, r := range rs {
		m[r.Name] = r.Status
	}
	return m
}

func TestHostOK(t *testing.T) {
	root := t.TempDir()
	touch(t, root, "/etc/alloy/loghub.alloy")
	touch(t, root, "/var/run/docker.sock")
	var dialed []string
	rs := Host(context.Background(), Options{
		Runner: &hostexec.Fake{Handlers: map[string]hostexec.Handler{
			"alloy":     hostexec.Out("alloy, version v1.5.0\nbuild info\n"),
			"systemctl": hostexec.Out("active\n"),
		}},
		Root:              root,
		Dial:              dialOK(&dialed),
		FindManagedConfig: func(string) (string, error) { return "/etc/alloy/loghub.alloy", nil },
	})
	for _, r := range rs {
		if r.Status != OK {
			t.Errorf("%s: %s %s", r.Name, r.Status, r.Detail)
		}
	}
	if len(rs) != 5 || rs[0].Detail != "alloy, version v1.5.0" {
		t.Fatalf("results: %+v", rs)
	}
	if len(dialed) != 1 || dialed[0] != "127.0.0.1:4318" {
		t.Fatalf("dialed %q", dialed)
	}
	var buf bytes.Buffer
	if n := Print(&buf, rs); n != 0 || strings.Count(buf.String(), "\n") != 5 {
		t.Fatalf("print: %d %q", n, buf.String())
	}
}

func TestHostFailures(t *testing.T) {
	root := t.TempDir()
	rs := Host(context.Background(), Options{
		Runner: &hostexec.Fake{Handlers: map[string]hostexec.Handler{
			"systemctl": func([]string) ([]byte, error) {
				return []byte("inactive\n"), &hostexec.ExitError{Cmd: "systemctl", Code: 3}
			},
		}},
		Root:              root,
		Dial:              dialFail,
		FindManagedConfig: func(string) (string, error) { return "", errors.New("no alloy env file") },
	})
	want := map[string]Status{
		"alloy binary": Fail, "alloy service": Fail, "managed config": Fail,
		"otlp receiver": Fail, "docker socket": Warn,
	}
	got := statuses(rs)
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %s, want %s", k, got[k], v)
		}
	}
	if rs[1].Detail != "alloy.service is inactive" || rs[2].Detail != "no alloy env file" {
		t.Errorf("details: %+v", rs)
	}
	if n := Print(&bytes.Buffer{}, rs); n != 4 {
		t.Errorf("failed = %d, want 4", n)
	}

	// Config path found but file missing under root.
	rs = Host(context.Background(), Options{
		Runner:            &hostexec.Fake{},
		Root:              root,
		Dial:              dialFail,
		FindManagedConfig: func(string) (string, error) { return "/etc/alloy/loghub.alloy", nil },
	})
	if r := rs[2]; r.Status != Fail || !strings.Contains(r.Detail, "not found") {
		t.Errorf("missing config: %+v", r)
	}
}

func TestPythonOK(t *testing.T) {
	var dialed []string
	runner := &hostexec.Fake{Handlers: map[string]hostexec.Handler{
		"opentelemetry-instrument": hostexec.Out(""),
		"/venv/bin/python":         hostexec.Out(""),
	}}
	rs := Python(context.Background(), Options{
		Runner: runner,
		Environ: []string{
			"LOGHUB_SERVICE_NAME=api", "LOGHUB_ENVIRONMENT=prod",
			"LOGHUB_OTLP_ENDPOINT=http://alloy", "LOGHUB_PYTHON=/venv/bin/python",
		},
		Dial: dialOK(&dialed),
	})
	for _, r := range rs {
		if r.Status != OK && !(r.Name == "trace functions" && r.Status == Skip) {
			t.Errorf("%s: %s %s", r.Name, r.Status, r.Detail)
		}
	}
	if len(dialed) != 1 || dialed[0] != "alloy:4318" {
		t.Errorf("dialed %q", dialed)
	}
	if c := runner.Calls(); len(c) != 1 || c[0] != "/venv/bin/python -c import opentelemetry.instrumentation" {
		t.Errorf("calls %q", c)
	}
}

func TestPythonFailures(t *testing.T) {
	runner := &hostexec.Fake{Handlers: map[string]hostexec.Handler{
		"python3": hostexec.Fail(1, "ModuleNotFoundError: No module named 'opentelemetry'"),
	}}
	rs := Python(context.Background(), Options{Runner: runner, Dial: dialFail})
	want := map[string]Status{
		"LOGHUB_SERVICE_NAME": Fail, "LOGHUB_ENVIRONMENT": Fail, "LOGHUB_OTLP_ENDPOINT": Fail,
		"opentelemetry-instrument": Fail, "otel packages": Fail, "collector": Skip,
	}
	got := statuses(rs)
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %s, want %s", k, got[k], v)
		}
	}

	rs = Python(context.Background(), Options{Runner: runner, Dial: dialFail, Environ: []string{"LOGHUB_OTLP_ENDPOINT=https://otel.example"}})
	if r := rs[len(rs)-1]; r.Status != Fail || r.Detail != "connection refused" {
		t.Errorf("collector: %+v", r)
	}
}

func TestPythonOverrides(t *testing.T) {
	base := []string{"LOGHUB_SERVICE_NAME=api", "LOGHUB_ENVIRONMENT=prod", "LOGHUB_OTLP_ENDPOINT=http://alloy"}
	for _, tc := range []struct {
		name   string
		env    []string
		status Status
		detail []string
	}{
		{"none set", nil, OK, []string{"none set"}},
		{"sdk enabled", []string{"OTEL_SDK_DISABLED=false"}, OK, []string{"none set"}},
		{"empty is unset", []string{"OTEL_CONFIG_FILE="}, OK, []string{"none set"}},
		{"one", []string{"OTEL_CONFIG_FILE=/x.yaml"}, Warn, []string{`OTEL_CONFIG_FILE="/x.yaml"`}},
		{"several", []string{
			"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=http://other:4318", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT=http://m:4318",
			"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL=grpc", "OTEL_EXPORTER_OTLP_METRICS_PROTOCOL=grpc", "OTEL_SDK_DISABLED=TRUE",
		}, Warn, []string{
			`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="http://other:4318"`, `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT="http://m:4318"`,
			`OTEL_EXPORTER_OTLP_TRACES_PROTOCOL="grpc"`, `OTEL_EXPORTER_OTLP_METRICS_PROTOCOL="grpc"`, `OTEL_SDK_DISABLED="TRUE"`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dialed []string
			rs := Python(context.Background(), Options{
				Runner: &hostexec.Fake{Handlers: map[string]hostexec.Handler{
					"opentelemetry-instrument": hostexec.Out(""), "python3": hostexec.Out(""),
				}},
				Environ: append(append([]string(nil), base...), tc.env...),
				Dial:    dialOK(&dialed),
			})
			var r Result
			for _, x := range rs {
				if x.Name == "otel overrides" {
					r = x
				}
			}
			if r.Status != tc.status {
				t.Fatalf("status %s, want %s: %q", r.Status, tc.status, r.Detail)
			}
			for _, d := range tc.detail {
				if !strings.Contains(r.Detail, d) {
					t.Errorf("detail %q lacks %q", r.Detail, d)
				}
			}
			// A WARN never fails doctor: every other check here is OK.
			if n := Print(&bytes.Buffer{}, rs); n != 0 {
				t.Errorf("failed = %d, want 0", n)
			}
		})
	}
}

func TestPythonLogExport(t *testing.T) {
	for _, tc := range []struct {
		env    string
		status Status
		detail string
	}{
		{"", OK, "on: log records go over OTLP"},
		{"true", OK, "on:"},
		{"false", Skip, "off (LOGHUB_LOGS=false)"},
		{"maybe", Fail, `LOGHUB_LOGS="maybe" is not true or false`},
	} {
		rs := Python(context.Background(), Options{
			Runner:  &hostexec.Fake{Handlers: map[string]hostexec.Handler{"opentelemetry-instrument": hostexec.Out(""), "python3": hostexec.Out("")}},
			Environ: []string{"LOGHUB_SERVICE_NAME=api", "LOGHUB_ENVIRONMENT=prod", "LOGHUB_OTLP_ENDPOINT=http://alloy", "LOGHUB_LOGS=" + tc.env},
			Dial:    dialOK(new([]string)),
		})
		var r Result
		for _, x := range rs {
			if x.Name == "log export" {
				r = x
			}
		}
		if r.Status != tc.status || !strings.Contains(r.Detail, tc.detail) {
			t.Errorf("%q: %s %q, want %s %q", tc.env, r.Status, r.Detail, tc.status, tc.detail)
		}
	}
}

func TestPythonTraceFunctions(t *testing.T) {
	for _, tc := range []struct {
		env    string
		status Status
		detail string
	}{
		{"", Skip, "LOGHUB_TRACE_FUNCTIONS not set"},
		{"  ,  ", Skip, "not set"},
		{"app.billing:run_invoices, app.export:Exporter.build\tjobs:sync", OK, "3 entries"},
		{"app:run,nocolon, app:, :f, a b:c.d, app.x:Y..z", Warn, `5 of 7 entries malformed (want module:function or module:Class.method): "nocolon", "app:", ":f", "a", "app.x:Y..z"`},
		{"équipe:tâche", OK, "1 entries"},
	} {
		rs := Python(context.Background(), Options{
			Runner:  &hostexec.Fake{Handlers: map[string]hostexec.Handler{"opentelemetry-instrument": hostexec.Out(""), "python3": hostexec.Out("")}},
			Environ: []string{"LOGHUB_SERVICE_NAME=api", "LOGHUB_ENVIRONMENT=prod", "LOGHUB_OTLP_ENDPOINT=http://alloy", "LOGHUB_TRACE_FUNCTIONS=" + tc.env},
			Dial:    dialOK(new([]string)),
		})
		var r Result
		for _, x := range rs {
			if x.Name == "trace functions" {
				r = x
			}
		}
		if r.Status != tc.status || !strings.Contains(r.Detail, tc.detail) {
			t.Errorf("%q: %s %q, want %s %q", tc.env, r.Status, r.Detail, tc.status, tc.detail)
		}
		if n := Print(&bytes.Buffer{}, rs); n != 0 {
			t.Errorf("%q: failed = %d, want 0", tc.env, n)
		}
	}
}

func TestEndpointAddr(t *testing.T) {
	for in, want := range map[string]string{
		"http://alloy":              "alloy:4318",
		"http://10.0.0.5:4319/":     "10.0.0.5:4319",
		"https://otel.example":      "otel.example:443",
		"https://otel.example:8443": "otel.example:8443",
		"http://[::1]":              "[::1]:4318",
		"alloy:4318":                "",
		"grpc://alloy:4317":         "",
		"http://":                   "",
	} {
		got, err := endpointAddr(in)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("endpointAddr(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}
