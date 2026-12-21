// Package alloy installs or reuses Grafana Alloy on a Linux host and applies the
// LogHub-managed pipeline config. Owned by the Alloy workstream.
package alloy

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"text/template"

	"github.com/Nick-ui911/loghub-nick-cli/internal/hostexec"
)

// ManagedConfigName is the file loghub owns inside Alloy's config directory.
const ManagedConfigName = "loghub.alloy"

// managedMarker starts every managed config; a loghub.alloy without it is not ours.
const managedMarker = "// Managed by loghub."

// defaultConfigDir is where the Alloy packages keep their config.
const defaultConfigDir = "/etc/alloy"

//go:embed loghub.alloy.tmpl
var templateText string

var configTemplate = template.Must(template.New(ManagedConfigName).Option("missingkey=error").Parse(templateText))

// Destinations are the four write routes rendered into the managed Alloy config.
type Destinations struct {
	LokiURL       string // Loki push API, e.g. https://loki.staging.test/loki/api/v1/push
	PrometheusURL string // Prometheus remote-write, e.g. https://prometheus.staging.test/api/v1/write
	TempoURL      string // Tempo OTLP/HTTP endpoint, e.g. https://tempo.staging.test:4318
	PyroscopeURL  string // Pyroscope base URL, e.g. https://pyroscope.staging.test
}

// Options configures Install.
type Options struct {
	Runner       hostexec.Runner
	Root         string // filesystem prefix for every host path; "/" on a real host
	Destinations Destinations
	DryRun       bool      // render and validate, report the plan, change nothing
	Out          io.Writer // progress messages
	Euid         int       // effective uid; root is required only when Root is "/"
}

// Result reports what Install did.
type Result struct {
	AlloyInstalled bool   // this run installed the Alloy package
	Changed        bool   // false when config and service were already up to date
	ConfigPath     string // managed config path (without Root prefix)
}

// Validate rejects missing, placeholder or non-http(s) destinations. The error
// names every bad destination.
func (d Destinations) Validate() error {
	var bad []string
	for _, f := range []struct{ name, flag, env, value string }{
		{"Loki", "--loki-url", "LOGHUB_LOKI_URL", d.LokiURL},
		{"Prometheus", "--prometheus-url", "LOGHUB_PROMETHEUS_URL", d.PrometheusURL},
		{"Tempo", "--tempo-url", "LOGHUB_TEMPO_URL", d.TempoURL},
		{"Pyroscope", "--pyroscope-url", "LOGHUB_PYROSCOPE_URL", d.PyroscopeURL},
	} {
		if problem := checkURL(f.value); problem != "" {
			bad = append(bad, fmt.Sprintf("%s URL (%s / %s) %q %s", f.name, f.flag, f.env, f.value, problem))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("invalid LogHub destinations, nothing was changed:\n  %s", strings.Join(bad, "\n  "))
	}
	return nil
}

func checkURL(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return "is empty"
	}
	for _, p := range []string{"REPLACE", "CHANGE_ME", "<", ">", "{{", "}}"} {
		if strings.Contains(raw, p) {
			return fmt.Sprintf("contains the unresolved placeholder %q", p)
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "cannot be parsed: " + err.Error()
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "must use http or https"
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return "has no host"
	}
	// RFC 2606 names are documentation placeholders, never real write routes.
	for _, reserved := range []string{"invalid", "example", "example.com", "example.org", "example.net"} {
		if host == reserved || strings.HasSuffix(host, "."+reserved) {
			return "uses the reserved placeholder domain " + reserved
		}
	}
	return ""
}

// Render validates d and returns the managed config.
func Render(d Destinations) ([]byte, error) {
	if err := d.Validate(); err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if err := configTemplate.Execute(&b, d); err != nil {
		return nil, fmt.Errorf("rendering %s: %w", ManagedConfigName, err)
	}
	return b.Bytes(), nil
}

// FindManagedConfig returns where the managed config lives on this host
// (without Root prefix), derived from Alloy's service environment file.
func FindManagedConfig(root string) (string, error) {
	h := &host{root: root}
	for _, env := range []string{envFileApt, envFileRPM} {
		data, err := os.ReadFile(h.path(env))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("reading %s: %w", env, err)
		}
		if cf, ok := envValue(data, "CONFIG_FILE"); ok && cf != "" {
			return path.Join(h.configDir(cf), ManagedConfigName), nil
		}
		break
	}
	return path.Join(defaultConfigDir, ManagedConfigName), nil
}

// host resolves host paths under a filesystem root and runs host commands.
type host struct {
	root string
	r    hostexec.Runner
}

func (h *host) path(p string) string {
	if h.root == "" {
		return filepath.FromSlash(p)
	}
	return filepath.Join(h.root, filepath.FromSlash(p))
}

// configDir is CONFIG_FILE itself when it is a directory, else its parent.
func (h *host) configDir(configFile string) string {
	if fi, err := os.Stat(h.path(configFile)); err == nil && fi.IsDir() {
		return configFile
	}
	return path.Dir(configFile)
}

// envValue returns the last KEY=value assignment in an env-style file
// (systemd EnvironmentFile, os-release), with surrounding quotes removed.
func envValue(data []byte, key string) (string, bool) {
	val, ok := "", false
	for _, line := range strings.Split(string(data), "\n") {
		k, v, found := strings.Cut(strings.TrimSpace(line), "=")
		if !found || strings.TrimSpace(k) != key {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		val, ok = v, true
	}
	return val, ok
}

// setEnvValue rewrites every KEY= line (or appends one), keeping everything else.
// The content is returned untouched when the value is already set.
func setEnvValue(data []byte, key, value string) []byte {
	if cur, ok := envValue(data, key); ok && cur == value {
		return data
	}
	line := fmt.Sprintf("%s=%q", key, value)
	lines := strings.Split(string(data), "\n")
	found := false
	for i, l := range lines {
		if k, _, ok := strings.Cut(strings.TrimSpace(l), "="); ok && strings.TrimSpace(k) == key {
			lines[i], found = line, true
		}
	}
	if found {
		return []byte(strings.Join(lines, "\n"))
	}
	s := string(data)
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return []byte(s + line + "\n")
}
