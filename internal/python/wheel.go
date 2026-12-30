package python

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// InstrumentationName is LogHub's own Python package: app log records over OTLP,
// APScheduler and clickhouse-connect spans, and LOGHUB_TRACE_FUNCTIONS.
const InstrumentationName = "loghub-instrumentation"

// EnvTraceFunctions lists extra functions to trace, read by that package.
const EnvTraceFunctions = "LOGHUB_TRACE_FUNCTIONS"

// The package source ships inside the binary and becomes a wheel at install time,
// so the installed package can never be out of date with the source.
//
//go:embed loghub_instrumentation/*.py
var instrumentationSrc embed.FS

// instrumentationFiles returns the package source keyed by its path in the wheel.
// The go:embed pattern above guarantees these reads succeed.
func instrumentationFiles() (names []string, files map[string][]byte) {
	files = map[string][]byte{}
	entries, _ := instrumentationSrc.ReadDir("loghub_instrumentation")
	for _, e := range entries {
		n := "loghub_instrumentation/" + e.Name()
		files[n], _ = instrumentationSrc.ReadFile(n)
		names = append(names, n)
	}
	return names, files
}

// instrumentationVersion is 1.0.0 plus a hash of the source as a local version, so
// a changed package always reinstalls over an older copy.
func instrumentationVersion() string {
	names, files := instrumentationFiles()
	h := sha256.New()
	for _, n := range names {
		fmt.Fprintf(h, "%s\x00%d\x00", n, len(files[n]))
		h.Write(files[n])
	}
	return "1.0.0+g" + hex.EncodeToString(h.Sum(nil))[:12]
}

// writeInstrumentationWheel writes the package as a pure-Python wheel into dir.
func writeInstrumentationWheel(dir string) (path string, pkg Package, err error) {
	pkg = Package{InstrumentationName, instrumentationVersion()}
	distInfo := "loghub_instrumentation-" + pkg.Version + ".dist-info/"
	names, files := instrumentationFiles()
	add := func(name, content string) { files[name] = []byte(content); names = append(names, name) }
	add(distInfo+"METADATA", "Metadata-Version: 2.1\nName: "+pkg.Name+"\nVersion: "+pkg.Version+
		"\nSummary: LogHub spans for APScheduler, clickhouse-connect and LOGHUB_TRACE_FUNCTIONS\nRequires-Python: >="+minPython+
		"\nRequires-Dist: opentelemetry-api\nRequires-Dist: opentelemetry-instrumentation\nRequires-Dist: wrapt\n")
	add(distInfo+"WHEEL", "Wheel-Version: 1.0\nGenerator: loghub\nRoot-Is-Purelib: true\nTag: py3-none-any\n")
	add(distInfo+"entry_points.txt", "[opentelemetry_instrumentor]\nloghub = loghub_instrumentation:LogHubInstrumentor\n")

	var record strings.Builder
	for _, n := range names {
		sum := sha256.Sum256(files[n])
		fmt.Fprintf(&record, "%s,sha256=%s,%d\n", n, base64.RawURLEncoding.EncodeToString(sum[:]), len(files[n]))
	}
	add(distInfo+"RECORD", record.String()+distInfo+"RECORD,,\n")

	// Writes into a bytes.Buffer cannot fail; the file write below can.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, n := range names {
		w, _ := zw.Create(n)
		_, _ = w.Write(files[n])
	}
	_ = zw.Close()
	path = filepath.Join(dir, "loghub_instrumentation-"+pkg.Version+"-py3-none-any.whl")
	return path, pkg, os.WriteFile(path, buf.Bytes(), 0o644)
}
