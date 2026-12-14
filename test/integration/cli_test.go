package integration

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

func TestVersion(t *testing.T) {
	r := runLoghub(t, baseEnv(t.TempDir()), "version")
	assertCode(t, r, 0)
	want := fmt.Sprintf("loghub %s (%s/%s)", testVersion, runtime.GOOS, runtime.GOARCH)
	if got := strings.TrimSpace(r.stdout); got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
}

func TestHelpListsCommands(t *testing.T) {
	r := runLoghub(t, baseEnv(t.TempDir()), "--help")
	assertCode(t, r, 0)
	for _, c := range []string{"version", "install", "run", "doctor"} {
		t.Run(c, func(t *testing.T) {
			if !strings.Contains(r.stdout, c) {
				t.Errorf("--help output does not mention %q", c)
			}
		})
	}
}

func TestUsageErrorsExit2(t *testing.T) {
	for name, args := range map[string][]string{
		"unknown command":           {"nope"},
		"version takes no args":     {"version", "extra"},
		"unknown install flag":      {"install", "--no-such-flag"},
		"run python without cmd":    {"run", "python"},
		"run python without --":     {"run", "python", "true"},
		"run python empty after --": {"run", "python", "--"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakes(t) // empty PATH dir: a usage error must not need any host tool
			r := runLoghub(t, baseEnv(f.bin), args...)
			assertCode(t, r, 2)
			if !strings.Contains(r.stderr, "Error:") {
				t.Errorf("stderr lacks %q", "Error:")
			}
			if c := f.calls(t); len(c) != 0 {
				t.Errorf("host tools ran: %q", c)
			}
		})
	}
}

func TestDoctorFailsWhenThingsAreMissing(t *testing.T) {
	empty := t.TempDir() // PATH with nothing: no alloy, systemctl, python3, opentelemetry-instrument
	t.Run("host", func(t *testing.T) {
		assertFailed(t, runLoghub(t, baseEnv(empty), "doctor", "--root", t.TempDir()))
	})
	t.Run("python", func(t *testing.T) {
		assertFailed(t, runLoghub(t, baseEnv(empty), "doctor", "python"))
	})
}

func TestInstallPythonFailsWithoutPython(t *testing.T) {
	assertFailed(t, runLoghub(t, baseEnv(t.TempDir()), "install", "python"))
}
