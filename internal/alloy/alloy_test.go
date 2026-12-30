package alloy

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata golden files")

var testDest = Destinations{
	LokiURL:       "https://loki.staging.test/loki/api/v1/push",
	PrometheusURL: "https://prometheus.staging.test/api/v1/write",
	TempoURL:      "https://tempo.staging.test:4318",
	PyroscopeURL:  "https://pyroscope.staging.test",
}

// testPipe sets every option, as for the MSG91 hosts.
var testPipe = Pipeline{
	TenantID: "15",
	Listen:   "172.17.0.1",
	Labels:   []string{"env=test", "company=Walkover", "product=MSG91", "service_type=api"},
	LogFiles: []string{"path=/var/app/current/aws_inventory/logs/app.log,job=aws-inventory,namespace=/log/aws-inventory,log_type=app", "path=/var/log/app/*.err,job=aws-inventory,log_type=error"},
}

// ebPipe is an Elastic Beanstalk host whose loghub.toml has no [[host.log_files]].
var ebPipe = Pipeline{
	TenantID: "15",
	Listen:   "172.17.0.1",
	Labels:   []string{"env=test", "service_name=aws-inventory", "company=Walkover", "product=MSG91", "service_type=test"},
	EBLogs:   true,
}

func TestRenderGolden(t *testing.T) {
	for _, tc := range []struct {
		golden string
		p      Pipeline
	}{{"loghub.alloy.golden", Pipeline{}}, {"loghub-options.alloy.golden", testPipe}, {"loghub-eb.alloy.golden", ebPipe}} {
		got, err := Render(testDest, tc.p)
		if err != nil {
			t.Fatal(err)
		}
		golden := filepath.Join("testdata", tc.golden)
		if *update {
			if err := os.WriteFile(golden, got, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(golden)
		if err != nil {
			t.Fatalf("%v (run with -update to create)", err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("rendered config differs from %s; re-run with -update after checking it with `alloy fmt`/`alloy run`\n%s", golden, got)
		}
	}
}

func TestRenderOptions(t *testing.T) {
	out, err := Render(testDest, Pipeline{TenantID: "15", Listen: "::1", Labels: []string{"cost=$5"}})
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if n := strings.Count(s, `"X-Scope-OrgID" = "15"`) + strings.Count(s, `tenant_id         = "15"`); n != 4 {
		t.Errorf("tenant on %d destinations, want 4", n)
	}
	for _, want := range []string{`endpoint = "[::1]:4317"`, `"[::1]:4318"`, `replacement   = "$$5"`, `value  = "$5"`} {
		if !strings.Contains(s, want) {
			t.Errorf("config lacks %s", want)
		}
	}
	if _, err := Render(testDest, Pipeline{Listen: "docker0"}); err == nil {
		t.Error("Render accepted an unresolved interface name")
	}
	if def, _ := Render(testDest, Pipeline{}); strings.Contains(string(def), "X-Scope-OrgID") || strings.Contains(string(def), "tenant_id") || strings.Contains(string(def), "local.file_match") {
		t.Error("default config has tenant or log file blocks")
	}
}

func TestPipelineValidate(t *testing.T) {
	if err := testPipe.Validate(); err != nil {
		t.Fatalf("fixture rejected: %v", err)
	}
	for _, tc := range []struct {
		p    Pipeline
		want string
	}{
		{Pipeline{TenantID: "a b"}, "--tenant-id"},
		{Pipeline{TenantID: strings.Repeat("x", 151)}, "--tenant-id"},
		{Pipeline{Listen: "not an iface!"}, "--otlp-listen"},
		{Pipeline{Labels: []string{"env"}}, "not name=value"},
		{Pipeline{Labels: []string{"env="}}, "not name=value"},
		{Pipeline{Labels: []string{"1env=x"}}, "must match"},
		{Pipeline{Labels: []string{"__env=x"}}, "must match"},
		{Pipeline{Labels: []string{"instance=x"}}, "set by loghub"},
		{Pipeline{Labels: []string{"env=a", "env=b"}}, "given twice"},
		{Pipeline{Labels: []string{"env=a,b"}}, "comma"},
		{Pipeline{LogFiles: []string{"path=relative.log,job=a"}}, "absolute"},
		{Pipeline{LogFiles: []string{"path=/a.log"}}, "needs job"},
		{Pipeline{LogFiles: []string{"path=/a.log,job=a,instance=x"}}, `bad field "instance=x"`},
		{Pipeline{LogFiles: []string{"path=/a.log,job=a,1x=y"}}, `bad field "1x=y"`},
		{Pipeline{LogFiles: []string{"path=/a.log,job=a,ns=a,ns=b"}}, `bad field "ns=b"`},
		{Pipeline{LogFiles: []string{"path=/a.log,job=a", "path=/a.log,job=b"}}, "given twice"},
	} {
		err := tc.p.Validate()
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "nothing was changed") {
			t.Errorf("%+v: got %v, want %q", tc.p, err, tc.want)
		}
	}
}

func TestEBPreset(t *testing.T) {
	_, files, err := Pipeline{EBLogs: true, LogFiles: []string{"path=/var/log/nginx/error.log,job=mine"}}.parse()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range files {
		got = append(got, fmt.Sprintf("%s %s %v", f.Path, f.Job, f.Preset))
	}
	want := []string{"/var/log/nginx/error.log mine false", "/var/log/nginx/access.log nginx true",
		"/var/log/web.stdout.log celery true", "/var/log/eb-engine.log eb-engine true", "/var/log/messages messages true"}
	if !slices.Equal(got, want) {
		t.Errorf("files:\n got %q\nwant %q", got, want)
	}
	if _, files, _ := (Pipeline{}).parse(); len(files) != 0 {
		t.Errorf("preset without EBLogs: %v", files)
	}
}

func TestRenderContents(t *testing.T) {
	out, err := Render(testDest, Pipeline{})
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.HasPrefix(s, managedMarker) {
		t.Errorf("config does not start with %q", managedMarker)
	}
	for _, u := range []string{testDest.LokiURL, testDest.PrometheusURL, testDest.TempoURL, testDest.PyroscopeURL} {
		if !strings.Contains(s, `"`+u+`"`) {
			t.Errorf("config is missing %s", u)
		}
	}
	for _, marker := range []string{"{{", "}}", "<no value>", "REPLACE", "CHANGE_ME"} {
		if strings.Contains(s, marker) {
			t.Errorf("config contains unresolved %q", marker)
		}
	}
	blocks := regexp.MustCompile(`(?m)^([a-z][\w.]*) "([^"]*)" \{`).FindAllStringSubmatch(s, -1)
	if len(blocks) != 23 {
		t.Errorf("got %d labelled components, want 23", len(blocks))
	}
	for _, b := range blocks {
		if !strings.HasPrefix(b[2], "loghub") {
			t.Errorf("%s %q: label must start with loghub", b[1], b[2])
		}
	}
	// The four write destinations come first.
	for i, want := range []string{"loki.write", "prometheus.remote_write", "otelcol.exporter.otlphttp", "pyroscope.write"} {
		if blocks[i][1] != want {
			t.Errorf("component %d is %s, want %s", i, blocks[i][1], want)
		}
	}
	if strings.Contains(s, "logs =") {
		t.Error("OTLP logs must not be exported")
	}
}

func TestRenderRejectsInvalid(t *testing.T) {
	if _, err := Render(Destinations{}, Pipeline{}); err == nil {
		t.Fatal("Render accepted empty destinations")
	}
}

func TestValidate(t *testing.T) {
	if err := testDest.Validate(); err != nil {
		t.Fatalf("fixture rejected: %v", err)
	}
	if err := (Destinations{"http://10.0.0.5:3100/loki/api/v1/push", "http://prom:9090/api/v1/write", "http://tempo:4318", "http://pyroscope:4040"}).Validate(); err != nil {
		t.Fatalf("plain http hosts rejected: %v", err)
	}
	for _, tc := range []struct{ url, want string }{
		{"", "is empty"},
		{"   ", "is empty"},
		{"https://REPLACE_ME/loki/api/v1/push", "placeholder"},
		{"https://CHANGE_ME.staging.test", "placeholder"},
		{"https://<loki-host>/push", "placeholder"},
		{"https://{{ .Loki }}/push", "placeholder"},
		{"http://%zz", "cannot be parsed"},
		{"ftp://loki.staging.test", "http or https"},
		{"loki.staging.test/loki/api/v1/push", "http or https"},
		{"https:///loki/api/v1/push", "no host"},
		{"https://loki.invalid/push", "reserved placeholder domain invalid"},
		{"https://example.com/push", "example.com"},
		{"https://loki.example.org/push", "example.org"},
		{"https://a.b.example.net:443/push", "example.net"},
		{"https://loki.example/push", "reserved placeholder domain example"},
	} {
		d := testDest
		d.TempoURL = tc.url
		err := d.Validate()
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "--tempo-url") {
			t.Errorf("%q: got %v, want error naming --tempo-url with %q", tc.url, err, tc.want)
		}
		if err != nil && strings.Contains(err.Error(), "--loki-url") {
			t.Errorf("%q: valid Loki URL reported as bad: %v", tc.url, err)
		}
	}
}

func TestValidateNamesEveryBadDestination(t *testing.T) {
	err := Destinations{"", "https://REPLACE", "ftp://x.test", "https://example.com"}.Validate()
	if err == nil {
		t.Fatal("accepted")
	}
	for _, name := range []string{"--loki-url", "--prometheus-url", "--tempo-url", "--pyroscope-url", "LOGHUB_PYROSCOPE_URL"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error does not name %s: %v", name, err)
		}
	}
}

func TestFindManagedConfig(t *testing.T) {
	root := t.TempDir()
	if got, err := FindManagedConfig(root); err != nil || got != "/etc/alloy/loghub.alloy" {
		t.Fatalf("no env file: %q %v", got, err)
	}
	mustWrite(t, root, envFileRPM, "CONFIG_FILE=\"/opt/alloy.d\"\n")
	if err := os.MkdirAll(filepath.Join(root, "opt", "alloy.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := FindManagedConfig(root); err != nil || got != "/opt/alloy.d/loghub.alloy" {
		t.Fatalf("directory: %q %v", got, err)
	}
	mustWrite(t, root, envFileRPM, "CONFIG_FILE=/srv/alloy/main.alloy\n")
	if got, err := FindManagedConfig(root); err != nil || got != "/srv/alloy/loghub.alloy" {
		t.Fatalf("file: %q %v", got, err)
	}
}

func TestSetEnvValue(t *testing.T) {
	in := "# comment CONFIG_FILE=x\nCONFIG_FILE=\"/etc/alloy/config.alloy\"\nCUSTOM_ARGS=\"\"\n"
	if got := string(setEnvValue([]byte(in), "CONFIG_FILE", "/etc/alloy/config.alloy")); got != in {
		t.Errorf("unchanged value rewrote the file: %q", got)
	}
	want := "# comment CONFIG_FILE=x\nCONFIG_FILE=\"/etc/alloy\"\nCUSTOM_ARGS=\"\"\n"
	if got := string(setEnvValue([]byte(in), "CONFIG_FILE", "/etc/alloy")); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := string(setEnvValue([]byte("A=1"), "CONFIG_FILE", "/x")); got != "A=1\nCONFIG_FILE=\"/x\"\n" {
		t.Errorf("append: %q", got)
	}
}

func mustWrite(t *testing.T, root, p, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(p))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
