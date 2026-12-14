// Package alloy installs or reuses Grafana Alloy on a Linux host and applies the
// LogHub-managed pipeline config. Owned by the Alloy workstream.
package alloy

import (
	"context"
	"errors"
	"io"

	"example.com/loghub-cli/internal/hostexec"
)

// ManagedConfigName is the file loghub owns inside Alloy's config directory.
const ManagedConfigName = "loghub.alloy"

// Destinations are the four write routes rendered into the managed Alloy config.
type Destinations struct {
	LokiURL       string // Loki push API, e.g. https://loki.example/loki/api/v1/push
	PrometheusURL string // Prometheus remote-write, e.g. https://prom.example/api/v1/write
	TempoURL      string // Tempo OTLP/HTTP endpoint, e.g. https://tempo.example:4318
	PyroscopeURL  string // Pyroscope base URL, e.g. https://pyroscope.example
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

// Install detects or installs Alloy, renders and validates the managed config,
// applies it idempotently and rolls back on failed activation.
func Install(ctx context.Context, opts Options) (*Result, error) {
	return nil, errors.New("alloy.Install: not implemented")
}

// Validate rejects missing, placeholder or non-http(s) destinations.
func (d Destinations) Validate() error { return errors.New("not implemented") }

// Render validates d and returns the managed config.
func Render(d Destinations) ([]byte, error) { return nil, errors.New("not implemented") }

// FindManagedConfig returns where the managed config lives on this host
// (without Root prefix), derived from Alloy's service environment file.
func FindManagedConfig(root string) (string, error) { return "", errors.New("not implemented") }
