package alloy

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"regexp"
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

func TestRenderGolden(t *testing.T) {
	got, err := Render(testDest)
	if err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "loghub.alloy.golden")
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
		t.Fatalf("rendered config differs from %s; re-run with -update after checking it with `alloy fmt`/`alloy run`\n%s", golden, got)
	}
}

func TestRenderContents(t *testing.T) {
	out, err := Render(testDest)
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
	if len(blocks) != 13 {
		t.Errorf("got %d labelled components, want 13", len(blocks))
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
	if _, err := Render(Destinations{}); err == nil {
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
