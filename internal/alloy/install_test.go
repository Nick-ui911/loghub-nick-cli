package alloy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Nick-ui911/loghub-nick-cli/internal/hostexec"
)

func TestMain(m *testing.M) {
	activeWait = func() {}
	os.Exit(m.Run())
}

// fakeHost is a temp-dir root plus a scripted runner that models the alloy
// package, `alloy fmt` and the systemd unit state.
type fakeHost struct {
	t       *testing.T
	root    string
	envPath string
	f       *hostexec.Fake
	out     bytes.Buffer

	unit, active, enabled bool
	failFmt               bool
	failStartWith         string          // restart leaves alloy dead while the managed config contains this
	failSystemctl         map[string]bool // systemctl verbs that exit 1
}

const sampleConfig = "// package sample\nprometheus.remote_write \"default\" {\n\tendpoint {\n\t\turl = \"http://localhost:9090/api/v1/write\"\n\t}\n}\n"

func newFakeHost(t *testing.T, osRelease string) *fakeHost {
	h := &fakeHost{t: t, root: t.TempDir(), envPath: envFileApt, failSystemctl: map[string]bool{}}
	h.write("/etc/os-release", osRelease)
	if pkg, _ := (&host{root: h.root}).packageFamily(); pkg == "rpm" {
		h.envPath = envFileRPM
	}
	h.f = &hostexec.Fake{Handlers: map[string]hostexec.Handler{
		"systemctl": h.systemctl,
		"curl":      hostexec.Out("-----BEGIN PGP PUBLIC KEY BLOCK-----\n"),
		"gpg": func(args []string) ([]byte, error) {
			return nil, os.WriteFile(args[len(args)-2], []byte("keyring"), 0o644)
		},
		"apt-get": h.pkg,
		"dnf":     h.pkg,
	}}
	return h
}

// existing makes Alloy already installed, enabled and running.
func (h *fakeHost) existing(env string, files map[string]string) *fakeHost {
	h.installAlloy()
	h.active, h.enabled = true, true
	if env != "" {
		h.write(h.envPath, env)
	}
	for p, c := range files {
		h.write(p, c)
	}
	return h
}

func (h *fakeHost) installAlloy() {
	h.unit = true
	h.f.Handlers["alloy"] = func(args []string) ([]byte, error) {
		if len(args) != 2 || args[0] != "fmt" {
			h.t.Errorf("unexpected alloy call %q", args)
		}
		if strings.HasPrefix(args[1], h.root) {
			h.t.Errorf("alloy fmt ran on %s, inside the host root", args[1])
		}
		if data, err := os.ReadFile(args[1]); err != nil || !bytes.HasPrefix(data, []byte(managedMarker)) {
			h.t.Errorf("alloy fmt temp file: %v", err)
		}
		if h.failFmt {
			return nil, &hostexec.ExitError{Cmd: "alloy fmt", Code: 1, Stderr: "expected }, got EOF"}
		}
		return nil, nil
	}
}

func (h *fakeHost) pkg(args []string) ([]byte, error) {
	if args[0] == "install" {
		h.installAlloy()
		h.write(h.envPath, "## Path:\nCONFIG_FILE=\"/etc/alloy/config.alloy\"\nCUSTOM_ARGS=\"\"\nRESTART_ON_UPGRADE=true\n")
		h.write("/etc/alloy/config.alloy", sampleConfig)
	}
	return nil, nil
}

func (h *fakeHost) systemctl(args []string) ([]byte, error) {
	exit := func(out string, code int) ([]byte, error) {
		return []byte(out), &hostexec.ExitError{Cmd: "systemctl " + strings.Join(args, " "), Code: code, Stderr: "fake failure"}
	}
	if h.failSystemctl[args[0]] {
		return exit("", 1)
	}
	switch args[0] {
	case "list-unit-files":
		if h.unit {
			return []byte("UNIT FILE STATE\nalloy.service disabled\n"), nil
		}
		return exit("0 unit files listed.\n", 1)
	case "is-active":
		if h.active {
			return []byte("active\n"), nil
		}
		return exit("inactive\n", 3)
	case "is-enabled":
		if h.enabled {
			return []byte("enabled\n"), nil
		}
		return exit("disabled\n", 1)
	case "enable":
		h.enabled = true
	case "disable":
		h.enabled = false
	case "stop":
		h.active = false
	case "restart":
		managed, _ := FindManagedConfig(h.root)
		data, _ := os.ReadFile(h.path(managed))
		h.active = h.failStartWith == "" || !bytes.Contains(data, []byte(h.failStartWith))
	case "daemon-reload":
	default:
		h.t.Errorf("unexpected systemctl %q", args)
	}
	return nil, nil
}

func (h *fakeHost) path(p string) string { return filepath.Join(h.root, filepath.FromSlash(p)) }

func (h *fakeHost) write(p, content string) { h.t.Helper(); mustWrite(h.t, h.root, p, content) }

func (h *fakeHost) read(p string) string {
	h.t.Helper()
	data, err := os.ReadFile(h.path(p))
	if err != nil {
		h.t.Fatal(err)
	}
	return string(data)
}

func (h *fakeHost) exists(p string) bool { _, err := os.Stat(h.path(p)); return err == nil }

func (h *fakeHost) install() (*Result, error) {
	return Install(context.Background(), Options{Runner: h.f, Root: h.root, Destinations: testDest, Out: &h.out})
}

// snapshot maps every file under root to its content.
func (h *fakeHost) snapshot() map[string]string {
	h.t.Helper()
	snap := map[string]string{}
	err := filepath.WalkDir(h.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		snap[strings.TrimPrefix(filepath.ToSlash(p), filepath.ToSlash(h.root))] = string(data)
		return err
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return snap
}

func (h *fakeHost) assertSnapshot(want map[string]string) {
	h.t.Helper()
	if got := h.snapshot(); fmt.Sprint(got) != fmt.Sprint(want) {
		h.t.Errorf("host files changed:\n got %q\nwant %q", got, want)
	}
}

var tmpArg = regexp.MustCompile(`\S*/loghub-[^\s/]*`)

// calls returns runner calls with the root shown as <root> and temp files as <tmp>.
func (h *fakeHost) calls() []string {
	var out []string
	for _, c := range h.f.Calls() {
		out = append(out, tmpArg.ReplaceAllString(strings.ReplaceAll(c, h.root, "<root>"), "<tmp>"))
	}
	return out
}

func assertCalls(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

var activation = []string{
	"alloy fmt <tmp>",
	"systemctl is-active alloy",
	"systemctl is-enabled alloy",
	"systemctl daemon-reload",
	"systemctl enable alloy",
	"systemctl restart alloy",
	"systemctl is-active alloy",
	"systemctl is-active alloy",
}

func TestFreshInstall(t *testing.T) {
	for _, tc := range []struct {
		name, osRelease, env string
		install              []string
	}{
		{"apt", "NAME=\"Ubuntu\"\nID=ubuntu\nID_LIKE=debian\n", envFileApt, []string{
			"systemctl list-unit-files alloy.service",
			"curl -fsSL https://apt.grafana.com/gpg.key",
			"gpg --batch --yes --dearmor -o <root>/etc/apt/keyrings/grafana.gpg <tmp>",
			"apt-get update",
			"apt-get install -y alloy",
		}},
		{"rpm", "NAME=\"Amazon Linux\"\nID=\"amzn\"\nID_LIKE=\"centos rhel fedora\"\n", envFileRPM, []string{
			"systemctl list-unit-files alloy.service",
			"dnf install -y alloy",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFakeHost(t, tc.osRelease)
			res, err := h.install()
			if err != nil {
				t.Fatal(err)
			}
			if *res != (Result{AlloyInstalled: true, Changed: true, ConfigPath: "/etc/alloy/loghub.alloy"}) {
				t.Errorf("result %+v", *res)
			}
			assertCalls(t, h.calls(), append(tc.install, activation...)...)
			want, _ := Render(testDest, Pipeline{})
			if got := h.read("/etc/alloy/loghub.alloy"); got != string(want) {
				t.Error("managed config differs from Render output")
			}
			if got := h.read(tc.env); got != "## Path:\nCONFIG_FILE=\"/etc/alloy/loghub.alloy\"\nCUSTOM_ARGS=\"\"\nRESTART_ON_UPGRADE=true\n" {
				t.Errorf("env file %q", got)
			}
			if got := h.read(dropInPath); !strings.Contains(got, "[Service]\nUser=root\n") {
				t.Errorf("drop-in %q", got)
			}
			if h.read("/etc/alloy/config.alloy") != sampleConfig {
				t.Error("package sample config was modified")
			}
			if tc.name == "apt" && h.read(aptList) != "deb [signed-by=/etc/apt/keyrings/grafana.gpg] https://apt.grafana.com stable main\n" {
				t.Errorf("apt list %q", h.read(aptList))
			}
			if tc.name == "rpm" && !strings.Contains(h.read(rpmRepo), "baseurl=https://rpm.grafana.com\n") {
				t.Errorf("rpm repo %q", h.read(rpmRepo))
			}
			if !h.active || !h.enabled {
				t.Error("service not active and enabled")
			}
			if p, err := FindManagedConfig(h.root); err != nil || p != "/etc/alloy/loghub.alloy" {
				t.Errorf("FindManagedConfig = %q %v", p, err)
			}
		})
	}
}

func TestRepeatInstallIsNoop(t *testing.T) {
	h := newFakeHost(t, "ID=debian\n")
	if _, err := h.install(); err != nil {
		t.Fatal(err)
	}
	before, n := h.snapshot(), len(h.f.Calls())
	res, err := h.install()
	if err != nil {
		t.Fatal(err)
	}
	if res.Changed || res.AlloyInstalled || res.ConfigPath != "/etc/alloy/loghub.alloy" {
		t.Errorf("result %+v", *res)
	}
	assertCalls(t, h.calls()[n:], "alloy fmt <tmp>", "systemctl is-active alloy", "systemctl is-enabled alloy")
	h.assertSnapshot(before)
}

func TestFileConfigSwitchesToDirectoryAndKeepsExistingPipeline(t *testing.T) {
	userConfig := "logging {\n\tlevel = \"info\"\n}\n\nloki.write \"default\" {\n\tendpoint {\n\t\turl = \"http://localhost:3100/loki/api/v1/push\"\n\t}\n}\n"
	env := "# Alloy options\nCONFIG_FILE=\"/etc/alloy/config.alloy\"\nCUSTOM_ARGS=\"--stability.level=generally-available\"\nRESTART_ON_UPGRADE=true\n"
	h := newFakeHost(t, "ID=ubuntu\n").existing(env, map[string]string{"/etc/alloy/config.alloy": userConfig})
	res, err := h.install()
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed || res.AlloyInstalled || res.ConfigPath != "/etc/alloy/loghub.alloy" {
		t.Errorf("result %+v", *res)
	}
	assertCalls(t, h.calls(), activation...)
	if got := h.read(envFileApt); got != strings.Replace(env, `"/etc/alloy/config.alloy"`, `"/etc/alloy"`, 1) {
		t.Errorf("env file %q", got)
	}
	if h.read("/etc/alloy/config.alloy") != userConfig {
		t.Error("existing config was modified")
	}
	if !strings.HasPrefix(h.read("/etc/alloy/loghub.alloy"), managedMarker) {
		t.Error("managed config not written")
	}
	// Second run sees CONFIG_FILE as the directory and changes nothing.
	n := len(h.f.Calls())
	if res, err := h.install(); err != nil || res.Changed {
		t.Fatalf("repeat: %+v %v", res, err)
	}
	assertCalls(t, h.calls()[n:], "alloy fmt <tmp>", "systemctl is-active alloy", "systemctl is-enabled alloy")
}

func TestRejectedDestinationsRunNothing(t *testing.T) {
	f := &hostexec.Fake{Handlers: map[string]hostexec.Handler{"systemctl": hostexec.Out("")}}
	root := t.TempDir()
	d := testDest
	d.LokiURL = "https://REPLACE_WITH_LOKI_HOST/loki/api/v1/push"
	for _, opts := range []Options{
		{Runner: f, Root: root, Destinations: d},
		{Runner: f, Root: "/", Euid: 1000, Destinations: d}, // destinations are checked before root
		{Runner: f, Root: root, Destinations: d, DryRun: true},
	} {
		if _, err := Install(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "--loki-url") {
			t.Errorf("got %v", err)
		}
	}
	if len(f.Calls()) != 0 {
		t.Errorf("runner was called: %q", f.Calls())
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Errorf("files written under root: %v", entries)
	}
}

func TestNonRootIsRejected(t *testing.T) {
	f := &hostexec.Fake{}
	_, err := Install(context.Background(), Options{Runner: f, Root: "/", Euid: 1000, Destinations: testDest})
	if err == nil || !strings.Contains(err.Error(), "sudo") {
		t.Fatalf("got %v", err)
	}
	if len(f.Calls()) != 0 {
		t.Errorf("runner was called: %q", f.Calls())
	}
}

func TestUnsupportedOS(t *testing.T) {
	h := newFakeHost(t, "ID=alpine\nVERSION_ID=3.20\n")
	before := h.snapshot()
	if _, err := h.install(); err == nil || !strings.Contains(err.Error(), `unsupported Linux distribution "alpine"`) {
		t.Fatalf("got %v", err)
	}
	assertCalls(t, h.calls())
	h.assertSnapshot(before)
}

func TestFmtFailureLeavesHostUntouched(t *testing.T) {
	h := newFakeHost(t, "ID=ubuntu\n").existing("CONFIG_FILE=\"/etc/alloy/config.alloy\"\n", map[string]string{"/etc/alloy/config.alloy": sampleConfig})
	h.failFmt = true
	before := h.snapshot()
	_, err := h.install()
	if err == nil || !strings.Contains(err.Error(), "alloy fmt") || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("got %v", err)
	}
	assertCalls(t, h.calls(), "alloy fmt <tmp>")
	h.assertSnapshot(before)
}

func TestFailedActivationRollsBack(t *testing.T) {
	t.Run("no previous loghub config, service was running", func(t *testing.T) {
		h := newFakeHost(t, "ID=ubuntu\n").existing("CONFIG_FILE=\"/etc/alloy/config.alloy\"\n", map[string]string{"/etc/alloy/config.alloy": sampleConfig})
		h.failStartWith = testDest.LokiURL
		before := h.snapshot()
		_, err := h.install()
		if err == nil || !strings.Contains(err.Error(), "did not stay active") || !strings.Contains(err.Error(), "rolled back") {
			t.Fatalf("got %v", err)
		}
		h.assertSnapshot(before) // managed config and drop-in removed, env file restored
		calls := h.calls()
		assertCalls(t, calls[len(calls)-3:], "systemctl daemon-reload", "systemctl enable alloy", "systemctl restart alloy")
		if !h.active || !h.enabled {
			t.Error("service not restored to active+enabled")
		}
	})
	t.Run("previous loghub config, service was stopped", func(t *testing.T) {
		old := managedMarker + "\n// older loghub config\n"
		h := newFakeHost(t, "ID=rocky\n").existing("CONFIG_FILE=/etc/alloy\n", map[string]string{
			"/etc/alloy/loghub.alloy": old,
			dropInPath:                "[Service]\nUser=root\n",
		})
		h.active, h.enabled = false, false
		h.failStartWith = testDest.LokiURL
		before := h.snapshot()
		_, err := h.install()
		if err == nil || !strings.Contains(err.Error(), "rolled back") {
			t.Fatalf("got %v", err)
		}
		h.assertSnapshot(before)
		calls := h.calls()
		assertCalls(t, calls[len(calls)-3:], "systemctl daemon-reload", "systemctl disable alloy", "systemctl stop alloy")
		if h.active || h.enabled {
			t.Error("service not restored to inactive+disabled")
		}
	})
}

func TestRollbackFailureReportsBothErrors(t *testing.T) {
	h := newFakeHost(t, "ID=ubuntu\n").existing("CONFIG_FILE=/etc/alloy\n", map[string]string{"/etc/alloy/config.alloy": sampleConfig})
	h.active = false
	h.failStartWith = testDest.LokiURL
	h.failSystemctl["stop"] = true
	_, err := h.install()
	if err == nil {
		t.Fatal("expected error")
	}
	for _, want := range []string{"did not stay active", "ROLLBACK ALSO FAILED", "systemctl stop alloy"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
}

func TestWritePermissionErrorRollsBackPartialWrites(t *testing.T) {
	env := "CONFIG_FILE=\"/etc/alloy/config.alloy\"\n"
	h := newFakeHost(t, "ID=ubuntu\n").existing(env, map[string]string{"/etc/alloy/config.alloy": sampleConfig})
	writeFile = func(name string, data []byte, perm fs.FileMode) error {
		if strings.HasSuffix(filepath.ToSlash(name), envFileApt) {
			return &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
		}
		return writeFileAtomic(name, data, perm)
	}
	t.Cleanup(func() { writeFile = writeFileAtomic })
	before := h.snapshot()
	_, err := h.install()
	if err == nil || !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), "permission denied writing /etc/default/alloy") || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("got %v", err)
	}
	h.assertSnapshot(before) // loghub.alloy and drop-in were written, then removed
	assertCalls(t, h.calls(), "alloy fmt <tmp>", "systemctl is-active alloy", "systemctl is-enabled alloy")
}

func TestConflicts(t *testing.T) {
	const dirEnv = "CONFIG_FILE=\"/etc/alloy\"\n"
	for _, tc := range []struct {
		name  string
		env   string
		files map[string]string
		want  string
	}{
		{"other files would newly load", "CONFIG_FILE=\"/etc/alloy/config.alloy\"\n",
			map[string]string{"/etc/alloy/config.alloy": sampleConfig, "/etc/alloy/extra.alloy": sampleConfig},
			"/etc/alloy/extra.alloy would start loading"},
		{"existing OTLP receiver", dirEnv,
			map[string]string{"/etc/alloy/config.alloy": "otelcol.receiver.otlp \"default\" {\n\thttp { }\n}\n"},
			"already declares otelcol.receiver.otlp"},
		{"existing config uses OTLP port", dirEnv,
			map[string]string{"/etc/alloy/config.alloy": "otelcol.exporter.otlp \"x\" {\n\tclient {\n\t\tendpoint = \"localhost:4317\"\n\t}\n}\n"},
			"OTLP port 4317 or 4318"},
		{"loghub label outside managed file", dirEnv,
			map[string]string{"/etc/alloy/config.alloy": "loki.write \"loghub_old\" {\n}\n"},
			`component label "loghub_old"`},
		{"CUSTOM_ARGS references a config", "CONFIG_FILE=/etc/alloy\nCUSTOM_ARGS=\"--stability.level=public-preview /etc/alloy/other.alloy\"\n",
			map[string]string{"/etc/alloy/config.alloy": sampleConfig},
			"CUSTOM_ARGS"},
		{"env file missing on existing install", "", nil, "service env file /etc/default/alloy is missing"},
		{"env file without CONFIG_FILE", "CUSTOM_ARGS=\"\"\n", nil, "does not set CONFIG_FILE"},
		{"CONFIG_FILE does not exist", "CONFIG_FILE=/etc/alloy/gone.alloy\n", nil, "/etc/alloy/gone.alloy in /etc/default/alloy does not exist"},
		{"unmanaged loghub.alloy", dirEnv,
			map[string]string{"/etc/alloy/loghub.alloy": "// hand written\n"},
			"/etc/alloy/loghub.alloy exists but was not written by loghub"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFakeHost(t, "ID=ubuntu\n").existing(tc.env, tc.files)
			before := h.snapshot()
			_, err := h.install()
			if err == nil || !strings.Contains(err.Error(), "CONFIG CONFLICT") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want CONFIG CONFLICT with %q", err, tc.want)
			}
			assertCalls(t, h.calls())
			h.assertSnapshot(before)
		})
	}
}

func TestCommentedOutReceiverIsNotAConflict(t *testing.T) {
	h := newFakeHost(t, "ID=ubuntu\n").existing("CONFIG_FILE=/etc/alloy\n", map[string]string{
		"/etc/alloy/config.alloy": "// otelcol.receiver.otlp \"old\" { grpc { endpoint = \"0.0.0.0:4317\" } }\n" + sampleConfig,
	})
	if _, err := h.install(); err != nil {
		t.Fatal(err)
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	t.Run("fresh host", func(t *testing.T) {
		h := newFakeHost(t, "ID=ubuntu\n")
		before := h.snapshot()
		res, err := Install(context.Background(), Options{Runner: h.f, Root: h.root, Destinations: testDest, DryRun: true, Out: &h.out})
		if err != nil {
			t.Fatal(err)
		}
		if !res.Changed || res.AlloyInstalled || res.ConfigPath != "/etc/alloy/loghub.alloy" {
			t.Errorf("result %+v", *res)
		}
		assertCalls(t, h.calls(), "systemctl list-unit-files alloy.service")
		h.assertSnapshot(before)
		for _, want := range []string{"would install the alloy package from https://apt.grafana.com", "/etc/alloy/loghub.alloy: would create", "CONFIG_FILE in /etc/default/alloy: /etc/alloy/loghub.alloy"} {
			if !strings.Contains(h.out.String(), want) {
				t.Errorf("plan lacks %q:\n%s", want, h.out.String())
			}
		}
	})
	t.Run("existing host", func(t *testing.T) {
		h := newFakeHost(t, "ID=ubuntu\n").existing("CONFIG_FILE=\"/etc/alloy/config.alloy\"\n", map[string]string{"/etc/alloy/config.alloy": sampleConfig})
		before := h.snapshot()
		_, err := Install(context.Background(), Options{Runner: h.f, Root: h.root, Destinations: testDest, DryRun: true, Out: &h.out})
		if err != nil {
			t.Fatal(err)
		}
		assertCalls(t, h.calls(), "alloy fmt <tmp>")
		h.assertSnapshot(before)
		for _, want := range []string{"already installed", "/etc/default/alloy: would update", "CONFIG_FILE in /etc/default/alloy: /etc/alloy\n", "passed `alloy fmt`"} {
			if !strings.Contains(h.out.String(), want) {
				t.Errorf("plan lacks %q:\n%s", want, h.out.String())
			}
		}
	})
	t.Run("conflict", func(t *testing.T) {
		h := newFakeHost(t, "ID=ubuntu\n").existing("CONFIG_FILE=/etc/alloy\n", map[string]string{"/etc/alloy/config.alloy": "loki.write \"loghub\" {\n}\n"})
		before := h.snapshot()
		_, err := Install(context.Background(), Options{Runner: h.f, Root: h.root, Destinations: testDest, DryRun: true, Out: &h.out})
		if err == nil || !strings.Contains(err.Error(), "CONFIG CONFLICT") {
			t.Fatalf("got %v", err)
		}
		assertCalls(t, h.calls())
		h.assertSnapshot(before)
	})
}

func (h *fakeHost) installWith(mod func(*Options)) (*Result, error) {
	o := Options{Runner: h.f, Root: h.root, Destinations: testDest, Out: &h.out}
	mod(&o)
	return Install(context.Background(), o)
}

func TestListenDocker0(t *testing.T) {
	h := newFakeHost(t, "ID=ubuntu\n")
	ip := func(name string) (string, error) {
		if name != "docker0" {
			t.Errorf("resolved %q", name)
		}
		return "172.17.0.1", nil
	}
	if _, err := h.installWith(func(o *Options) { o.Pipeline.Listen, o.InterfaceIP = "docker0", ip }); err != nil {
		t.Fatal(err)
	}
	cfg := h.read("/etc/alloy/loghub.alloy")
	if !strings.Contains(cfg, `endpoint = "172.17.0.1:4317"`) || !strings.Contains(cfg, `= "172.17.0.1:4318"`) || strings.Contains(cfg, "0.0.0.0") {
		t.Errorf("receiver not bound to docker0:\n%s", cfg)
	}
	if got := h.read(dropInPath); !strings.Contains(got, "[Unit]\nAfter=docker.service\nWants=docker.service\n") || !strings.Contains(got, "[Service]\nUser=root\n") {
		t.Errorf("drop-in %q", got)
	}
	if !strings.Contains(h.out.String(), "OTLP receiver: 172.17.0.1:4317 (gRPC) and 172.17.0.1:4318 (HTTP) (interface docker0)") {
		t.Errorf("output:\n%s", h.out.String())
	}
}

func TestListenDocker0MissingFallsBack(t *testing.T) {
	h := newFakeHost(t, "ID=ubuntu\n")
	missing := func(string) (string, error) { return "", errors.New("route ip+net: no such network interface") }
	if _, err := h.installWith(func(o *Options) { o.Pipeline.Listen, o.InterfaceIP = "docker0", missing }); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.out.String(), "WARNING: cannot resolve the OTLP listen interface docker0 (route ip+net: no such network interface); the receiver listens on 0.0.0.0 instead") {
		t.Errorf("no warning:\n%s", h.out.String())
	}
	if !strings.Contains(h.read("/etc/alloy/loghub.alloy"), `= "0.0.0.0:4318"`) {
		t.Error("fallback is not 0.0.0.0")
	}
	if !strings.Contains(h.read(dropInPath), "After=docker.service") {
		t.Error("drop-in lacks the docker ordering")
	}
	// Once docker0 exists, the next deploy binds it.
	found := func(string) (string, error) { return "172.17.0.1", nil }
	if res, err := h.installWith(func(o *Options) { o.Pipeline.Listen, o.InterfaceIP = "docker0", found }); err != nil || !res.Changed {
		t.Fatalf("%+v %v", res, err)
	}
	if !strings.Contains(h.read("/etc/alloy/loghub.alloy"), `= "172.17.0.1:4318"`) {
		t.Error("second run did not bind docker0")
	}
}

func TestOptionsRepeatIsNoop(t *testing.T) {
	h := newFakeHost(t, "ID=ubuntu\n")
	set := func(o *Options) {
		o.Pipeline = testPipe
		o.Pipeline.Listen = "docker0"
		o.InterfaceIP = func(string) (string, error) { return "172.17.0.1", nil }
		o.TakeOver = true
	}
	if _, err := h.installWith(set); err != nil {
		t.Fatal(err)
	}
	before, n := h.snapshot(), len(h.f.Calls())
	res, err := h.installWith(set)
	if err != nil || res.Changed {
		t.Fatalf("%+v %v", res, err)
	}
	assertCalls(t, h.calls()[n:], "alloy fmt <tmp>", "systemctl is-active alloy", "systemctl is-enabled alloy")
	h.assertSnapshot(before)
}

const handReceiver = "logging {\n\tlevel = \"info\"\n}\n\notelcol.receiver.otlp \"default\" {\n\thttp {\n\t\tendpoint = \"172.17.0.1:4318\"\n\t}\n}\n"

func TestTakeOver(t *testing.T) {
	t.Run("file config with an OTLP receiver", func(t *testing.T) {
		h := newFakeHost(t, "ID=ubuntu\n").existing("CONFIG_FILE=\"/etc/alloy/config.alloy\"\n", map[string]string{
			"/etc/alloy/config.alloy": handReceiver,
			"/etc/alloy/extra.alloy":  sampleConfig, // would start loading with the directory
		})
		if _, err := h.install(); err == nil || !strings.Contains(err.Error(), "re-run with --take-over") {
			t.Fatalf("without --take-over: %v", err)
		}
		res, err := h.installWith(func(o *Options) { o.TakeOver = true })
		if err != nil || !res.Changed {
			t.Fatalf("%+v %v", res, err)
		}
		for _, f := range []string{"/etc/alloy/config.alloy", "/etc/alloy/extra.alloy"} {
			if h.exists(f) {
				t.Errorf("%s still loads", f)
			}
		}
		if h.read("/etc/alloy/config.alloy.loghub-disabled") != handReceiver || h.read("/etc/alloy/extra.alloy.loghub-disabled") != sampleConfig {
			t.Error("moved copies differ from the originals")
		}
		if h.read(envFileApt) != "CONFIG_FILE=\"/etc/alloy\"\n" {
			t.Errorf("env %q", h.read(envFileApt))
		}
		if !strings.Contains(h.out.String(), "Taking over: /etc/alloy/config.alloy moves to /etc/alloy/config.alloy.loghub-disabled; these blocks stop loading: logging, otelcol.receiver.otlp \"default\"") {
			t.Errorf("output:\n%s", h.out.String())
		}
		// The next deploy finds nothing to take over and changes nothing.
		n := len(h.f.Calls())
		if res, err := h.installWith(func(o *Options) { o.TakeOver = true }); err != nil || res.Changed {
			t.Fatalf("repeat: %+v %v", res, err)
		}
		assertCalls(t, h.calls()[n:], "alloy fmt <tmp>", "systemctl is-active alloy", "systemctl is-enabled alloy")
	})
	t.Run("unmanaged loghub.alloy", func(t *testing.T) {
		h := newFakeHost(t, "ID=ubuntu\n").existing("CONFIG_FILE=/etc/alloy\n", map[string]string{"/etc/alloy/loghub.alloy": "// hand written\n"})
		if _, err := h.installWith(func(o *Options) { o.TakeOver = true }); err != nil {
			t.Fatal(err)
		}
		if h.read("/etc/alloy/loghub.alloy.loghub-disabled") != "// hand written\n" || !strings.HasPrefix(h.read("/etc/alloy/loghub.alloy"), managedMarker) {
			t.Error("unmanaged loghub.alloy not moved aside and replaced")
		}
	})
	t.Run("failed activation restores the moved file", func(t *testing.T) {
		h := newFakeHost(t, "ID=ubuntu\n").existing("CONFIG_FILE=/etc/alloy\n", map[string]string{
			"/etc/alloy/config.alloy":                 handReceiver,
			"/etc/alloy/config.alloy.loghub-disabled": "// copy from an earlier take-over\n",
		})
		h.failStartWith = testDest.LokiURL
		before := h.snapshot()
		_, err := h.installWith(func(o *Options) { o.TakeOver = true })
		if err == nil || !strings.Contains(err.Error(), "rolled back") {
			t.Fatalf("got %v", err)
		}
		h.assertSnapshot(before) // config.alloy back, earlier copy kept, loghub.alloy gone
		if !h.active || !h.enabled {
			t.Error("service not restored")
		}
	})
	t.Run("service setup conflicts still stop it", func(t *testing.T) {
		h := newFakeHost(t, "ID=ubuntu\n").existing("CUSTOM_ARGS=\"\"\n", nil)
		before := h.snapshot()
		_, err := h.installWith(func(o *Options) { o.TakeOver = true })
		if err == nil || !strings.Contains(err.Error(), "does not set CONFIG_FILE") || strings.Contains(err.Error(), "--take-over") {
			t.Fatalf("got %v", err)
		}
		h.assertSnapshot(before)
	})
}

func TestDryRunShowsOptions(t *testing.T) {
	h := newFakeHost(t, "ID=ubuntu\n").existing("CONFIG_FILE=/etc/alloy\n", map[string]string{"/etc/alloy/config.alloy": handReceiver})
	before := h.snapshot()
	_, err := h.installWith(func(o *Options) {
		o.Pipeline = testPipe
		o.Pipeline.Listen = "docker0"
		o.Pipeline.EBLogs = true
		o.InterfaceIP = func(string) (string, error) { return "172.17.0.1", nil }
		o.TakeOver, o.DryRun = true, true
	})
	if err != nil {
		t.Fatal(err)
	}
	h.assertSnapshot(before)
	out := h.out.String()
	for _, want := range []string{
		"OTLP receiver: 172.17.0.1:4317 (gRPC) and 172.17.0.1:4318 (HTTP) (interface docker0)",
		"Tenant header: X-Scope-OrgID ** (2 characters, hidden) on Loki, Prometheus, Tempo and Pyroscope",
		"Labels added where missing: instance=<host name>, company=Walkover, env=test, product=MSG91, service_type=api",
		"Extra log file: /var/app/current/aws_inventory/logs/app.log (job=aws-inventory, log_type=app, namespace=/log/aws-inventory)",
		"Extra log file: /var/log/app/*.err (job=aws-inventory, log_type=error)",
		"Extra log file: /var/log/nginx/access.log (job=nginx, log_type=access, namespace=/log/nginx) [EB preset]",
		"Extra log file: /var/log/messages (job=messages, log_type=elastic-beanstalk-logs, namespace=/var/log) [EB preset]",
		"/etc/alloy/config.alloy: would remove (take-over; its copy is /etc/alloy/config.alloy.loghub-disabled)",
		"/etc/systemd/system/alloy.service.d/loghub.conf: would create",
		"Take over: /etc/alloy/config.alloy moves to",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("plan lacks %q", want)
		}
	}
	if strings.Contains(out, "OrgID 15") || strings.Contains(out, `"15"`) {
		t.Errorf("tenant printed:\n%s", out)
	}
}
