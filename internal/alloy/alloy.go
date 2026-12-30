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
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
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

var configTemplate = template.Must(template.New(ManagedConfigName).Option("missingkey=error").
	Funcs(template.FuncMap{"q": strconv.Quote}).Parse(templateText))

// Destinations are the four write routes rendered into the managed Alloy config.
type Destinations struct {
	LokiURL       string // Loki push API, e.g. https://loki.staging.test/loki/api/v1/push
	PrometheusURL string // Prometheus remote-write, e.g. https://prometheus.staging.test/api/v1/write
	TempoURL      string // Tempo OTLP/HTTP endpoint, e.g. https://tempo.staging.test:4318
	PyroscopeURL  string // Pyroscope base URL, e.g. https://pyroscope.staging.test
}

// Pipeline holds the install options besides the destinations.
type Pipeline struct {
	TenantID string   // sent as X-Scope-OrgID to all four destinations; empty sends none
	Listen   string   // OTLP receiver address: empty (0.0.0.0), an IP, or an interface such as docker0
	Labels   []string // name=value, added to metrics, logs, spans and profiles that lack the label
	LogFiles []string // path=/abs/file.log,job=name[,label=value...]: extra log files to tail
	EBLogs   bool     // also tail the Elastic Beanstalk log files (ebLogFiles)
}

// Options configures Install.
type Options struct {
	Runner       hostexec.Runner
	Root         string // filesystem prefix for every host path; "/" on a real host
	Destinations Destinations
	Pipeline     Pipeline
	TakeOver     bool                              // move conflicting existing configs aside instead of stopping
	DryRun       bool                              // render and validate, report the plan, change nothing
	Out          io.Writer                         // progress messages
	Euid         int                               // effective uid; root is required only when Root is "/"
	InterfaceIP  func(name string) (string, error) // resolves Pipeline.Listen interface names; nil uses InterfaceIPv4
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

type label struct{ Name, Value string }

// Replacement is Value for a relabel rule, where "$" starts a group reference.
func (l label) Replacement() string { return strings.ReplaceAll(l.Value, "$", "$$") }

type logFile struct {
	Path, Job string
	Labels    []label // log_type, namespace, ...; sorted by name
	Preset    bool    // from ebLogFiles
}

// ebLogFiles are the Elastic Beanstalk host's own logs. They are written into the
// config whether or not they exist yet: local.file_match picks a file up once it
// appears. A LogFiles entry with the same path replaces the preset one.
var ebLogFiles = []logFile{
	{Path: "/var/log/nginx/access.log", Job: "nginx", Labels: []label{{"log_type", "access"}, {"namespace", "/log/nginx"}}},
	{Path: "/var/log/nginx/error.log", Job: "nginx", Labels: []label{{"log_type", "error"}, {"namespace", "/log/nginx"}}},
	{Path: "/var/log/web.stdout.log", Job: "celery", Labels: []label{{"log_type", "elastic-beanstalk-logs"}, {"namespace", "/var/log/web"}}},
	{Path: "/var/log/eb-engine.log", Job: "eb-engine", Labels: []label{{"log_type", "elastic-beanstalk-logs"}, {"namespace", "/var/log"}}},
	{Path: "/var/log/messages", Job: "messages", Labels: []label{{"log_type", "elastic-beanstalk-logs"}, {"namespace", "/var/log"}}},
}

var (
	labelNameRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	ifaceNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$`)
)

// loghub sets these labels itself: instance is the host name, and app metrics keep
// their own instance as service_instance_id.
var reservedLabels = map[string]bool{"instance": true, "service_instance_id": true}

func hasControl(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0
}

// Validate checks the options; Listen may still be an interface name.
func (p Pipeline) Validate() error {
	_, _, err := p.parse()
	return err
}

// parse validates p and returns its labels (sorted by name) and log files.
func (p Pipeline) parse() ([]label, []logFile, error) {
	var bad []string
	if t := p.TenantID; t != "" && (len(t) > 150 || strings.ContainsAny(t, " ,") || hasControl(t)) {
		bad = append(bad, "tenant (--tenant-id / LOGHUB_TENANT_ID) must be at most 150 characters without spaces, commas or control characters")
	}
	if l := p.Listen; l != "" && net.ParseIP(l) == nil && !ifaceNameRe.MatchString(l) {
		bad = append(bad, fmt.Sprintf("OTLP listen address (--otlp-listen / LOGHUB_OTLP_LISTEN) %q is neither an IP address nor an interface name such as docker0", l))
	}
	var labels []label
	seen := map[string]bool{}
	for _, raw := range p.Labels {
		name, value, ok := strings.Cut(raw, "=")
		switch {
		case !ok || value == "":
			bad = append(bad, fmt.Sprintf("label (--label / LOGHUB_LABELS) %q is not name=value", raw))
		case !labelNameRe.MatchString(name) || strings.HasPrefix(name, "__"):
			bad = append(bad, fmt.Sprintf("label name %q must match [a-zA-Z_][a-zA-Z0-9_]* and not start with __", name))
		case reservedLabels[name]:
			bad = append(bad, fmt.Sprintf("label %q is set by loghub (instance is the host name)", name))
		case seen[name]:
			bad = append(bad, fmt.Sprintf("label %q is given twice", name))
		case hasControl(value) || strings.Contains(value, ","):
			bad = append(bad, fmt.Sprintf("label %q value contains a comma or control characters", name))
		default:
			seen[name] = true
			labels = append(labels, label{name, value})
		}
	}
	sort.Slice(labels, func(i, j int) bool { return labels[i].Name < labels[j].Name })
	var files []logFile
	paths := map[string]bool{}
	for _, raw := range p.LogFiles {
		var f logFile
		problem := ""
		names := map[string]bool{}
		for _, part := range strings.Split(raw, ",") {
			k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
			switch {
			case k == "path":
				f.Path = v
			case k == "job":
				f.Job = v
			case !labelNameRe.MatchString(k) || strings.HasPrefix(k, "__") || reservedLabels[k] || names[k] || v == "":
				problem = fmt.Sprintf("has the bad field %q: use path, job and other name=value labels, each once", part)
			default:
				names[k] = true
				f.Labels = append(f.Labels, label{k, v})
			}
		}
		sort.Slice(f.Labels, func(i, j int) bool { return f.Labels[i].Name < f.Labels[j].Name })
		switch {
		case problem != "":
		case !path.IsAbs(f.Path):
			problem = "needs path=/absolute/file.log"
		case f.Job == "":
			problem = "needs job=name"
		case paths[f.Path]:
			problem = "is given twice"
		case hasControl(raw):
			problem = "contains control characters"
		}
		if problem != "" {
			bad = append(bad, fmt.Sprintf("log file (--log-file / LOGHUB_LOG_FILES) %q %s", raw, problem))
			continue
		}
		paths[f.Path] = true
		files = append(files, f)
	}
	for _, f := range ebLogFiles {
		if p.EBLogs && !paths[f.Path] {
			f.Preset = true
			files = append(files, f)
		}
	}
	if len(bad) > 0 {
		return nil, nil, fmt.Errorf("invalid loghub install options, nothing was changed:\n  %s", strings.Join(bad, "\n  "))
	}
	return labels, files, nil
}

// Render validates d and p and returns the managed config. p.Listen must be
// empty or an IP address here: Install resolves interface names first.
func Render(d Destinations, p Pipeline) ([]byte, error) {
	if err := d.Validate(); err != nil {
		return nil, err
	}
	labels, files, err := p.parse()
	if err != nil {
		return nil, err
	}
	host := p.Listen
	if host == "" {
		host = "0.0.0.0"
	}
	if net.ParseIP(host) == nil {
		return nil, fmt.Errorf("OTLP listen address %q is not an IP address; resolve the interface first", p.Listen)
	}
	data := struct {
		Destinations
		Tenant     string
		GRPC, HTTP string
		Labels     []label
		LogFiles   []logFile
	}{d, p.TenantID, net.JoinHostPort(host, "4317"), net.JoinHostPort(host, "4318"), labels, files}
	var b bytes.Buffer
	if err := configTemplate.Execute(&b, data); err != nil {
		return nil, fmt.Errorf("rendering %s: %w", ManagedConfigName, err)
	}
	return b.Bytes(), nil
}

// InterfaceIPv4 returns the first IPv4 address of a network interface, e.g. docker0.
func InterfaceIPv4(name string) (string, error) {
	ifc, err := net.InterfaceByName(name)
	if err != nil {
		return "", err
	}
	addrs, err := ifc.Addrs()
	if err != nil {
		return "", err
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
			return n.IP.String(), nil
		}
	}
	return "", fmt.Errorf("interface %s has no IPv4 address", name)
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
