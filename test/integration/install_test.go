package integration

import (
	"path/filepath"
	"strings"
	"testing"
)

// hostTools are shadowed by fakes in install tests so the real host is never
// changed. Add names here if the Alloy installer starts calling another tool.
var hostTools = []string{"systemctl", "alloy", "apt-get", "dnf", "yum", "curl", "gpg"}

// Fixture destinations: .test is reserved (RFC 2606) and is not a placeholder.
const (
	lokiURL       = "https://loki.loghub.test/loki/api/v1/push"
	prometheusURL = "https://prometheus.loghub.test/api/v1/write"
	tempoURL      = "https://tempo.loghub.test:4318"
	pyroscopeURL  = "https://pyroscope.loghub.test"
)

const existingAlloyConfig = `// customer-owned config; loghub must not touch it
logging {
  level = "info"
}
`

// As shipped by the Alloy deb package.
const debianAlloyEnv = `## Path:
## Description: Grafana Alloy settings
## Type:        string
## Default:     ""
## ServiceRestart: alloy
#
# Command line options for Alloy.
#
# The configuration file holding the Alloy config.
CONFIG_FILE="/etc/alloy/config.alloy"

# User-defined arguments to pass to the run command.
CUSTOM_ARGS=""

# Restart on system upgrade. Defaults to true.
RESTART_ON_UPGRADE=true
`

var (
	managedConfig = filepath.Join("etc", "alloy", "loghub.alloy")
	dropIn        = filepath.Join("etc", "systemd", "system", "alloy.service.d", "loghub.conf")
)

// alloyHost is a Debian --root tree with Alloy already installed and running.
func alloyHost(t *testing.T) (root string, f *fakes) {
	t.Helper()
	root = t.TempDir()
	writeFile(t, filepath.Join(root, "etc", "os-release"), "PRETTY_NAME=\"Debian GNU/Linux 12 (bookworm)\"\nID=debian\nVERSION_ID=\"12\"\n")
	writeFile(t, filepath.Join(root, "etc", "default", "alloy"), debianAlloyEnv)
	writeFile(t, filepath.Join(root, "etc", "alloy", "config.alloy"), existingAlloyConfig)

	f = newFakes(t, hostTools...)
	f.set(t, "systemctl.is-active.out", "active\n")
	f.set(t, "systemctl.is-enabled.out", "enabled\n")
	f.set(t, "alloy.--version.out", "alloy, version v1.5.1 (branch: HEAD, revision: fake)\n")
	// Like the real `alloy fmt FILE`: print the (already formatted) file.
	f.set(t, "alloy.fmt.sh", `eval "f=\${$#}"; [ -f "$f" ] && show "$f"`+"\n")
	return root, f
}

func installArgs(root string, urls ...string) []string {
	args := []string{"install", "--root", root}
	for i, flag := range []string{"--loki-url", "--prometheus-url", "--tempo-url", "--pyroscope-url"} {
		args = append(args, flag, urls[i])
	}
	return args
}

var fixtureURLs = []string{lokiURL, prometheusURL, tempoURL, pyroscopeURL}

func assertManagedConfig(t *testing.T, root string, urls ...string) {
	t.Helper()
	cfg := readFile(t, filepath.Join(root, managedConfig))
	for _, u := range urls {
		if !strings.Contains(cfg, u) {
			t.Errorf("%s does not contain %s:\n%s", managedConfig, u, cfg)
		}
	}
}

func TestInstallRejectsPlaceholders(t *testing.T) {
	good := func(i int, bad string) []string {
		u := append([]string(nil), fixtureURLs...)
		u[i] = bad
		return u
	}
	cases := map[string]struct {
		urls []string
		env  []string
	}{
		"empty loki":           {urls: good(0, "")},
		"REPLACE placeholder":  {urls: good(0, "https://REPLACE_ME/loki/api/v1/push")},
		"CHANGE_ME":            {urls: good(1, "https://CHANGE_ME.loghub.test/api/v1/write")},
		"angle brackets":       {urls: good(2, "https://<tempo-host>:4318")},
		"template braces":      {urls: good(3, "https://{{ pyroscope_host }}")},
		".invalid TLD":         {urls: good(0, "https://loki.invalid/loki/api/v1/push")},
		"example.com":          {urls: good(1, "https://prometheus.example.com/api/v1/write")},
		"placeholder from env": {env: []string{"LOGHUB_LOKI_URL=" + lokiURL, "LOGHUB_PROMETHEUS_URL=" + prometheusURL, "LOGHUB_TEMPO_URL=https://tempo.example.com:4318", "LOGHUB_PYROSCOPE_URL=" + pyroscopeURL}},
		"nothing configured":   {},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			root, f := alloyHost(t)
			before := snapshot(t, root)
			args := []string{"install", "--root", root}
			if tc.urls != nil {
				args = installArgs(root, tc.urls...)
			}
			r := runLoghub(t, baseEnv(f.path(), tc.env...), args...)
			if r.code == 0 {
				t.Errorf("exit code 0, want failure")
			}
			if !strings.Contains(r.stderr, "Error:") {
				t.Errorf("stderr lacks %q", "Error:")
			}
			if c := f.calls(t); len(c) != 0 {
				t.Errorf("host commands ran before destinations were validated: %q", c)
			}
			assertSameTree(t, before, snapshot(t, root))
		})
	}
}

func TestInstallExistingAlloyIsIdempotent(t *testing.T) {
	root, f := alloyHost(t)

	r := runLoghub(t, baseEnv(f.path()), installArgs(root, fixtureURLs...)...)
	assertCode(t, r, 0)
	assertManagedConfig(t, root, fixtureURLs...)
	readFile(t, filepath.Join(root, dropIn))
	if got := readFile(t, filepath.Join(root, "etc", "alloy", "config.alloy")); got != existingAlloyConfig {
		t.Errorf("existing config.alloy was modified:\n%s", got)
	}
	calls := f.calls(t)
	if len(callsMatching(calls, "alloy", "fmt")) == 0 {
		t.Errorf("config was not validated with `alloy fmt`; calls: %q", calls)
	}
	if len(callsMatching(calls, "systemctl", "restart")) == 0 {
		t.Errorf("alloy was not restarted; calls: %q", calls)
	}
	for _, pm := range []string{"apt-get", "dnf", "yum", "curl", "gpg"} {
		if c := callsMatching(calls, pm); len(c) != 0 {
			t.Errorf("Alloy is already installed but %s ran: %q", pm, c)
		}
	}

	t.Run("second run is a no-op", func(t *testing.T) {
		before := snapshot(t, root)
		f.resetCalls(t)
		r := runLoghub(t, baseEnv(f.path()), installArgs(root, fixtureURLs...)...)
		assertCode(t, r, 0)
		assertSameTree(t, before, snapshot(t, root))
		calls := f.calls(t)
		for _, verb := range []string{"restart", "reload", "daemon-reload"} {
			if c := callsMatching(calls, "systemctl", verb); len(c) != 0 {
				t.Errorf("unchanged config but ran %q", c)
			}
		}
	})
}

func TestInstallDestinationsFromEnv(t *testing.T) {
	root, f := alloyHost(t)
	env := baseEnv(f.path(),
		"LOGHUB_LOKI_URL="+lokiURL, "LOGHUB_PROMETHEUS_URL="+prometheusURL,
		"LOGHUB_TEMPO_URL="+tempoURL, "LOGHUB_PYROSCOPE_URL="+pyroscopeURL)
	assertCode(t, runLoghub(t, env, "install", "--root", root), 0)
	assertManagedConfig(t, root, fixtureURLs...)
}

func TestInstallDryRunChangesNothing(t *testing.T) {
	root, f := alloyHost(t)
	before := snapshot(t, root)
	r := runLoghub(t, baseEnv(f.path()), append(installArgs(root, fixtureURLs...), "--dry-run")...)
	assertCode(t, r, 0)
	assertSameTree(t, before, snapshot(t, root))
	calls := f.calls(t)
	for _, verb := range []string{"restart", "enable", "daemon-reload", "start", "stop"} {
		if c := callsMatching(calls, "systemctl", verb); len(c) != 0 {
			t.Errorf("--dry-run ran %q", c)
		}
	}
}

func TestInstallRollsBackFailedRestart(t *testing.T) {
	t.Run("first install", func(t *testing.T) {
		root, f := alloyHost(t)
		f.set(t, "systemctl.restart.exit", "1")
		before := snapshot(t, root)
		r := runLoghub(t, baseEnv(f.path()), installArgs(root, fixtureURLs...)...)
		assertCode(t, r, 1)
		if !strings.Contains(r.stderr, "Error:") {
			t.Errorf("stderr lacks %q", "Error:")
		}
		if len(callsMatching(f.calls(t), "systemctl", "restart")) == 0 {
			t.Errorf("restart was never attempted")
		}
		assertSameTree(t, before, snapshot(t, root))
	})

	t.Run("config change", func(t *testing.T) {
		root, f := alloyHost(t)
		assertCode(t, runLoghub(t, baseEnv(f.path()), installArgs(root, fixtureURLs...)...), 0)
		before := snapshot(t, root)

		f.set(t, "systemctl.restart.exit", "1")
		f.resetCalls(t)
		newLoki := "https://loki2.loghub.test/loki/api/v1/push"
		r := runLoghub(t, baseEnv(f.path()), installArgs(root, newLoki, prometheusURL, tempoURL, pyroscopeURL)...)
		assertCode(t, r, 1)
		if len(callsMatching(f.calls(t), "systemctl", "restart")) == 0 {
			t.Errorf("restart was never attempted")
		}
		assertSameTree(t, before, snapshot(t, root))
	})
}
