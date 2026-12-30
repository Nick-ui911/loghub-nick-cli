package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/Nick-ui911/loghub-nick-cli/internal/doctor"
	"github.com/Nick-ui911/loghub-nick-cli/internal/hostexec"
)

const (
	// ConfigEnv names the settings file. Unset, LogHub reads ./loghub.toml if it exists.
	ConfigEnv     = "LOGHUB_CONFIG"
	defaultConfig = "loghub.toml"
)

// fileConfig is loghub.toml. Each key stands for one environment variable.
// Top-level keys are the app's; [host] holds what `loghub install` uses.
type fileConfig struct {
	ServiceName              string   `toml:"service_name"`
	Environment              string   `toml:"environment"`
	OTLPEndpoint             string   `toml:"otlp_endpoint"`
	TraceFunctions           []string `toml:"trace_functions"`
	DisabledInstrumentations []string `toml:"disabled_instrumentations"`
	Disabled                 bool     `toml:"disabled"`
	Logs                     *bool    `toml:"logs"` // nil: not set, so the default (on) applies
	Python                   string   `toml:"python"`
	Host                     struct {
		LokiURL       string              `toml:"loki_url"`
		PrometheusURL string              `toml:"prometheus_url"`
		TempoURL      string              `toml:"tempo_url"`
		PyroscopeURL  string              `toml:"pyroscope_url"`
		TenantID      string              `toml:"tenant_id"`
		OTLPListen    string              `toml:"otlp_listen"`
		Labels        map[string]string   `toml:"labels"`
		LogFiles      []map[string]string `toml:"log_files"` // path, job, and any other labels
		TakeOver      bool                `toml:"take_over"`
		EBLogs        *bool               `toml:"eb_logs"`
	} `toml:"host"`
}

// withConfig returns environ plus the config file's settings as environment
// entries. A variable already set (and not empty) in environ wins over the file;
// it is never duplicated, because getenv and Python disagree on which copy counts.
//
// An unknown key under [host] is not an error here but is returned as hostErr,
// which only `loghub install` reports: app images built with an older loghub
// must keep starting when a newer one adds host settings.
func withConfig(environ []string) (env []string, hostErr error, err error) {
	path := doctor.Getenv(environ, ConfigEnv)
	named := path != ""
	if !named {
		path = defaultConfig
	}
	var c fileConfig
	md, err := toml.DecodeFile(path, &c)
	if !named && errors.Is(err, fs.ErrNotExist) {
		return environ, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("config %s: %w", path, err)
	}
	var unknown, unknownHost []string
	for _, k := range md.Undecoded() {
		if len(k) > 1 && k[0] == "host" {
			unknownHost = append(unknownHost, k.String())
		} else {
			unknown = append(unknown, k.String())
		}
	}
	if len(unknown) > 0 {
		return nil, nil, fmt.Errorf("config %s: unknown setting %s", path, strings.Join(unknown, ", "))
	}
	if len(unknownHost) > 0 {
		hostErr = fmt.Errorf("config %s: unknown setting %s (this loghub is older than the file; upgrade it)", path, strings.Join(unknownHost, ", "))
	}
	disabled, takeOver := "", ""
	if c.Disabled {
		disabled = "true"
	}
	if c.Host.TakeOver {
		takeOver = "true"
	}
	boolStr := func(b *bool) string {
		if b == nil {
			return ""
		}
		return strconv.FormatBool(*b)
	}
	var labels, files []string
	for _, k := range slices.Sorted(maps.Keys(c.Host.Labels)) {
		labels = append(labels, k+"="+c.Host.Labels[k])
	}
	for _, f := range c.Host.LogFiles {
		e := "path=" + f["path"] + ",job=" + f["job"]
		for _, k := range slices.Sorted(maps.Keys(f)) {
			if k != "path" && k != "job" {
				e += "," + k + "=" + f[k]
			}
		}
		files = append(files, e)
	}
	out := slices.Clip(environ) // append must not write into the caller's array
	for _, kv := range [][2]string{
		{"LOGHUB_SERVICE_NAME", c.ServiceName},
		{"LOGHUB_ENVIRONMENT", c.Environment},
		{"LOGHUB_OTLP_ENDPOINT", c.OTLPEndpoint},
		{"LOGHUB_TRACE_FUNCTIONS", strings.Join(c.TraceFunctions, ",")},
		{"OTEL_PYTHON_DISABLED_INSTRUMENTATIONS", strings.Join(c.DisabledInstrumentations, ",")},
		{"LOGHUB_DISABLED", disabled},
		{"LOGHUB_LOGS", boolStr(c.Logs)},
		{"LOGHUB_PYTHON", c.Python},
		{"LOGHUB_LOKI_URL", c.Host.LokiURL},
		{"LOGHUB_PROMETHEUS_URL", c.Host.PrometheusURL},
		{"LOGHUB_TEMPO_URL", c.Host.TempoURL},
		{"LOGHUB_PYROSCOPE_URL", c.Host.PyroscopeURL},
		{"LOGHUB_TENANT_ID", c.Host.TenantID},
		{"LOGHUB_OTLP_LISTEN", c.Host.OTLPListen},
		{"LOGHUB_LABELS", strings.Join(labels, ",")},
		{"LOGHUB_LOG_FILES", strings.Join(files, ";")},
		{"LOGHUB_TAKE_OVER", takeOver},
		{"LOGHUB_EB_LOGS", boolStr(c.Host.EBLogs)},
	} {
		if kv[1] != "" && doctor.Getenv(environ, kv[0]) == "" {
			out = append(out, kv[0]+"="+kv[1])
		}
	}
	return out, hostErr, nil
}

// ebGetConfig prints an Elastic Beanstalk environment's properties as JSON.
const ebGetConfig = "/opt/elasticbeanstalk/bin/get-config"

// withEBProperties adds the LOGHUB_* Elastic Beanstalk environment properties that
// environ does not set, so a deploy hook needs no code to pass them on. They rank
// between real variables and loghub.toml. Elsewhere it returns environ unchanged.
// onEB reports whether this is an Elastic Beanstalk host.
func withEBProperties(ctx context.Context, r hostexec.Runner, environ []string, stderr io.Writer) (env []string, onEB bool) {
	if r == nil {
		return environ, false
	}
	if _, err := r.LookPath(ebGetConfig); err != nil {
		return environ, false
	}
	out, err := r.Run(ctx, ebGetConfig, "environment")
	var props map[string]string
	if err == nil {
		err = json.Unmarshal(out, &props)
	}
	if err != nil {
		fmt.Fprintf(stderr, "loghub: ignoring Elastic Beanstalk environment properties: %v\n", err)
		return environ, true
	}
	env = slices.Clip(environ)
	for _, k := range slices.Sorted(maps.Keys(props)) {
		if strings.HasPrefix(k, "LOGHUB_") && props[k] != "" && doctor.Getenv(environ, k) == "" {
			env = append(env, k+"="+props[k])
		}
	}
	return env, true
}
