package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/Nick-ui911/loghub-nick-cli/internal/doctor"
)

const (
	// ConfigEnv names the settings file. Unset, LogHub reads ./loghub.toml if it exists.
	ConfigEnv     = "LOGHUB_CONFIG"
	defaultConfig = "loghub.toml"
)

// fileConfig is loghub.toml. Each key stands for one environment variable.
type fileConfig struct {
	ServiceName              string   `toml:"service_name"`
	Environment              string   `toml:"environment"`
	OTLPEndpoint             string   `toml:"otlp_endpoint"`
	TraceFunctions           []string `toml:"trace_functions"`
	DisabledInstrumentations []string `toml:"disabled_instrumentations"`
	Disabled                 bool     `toml:"disabled"`
	Python                   string   `toml:"python"`
	LokiURL                  string   `toml:"loki_url"`
	PrometheusURL            string   `toml:"prometheus_url"`
	TempoURL                 string   `toml:"tempo_url"`
	PyroscopeURL             string   `toml:"pyroscope_url"`
}

// withConfig returns environ plus the config file's settings as environment
// entries. A variable already set (and not empty) in environ wins over the file;
// it is never duplicated, because getenv and Python disagree on which copy counts.
func withConfig(environ []string) ([]string, error) {
	path := doctor.Getenv(environ, ConfigEnv)
	named := path != ""
	if !named {
		path = defaultConfig
	}
	var c fileConfig
	md, err := toml.DecodeFile(path, &c)
	if !named && errors.Is(err, fs.ErrNotExist) {
		return environ, nil
	}
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	if u := md.Undecoded(); len(u) > 0 {
		keys := make([]string, len(u))
		for i, k := range u {
			keys[i] = k.String()
		}
		return nil, fmt.Errorf("config %s: unknown setting %s", path, strings.Join(keys, ", "))
	}
	disabled := ""
	if c.Disabled {
		disabled = "true"
	}
	out := slices.Clip(environ) // append must not write into the caller's array
	for _, kv := range [][2]string{
		{"LOGHUB_SERVICE_NAME", c.ServiceName},
		{"LOGHUB_ENVIRONMENT", c.Environment},
		{"LOGHUB_OTLP_ENDPOINT", c.OTLPEndpoint},
		{"LOGHUB_TRACE_FUNCTIONS", strings.Join(c.TraceFunctions, ",")},
		{"OTEL_PYTHON_DISABLED_INSTRUMENTATIONS", strings.Join(c.DisabledInstrumentations, ",")},
		{"LOGHUB_DISABLED", disabled},
		{"LOGHUB_PYTHON", c.Python},
		{"LOGHUB_LOKI_URL", c.LokiURL},
		{"LOGHUB_PROMETHEUS_URL", c.PrometheusURL},
		{"LOGHUB_TEMPO_URL", c.TempoURL},
		{"LOGHUB_PYROSCOPE_URL", c.PyroscopeURL},
	} {
		if kv[1] != "" && doctor.Getenv(environ, kv[0]) == "" {
			out = append(out, kv[0]+"="+kv[1])
		}
	}
	return out, nil
}
