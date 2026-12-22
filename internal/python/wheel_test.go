package python

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstrumentationWheel(t *testing.T) {
	path, pkg, err := writeInstrumentationWheel(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if pkg.Name != InstrumentationName || !strings.HasPrefix(pkg.Version, "1.0.0+g") || pkg.Version != instrumentationVersion() {
		t.Errorf("package %v", pkg)
	}
	if filepath.Base(path) != "loghub_instrumentation-"+pkg.Version+"-py3-none-any.whl" {
		t.Errorf("file name %s", path)
	}
	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	files := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close()
		files[f.Name] = string(b)
	}
	info := "loghub_instrumentation-" + pkg.Version + ".dist-info/"
	for _, name := range []string{"__init__.py", "_apscheduler.py", "_clickhouse.py", "_functions.py"} {
		src, _ := instrumentationSrc.ReadFile("loghub_instrumentation/" + name)
		if got, ok := files["loghub_instrumentation/"+name]; !ok || got != string(src) {
			t.Errorf("%s missing or different from the embedded source", name)
		}
	}
	if !strings.Contains(files[info+"entry_points.txt"], "[opentelemetry_instrumentor]\nloghub = loghub_instrumentation:LogHubInstrumentor\n") {
		t.Errorf("entry_points.txt: %q", files[info+"entry_points.txt"])
	}
	if !strings.Contains(files[info+"METADATA"], "Name: loghub-instrumentation\nVersion: "+pkg.Version+"\n") {
		t.Errorf("METADATA: %q", files[info+"METADATA"])
	}
	// Every file but RECORD itself is listed with its sha256 and size.
	lines := strings.Split(strings.TrimSpace(files[info+"RECORD"]), "\n")
	if len(lines) != len(files) {
		t.Fatalf("RECORD has %d lines for %d files", len(lines), len(files))
	}
	for _, l := range lines {
		parts := strings.Split(l, ",")
		if parts[0] == info+"RECORD" {
			continue
		}
		sum := sha256.Sum256([]byte(files[parts[0]]))
		if want := "sha256=" + base64.RawURLEncoding.EncodeToString(sum[:]); parts[1] != want {
			t.Errorf("RECORD hash for %s: %s, want %s", parts[0], parts[1], want)
		}
	}
}
