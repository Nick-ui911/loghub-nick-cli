package alloy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	envFileApt = "/etc/default/alloy"
	envFileRPM = "/etc/sysconfig/alloy"
	dropInPath = "/etc/systemd/system/alloy.service.d/loghub.conf"

	// The packaged unit runs as the unprivileged "alloy" user. pyroscope.ebpf must
	// load eBPF programs (root only) and the docker pipelines read
	// /var/run/docker.sock, so loghub runs the service as root.
	dropInContent = "# Managed by loghub: pyroscope.ebpf needs root to load eBPF programs, and the\n" +
		"# docker log/profile pipelines read /var/run/docker.sock.\n" +
		"[Service]\nUser=root\nRestart=always\nRestartSec=5\n"

	// Added when the OTLP receiver binds docker0, which Docker creates when it starts.
	dropInDocker = "\n# The OTLP receiver binds docker0, which exists only once Docker has started.\n" +
		"[Unit]\nAfter=docker.service\nWants=docker.service\n"

	// --take-over moves a conflicting config here; Alloy only loads *.alloy files.
	disabledSuffix = ".loghub-disabled"

	aptKeyURL   = "https://apt.grafana.com/gpg.key"
	aptKeyring  = "/etc/apt/keyrings/grafana.gpg"
	aptList     = "/etc/apt/sources.list.d/grafana.list"
	aptListLine = "deb [signed-by=" + aptKeyring + "] https://apt.grafana.com stable main\n"
	rpmRepo     = "/etc/yum.repos.d/grafana.repo"
	rpmRepoText = "[grafana]\nname=grafana\nbaseurl=https://rpm.grafana.com\nrepo_gpgcheck=1\nenabled=1\n" +
		"gpgcheck=1\ngpgkey=https://rpm.grafana.com/gpg.key\nsslverify=1\nsslcacert=/etc/pki/tls/certs/ca-bundle.crt\n"
)

// Test hooks.
var (
	writeFile  = writeFileAtomic
	activeWait = func() { time.Sleep(2 * time.Second) }
)

// target is where the managed config goes and what CONFIG_FILE must say.
type target struct {
	envPath    string
	envOld     []byte
	managed    string // host path of the managed config
	configFile string // desired CONFIG_FILE
	dropIn     []byte
	conflicts  []setupConflict
	disabled   []change // --take-over: copies to *.loghub-disabled and removals, in that order
}

// setupConflict is one reason the existing setup cannot be reused. file names the
// existing config that --take-over may move aside; empty means it cannot.
type setupConflict struct{ msg, file string }

// change is one host file Install wants to hold exactly data, or to remove.
type change struct {
	path   string
	data   []byte
	remove bool
}

// Install detects or installs Alloy, renders and validates the managed config,
// applies it idempotently and rolls back on failed activation.
func Install(ctx context.Context, opts Options) (*Result, error) {
	// Validate before anything else happens.
	if err := opts.Destinations.Validate(); err != nil {
		return nil, err
	}
	if err := opts.Pipeline.Validate(); err != nil {
		return nil, err
	}
	out := opts.Out
	if out == nil {
		out = io.Discard
	}
	p, listenFrom := opts.Pipeline, ""
	if p.Listen != "" && net.ParseIP(p.Listen) == nil {
		lookup := opts.InterfaceIP
		if lookup == nil {
			lookup = InterfaceIPv4
		}
		ip, err := lookup(p.Listen)
		if err != nil {
			fmt.Fprintf(out, "WARNING: cannot resolve the OTLP listen interface %s (%v); the receiver listens on 0.0.0.0 instead. Start it (for docker0: start Docker) and re-run loghub install.\n", p.Listen, err)
			ip = "0.0.0.0"
		} else {
			listenFrom = " (interface " + p.Listen + ")"
		}
		p.Listen = ip
	}
	cfg, err := Render(opts.Destinations, p)
	if err != nil {
		return nil, err
	}
	if opts.Root == "" {
		opts.Root = "/"
	}
	if opts.Root == "/" && opts.Euid != 0 {
		return nil, errors.New("loghub install changes system packages, /etc and the alloy service: re-run it as root, e.g. `sudo loghub install ...`")
	}
	dropIn := dropInContent
	if opts.Pipeline.Listen == "docker0" {
		dropIn += dropInDocker
	}
	h := &host{root: opts.Root, r: opts.Runner}
	run := func(name string, args ...string) ([]byte, error) { return h.r.Run(ctx, name, args...) }

	pkg, err := h.packageFamily()
	if err != nil {
		return nil, err
	}
	envPath := envFileApt
	if pkg == "rpm" {
		envPath = envFileRPM
	}
	installed := h.alloyInstalled(run)
	t, err := h.target(envPath, !installed, opts.TakeOver)
	if err != nil {
		return nil, err
	}
	t.dropIn = []byte(dropIn)
	if opts.DryRun {
		fmt.Fprintln(out, "Dry run: nothing will be changed.")
		describe(out, p, listenFrom, opts.TakeOver)
		return h.dryRun(out, run, pkg, installed, t, cfg)
	}
	describe(out, p, listenFrom, opts.TakeOver)
	if err := conflictErr(t); err != nil {
		return nil, err
	}

	res := &Result{}
	if !installed {
		if err := h.installPackage(out, run, pkg); err != nil {
			return nil, fmt.Errorf("installing Grafana Alloy: %w", err)
		}
		res.AlloyInstalled = true
		// Re-read the env file the package just created.
		if t, err = h.target(envPath, true, opts.TakeOver); err != nil {
			return nil, err
		}
		t.dropIn = []byte(dropIn)
		if err := conflictErr(t); err != nil {
			return nil, err
		}
	} else {
		fmt.Fprintln(out, "Grafana Alloy is already installed; reusing it.")
	}
	res.ConfigPath = t.managed

	if err := fmtCheck(run, cfg); err != nil {
		return nil, fmt.Errorf("rendered Alloy config failed `alloy fmt`, nothing was changed: %w", err)
	}

	changes := t.changes(cfg)
	activeOut, _ := run("systemctl", "is-active", "alloy")
	enabledOut, _ := run("systemctl", "is-enabled", "alloy")
	wasActive := strings.TrimSpace(string(activeOut)) == "active"
	wasEnabled := strings.TrimSpace(string(enabledOut)) == "enabled"
	if !h.anyDiffers(changes) && wasActive && wasEnabled && !res.AlloyInstalled {
		fmt.Fprintf(out, "Alloy is already running the current LogHub config (%s); nothing to do.\n", t.managed)
		return res, nil
	}
	res.Changed = true
	reportDisabled(out, t.disabled, "Taking over: ")
	if err := h.activate(run, changes, wasActive, wasEnabled); err != nil {
		return res, err
	}
	fmt.Fprintf(out, "Alloy is active with the LogHub pipeline (%s).\n", t.managed)
	return res, nil
}

// packageFamily maps /etc/os-release to "apt" or "rpm".
func (h *host) packageFamily() (string, error) {
	data, err := os.ReadFile(h.path("/etc/os-release"))
	if err != nil {
		return "", fmt.Errorf("cannot detect the Linux distribution: %w", err)
	}
	id, _ := envValue(data, "ID")
	like, _ := envValue(data, "ID_LIKE")
	for _, x := range append([]string{id}, strings.Fields(like)...) {
		switch x {
		case "ubuntu", "debian":
			return "apt", nil
		case "amzn", "rhel", "centos", "rocky", "almalinux", "fedora":
			return "rpm", nil
		}
	}
	return "", fmt.Errorf("unsupported Linux distribution %q: loghub install supports Ubuntu/Debian (apt) and Amazon Linux/RHEL/CentOS/Rocky/AlmaLinux/Fedora (dnf/yum)", id)
}

func (h *host) alloyInstalled(run func(string, ...string) ([]byte, error)) bool {
	if _, err := h.r.LookPath("alloy"); err == nil {
		return true
	}
	out, err := run("systemctl", "list-unit-files", "alloy.service")
	return err == nil && strings.Contains(string(out), "alloy.service")
}

var (
	otlpReceiverRe = regexp.MustCompile(`(?m)^\s*otelcol\.receiver\.otlp\s+"`)
	otlpPortRe     = regexp.MustCompile(`:431[78]\b`)
	loghubLabelRe  = regexp.MustCompile(`(?m)^\s*[A-Za-z_][\w.]*\s+"(loghub[^"]*)"`)
)

// target reads Alloy's env file and decides where the managed config goes. On a
// fresh install CONFIG_FILE points straight at the managed file, so the
// package's sample config (which writes to localhost:9090) is not loaded.
// Conflicts are recorded, not returned, so dry-run can print them.
func (h *host) target(envPath string, fresh, takeOver bool) (*target, error) {
	t := &target{envPath: envPath}
	if takeOver {
		defer h.takeOver(t)
	}
	env, err := os.ReadFile(h.path(envPath))
	envExists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("reading %s: %w", envPath, err)
	}
	t.envOld = env
	cur, hasCF := envValue(env, "CONFIG_FILE")
	conflict := func(format string, a ...any) {
		t.conflicts = append(t.conflicts, setupConflict{msg: fmt.Sprintf(format, a...)})
	}
	fileConflict := func(file, format string, a ...any) {
		t.conflicts = append(t.conflicts, setupConflict{fmt.Sprintf(format, a...), file})
	}

	if fresh {
		dir := defaultConfigDir
		if hasCF && cur != "" {
			dir = h.configDir(cur)
		}
		t.managed = path.Join(dir, ManagedConfigName)
		t.configFile = t.managed
		h.checkManagedFile(t, fileConflict)
		return t, nil
	}

	switch {
	case !envExists:
		conflict("Alloy is installed but its service env file %s is missing", envPath)
		return t, nil
	case !hasCF || cur == "":
		conflict("%s does not set CONFIG_FILE", envPath)
		return t, nil
	}
	if args, _ := envValue(env, "CUSTOM_ARGS"); strings.Contains(args, ".alloy") || strings.Contains(args, defaultConfigDir) {
		conflict("CUSTOM_ARGS in %s references a config path (%q); loghub only manages CONFIG_FILE", envPath, args)
	}
	fi, err := os.Stat(h.path(cur))
	if err != nil {
		conflict("CONFIG_FILE %s in %s does not exist or cannot be read", cur, envPath)
		return t, nil
	}

	var loaded []string // existing configs that keep loading next to ours
	if fi.IsDir() {
		t.managed = path.Join(cur, ManagedConfigName)
		t.configFile = cur
		for _, f := range h.alloyFiles(cur) {
			if f != t.managed {
				loaded = append(loaded, f)
			}
		}
	} else {
		dir := path.Dir(cur)
		t.managed = path.Join(dir, ManagedConfigName)
		t.configFile = cur
		if cur != t.managed {
			t.configFile = dir // Alloy loads every *.alloy file in a directory
			loaded = []string{cur}
			for _, f := range h.alloyFiles(dir) {
				if f != cur && f != t.managed {
					fileConflict(f, "%s would start loading once CONFIG_FILE switches from %s to the directory %s", f, cur, dir)
				}
			}
		}
	}
	for _, f := range loaded {
		data, err := os.ReadFile(h.path(f))
		if err != nil {
			conflict("cannot read existing config %s: %v", f, err)
			continue
		}
		code := stripLineComments(data)
		if otlpReceiverRe.Match(code) {
			fileConflict(f, "%s already declares otelcol.receiver.otlp", f)
		}
		if otlpPortRe.Match(code) {
			fileConflict(f, "%s references OTLP port 4317 or 4318, which the LogHub receiver binds", f)
		}
		for _, m := range loghubLabelRe.FindAllSubmatch(code, -1) {
			fileConflict(f, "%s uses the component label %q; labels starting with \"loghub\" are reserved", f, m[1])
		}
	}
	h.checkManagedFile(t, fileConflict)
	return t, nil
}

// checkManagedFile refuses to overwrite a loghub.alloy that loghub did not write.
func (h *host) checkManagedFile(t *target, fileConflict func(string, string, ...any)) {
	data, err := os.ReadFile(h.path(t.managed))
	if err == nil && !bytes.HasPrefix(data, []byte(managedMarker)) {
		fileConflict(t.managed, "%s exists but was not written by loghub", t.managed)
	}
}

// takeOver turns every conflict caused by one existing config file into moving
// that file to <file>.loghub-disabled. Conflicts in the service setup stay.
func (h *host) takeOver(t *target) {
	kept := t.conflicts[:0]
	seen := map[string]bool{}
	for _, c := range t.conflicts {
		if c.file == "" {
			kept = append(kept, c)
			continue
		}
		if seen[c.file] {
			continue
		}
		seen[c.file] = true
		data, err := os.ReadFile(h.path(c.file))
		if err != nil {
			kept = append(kept, setupConflict{msg: fmt.Sprintf("cannot read %s to move it aside: %v", c.file, err)})
			continue
		}
		t.disabled = append(t.disabled, change{path: c.file + disabledSuffix, data: data}, change{path: c.file, remove: true})
	}
	t.conflicts = kept
}

var topBlockRe = regexp.MustCompile(`(?m)^([a-z][\w.]*)(\s+"[^"]*")?\s*\{`)

// reportDisabled names each config --take-over moves aside and the components
// that stop loading with it, so nothing is dropped silently.
func reportDisabled(out io.Writer, disabled []change, prefix string) {
	for _, c := range disabled {
		if c.remove {
			continue
		}
		var blocks []string
		for _, m := range topBlockRe.FindAllSubmatch(stripLineComments(c.data), -1) {
			blocks = append(blocks, string(m[1])+string(m[2]))
		}
		fmt.Fprintf(out, "%s%s moves to %s; these blocks stop loading: %s\n",
			prefix, strings.TrimSuffix(c.path, disabledSuffix), c.path, strings.Join(blocks, ", "))
	}
}

// describe prints the pipeline options, with the tenant hidden.
func describe(out io.Writer, p Pipeline, listenFrom string, takeOver bool) {
	host := p.Listen
	if host == "" {
		host = "0.0.0.0"
	}
	fmt.Fprintf(out, "OTLP receiver: %s (gRPC) and %s (HTTP)%s\n", net.JoinHostPort(host, "4317"), net.JoinHostPort(host, "4318"), listenFrom)
	if p.TenantID == "" {
		fmt.Fprintln(out, "Tenant header: none")
	} else {
		fmt.Fprintf(out, "Tenant header: X-Scope-OrgID %s (%d characters, hidden) on Loki, Prometheus, Tempo and Pyroscope\n", strings.Repeat("*", len(p.TenantID)), len(p.TenantID))
	}
	labels, files, _ := p.parse() // already validated
	parts := []string{"instance=<host name>"}
	for _, l := range labels {
		parts = append(parts, l.Name+"="+l.Value)
	}
	fmt.Fprintf(out, "Labels added where missing: %s\n", strings.Join(parts, ", "))
	if len(files) == 0 {
		fmt.Fprintln(out, "Extra log files: none")
	}
	for _, f := range files {
		extra := ""
		for _, l := range f.Labels {
			extra += ", " + l.Name + "=" + l.Value
		}
		from := ""
		if f.Preset {
			from = " [EB preset]"
		}
		fmt.Fprintf(out, "Extra log file: %s (job=%s%s)%s\n", f.Path, f.Job, extra, from)
	}
	if takeOver {
		fmt.Fprintln(out, "Take over: on (conflicting existing configs are moved to *"+disabledSuffix+")")
	}
}

// alloyFiles lists the *.alloy files Alloy would load from dir (host paths).
func (h *host) alloyFiles(dir string) []string {
	entries, _ := os.ReadDir(h.path(dir))
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".alloy") {
			files = append(files, path.Join(dir, e.Name()))
		}
	}
	sort.Strings(files)
	return files
}

func stripLineComments(data []byte) []byte {
	lines := bytes.Split(data, []byte("\n"))
	for i, l := range lines {
		if bytes.HasPrefix(bytes.TrimSpace(l), []byte("//")) {
			lines[i] = nil
		}
	}
	return bytes.Join(lines, []byte("\n"))
}

func conflictErr(t *target) error {
	if len(t.conflicts) == 0 {
		return nil
	}
	msgs, movable := make([]string, len(t.conflicts)), false
	for i, c := range t.conflicts {
		msgs[i] = c.msg
		movable = movable || c.file != ""
	}
	hint := ""
	if movable {
		hint = ", or re-run with --take-over to move the conflicting files to <file>" + disabledSuffix
	}
	return fmt.Errorf("CONFIG CONFLICT: the existing Alloy setup cannot be safely reused, nothing was changed:\n  - %s\nResolve these by hand and re-run loghub install (see docs/alloy.md)%s",
		strings.Join(msgs, "\n  - "), hint)
}

// changes lists the files activation writes, in write order: the config first,
// the env file last so CONFIG_FILE only moves once the config exists.
func (t *target) changes(cfg []byte) []change {
	return append(slices.Clone(t.disabled),
		change{path: t.managed, data: cfg},
		change{path: dropInPath, data: t.dropIn},
		change{path: t.envPath, data: setEnvValue(t.envOld, "CONFIG_FILE", t.configFile)},
	)
}

func (h *host) anyDiffers(changes []change) bool {
	for _, c := range changes {
		cur, err := os.ReadFile(h.path(c.path))
		if c.remove {
			if err == nil {
				return true
			}
		} else if err != nil || !bytes.Equal(cur, c.data) {
			return true
		}
	}
	return false
}

func (h *host) installPackage(out io.Writer, run func(string, ...string) ([]byte, error), pkg string) error {
	if pkg == "apt" {
		fmt.Fprintln(out, "Installing Grafana Alloy from https://apt.grafana.com ...")
		key, err := run("curl", "-fsSL", aptKeyURL)
		if err != nil {
			return err
		}
		tmp, err := tempFile("loghub-grafana-*.key", key)
		if err != nil {
			return err
		}
		defer os.Remove(tmp)
		if err := os.MkdirAll(filepath.Dir(h.path(aptKeyring)), 0o755); err != nil {
			return writeErr(aptKeyring, err)
		}
		if _, err := run("gpg", "--batch", "--yes", "--dearmor", "-o", h.path(aptKeyring), tmp); err != nil {
			return err
		}
		if err := h.write(aptList, []byte(aptListLine), 0o644); err != nil {
			return err
		}
		if _, err := run("apt-get", "update"); err != nil {
			return err
		}
		_, err = run("apt-get", "install", "-y", "alloy")
		return err
	}
	fmt.Fprintln(out, "Installing Grafana Alloy from https://rpm.grafana.com ...")
	if err := h.write(rpmRepo, []byte(rpmRepoText), 0o644); err != nil {
		return err
	}
	tool := "dnf"
	if _, err := h.r.LookPath("dnf"); err != nil {
		tool = "yum"
	}
	_, err := run(tool, "install", "-y", "alloy")
	return err
}

// fmtCheck validates the rendered config with `alloy fmt` from a temp file
// outside Alloy's config directory, so a bad file is never loaded.
func fmtCheck(run func(string, ...string) ([]byte, error), cfg []byte) error {
	tmp, err := tempFile("loghub-*.alloy", cfg)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	_, err = run("alloy", "fmt", tmp)
	return err
}

func tempFile(pattern string, data []byte) (string, error) {
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

type backup struct {
	path    string
	data    []byte
	mode    fs.FileMode
	existed bool
}

// activate backs up, writes, restarts and confirms; on failure it rolls back.
func (h *host) activate(run func(string, ...string) ([]byte, error), changes []change, wasActive, wasEnabled bool) error {
	backups := make([]backup, len(changes))
	for i, c := range changes {
		b := backup{path: c.path, mode: 0o644}
		fi, err := os.Stat(h.path(c.path))
		if err == nil {
			b.existed, b.mode = true, fi.Mode().Perm()
			b.data, err = os.ReadFile(h.path(c.path))
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("backing up %s, nothing was changed: %w", c.path, err)
		}
		backups[i] = b
	}
	fail := func(cause error, written int, serviceTouched bool) error {
		if rerr := h.rollback(run, backups[:written], serviceTouched, wasActive, wasEnabled); rerr != nil {
			return fmt.Errorf("%w\nROLLBACK ALSO FAILED, the host may be half-configured: %v", cause, rerr)
		}
		return fmt.Errorf("%w\nrolled back to the previous Alloy config and service state", cause)
	}
	for i, c := range changes {
		var err error
		if !c.remove {
			err = h.write(c.path, c.data, backups[i].mode)
		} else if err = os.Remove(h.path(c.path)); errors.Is(err, fs.ErrNotExist) {
			err = nil
		} else if err != nil {
			err = fmt.Errorf("removing %s: %w", c.path, err)
		}
		if err != nil {
			return fail(err, i, false)
		}
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", "alloy"}, {"restart", "alloy"}} {
		if _, err := run("systemctl", args...); err != nil {
			return fail(fmt.Errorf("activating Alloy: %w", err), len(changes), true)
		}
	}
	if err := waitActive(run); err != nil {
		return fail(err, len(changes), true)
	}
	return nil
}

// waitActive needs two consecutive "active" answers, so a service that starts
// and then dies on its config is not mistaken for healthy.
func waitActive(run func(string, ...string) ([]byte, error)) error {
	streak, last := 0, ""
	for i := 0; i < 6 && streak < 2; i++ {
		activeWait()
		out, _ := run("systemctl", "is-active", "alloy")
		last = strings.TrimSpace(string(out))
		if last == "active" {
			streak++
		} else {
			streak = 0
		}
	}
	if streak < 2 {
		return fmt.Errorf("alloy service did not stay active after restart (systemctl is-active: %q); see `journalctl -u alloy`", last)
	}
	return nil
}

func (h *host) rollback(run func(string, ...string) ([]byte, error), backups []backup, serviceTouched, wasActive, wasEnabled bool) error {
	var errs []error
	for i := len(backups) - 1; i >= 0; i-- {
		b := backups[i]
		if b.existed {
			errs = append(errs, h.write(b.path, b.data, b.mode))
		} else if err := os.Remove(h.path(b.path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("removing %s: %w", b.path, err))
		}
	}
	if serviceTouched {
		enable, start := "disable", "stop"
		if wasEnabled {
			enable = "enable"
		}
		if wasActive {
			start = "restart"
		}
		for _, args := range [][]string{{"daemon-reload"}, {enable, "alloy"}, {start, "alloy"}} {
			if _, err := run("systemctl", args...); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// write creates parent directories and writes p atomically through the hook.
func (h *host) write(p string, data []byte, mode fs.FileMode) error {
	full := h.path(p)
	err := os.MkdirAll(filepath.Dir(full), 0o755)
	if err == nil {
		err = writeFile(full, data, mode)
	}
	if err != nil {
		return writeErr(p, err)
	}
	return nil
}

func writeErr(p string, err error) error {
	if errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("permission denied writing %s (run as root, e.g. `sudo loghub install`): %w", p, err)
	}
	return fmt.Errorf("writing %s: %w", p, err)
}

// writeFileAtomic writes a hidden temp file next to name and renames it into
// place; the temp name does not end in .alloy, so Alloy never loads it.
func writeFileAtomic(name string, data []byte, perm fs.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(name), "."+filepath.Base(name)+".loghub-tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // no-op after a successful rename
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(perm)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), name)
	}
	return err
}

// dryRun prints the plan and changes nothing; the only command it may run
// besides read-only detection is `alloy fmt` on a temp file.
func (h *host) dryRun(out io.Writer, run func(string, ...string) ([]byte, error), pkg string, installed bool, t *target, cfg []byte) (*Result, error) {
	res := &Result{ConfigPath: t.managed}
	if t.managed == "" { // the service setup is unusable; conflictErr says why
		return res, conflictErr(t)
	}
	if installed {
		fmt.Fprintln(out, "Alloy: already installed, would be reused.")
	} else {
		repo := map[string]string{"apt": "https://apt.grafana.com (" + aptList + ")", "rpm": "https://rpm.grafana.com (" + rpmRepo + ")"}[pkg]
		fmt.Fprintf(out, "Alloy: not installed, would install the alloy package from %s.\n", repo)
		res.Changed = true
	}
	for _, c := range t.changes(cfg) {
		state := "unchanged"
		if cur, err := os.ReadFile(h.path(c.path)); c.remove {
			state = "would remove (take-over; its copy is " + c.path + disabledSuffix + ")"
		} else if errors.Is(err, fs.ErrNotExist) {
			state = "would create"
		} else if err != nil || !bytes.Equal(cur, c.data) {
			state = "would update"
		}
		if state != "unchanged" {
			res.Changed = true
		}
		fmt.Fprintf(out, "  %s: %s\n", c.path, state)
	}
	fmt.Fprintf(out, "  CONFIG_FILE in %s: %s\n", t.envPath, t.configFile)
	reportDisabled(out, t.disabled, "Take over: ")
	if err := conflictErr(t); err != nil {
		return res, err
	}
	if !installed {
		fmt.Fprintln(out, "Config check: skipped, `alloy fmt` is unavailable until Alloy is installed.")
	} else if err := fmtCheck(run, cfg); err != nil {
		return res, fmt.Errorf("rendered Alloy config failed `alloy fmt`: %w", err)
	} else {
		fmt.Fprintln(out, "Config check: rendered config passed `alloy fmt`.")
	}
	if res.Changed {
		fmt.Fprintln(out, "Service: would run systemctl daemon-reload, enable alloy, restart alloy and confirm it stays active.")
	}
	return res, nil
}
