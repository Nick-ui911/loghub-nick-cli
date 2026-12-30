// Package cli wires the loghub Cobra commands. Owned by the CLI workstream.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Nick-ui911/loghub-nick-cli/internal/alloy"
	"github.com/Nick-ui911/loghub-nick-cli/internal/doctor"
	"github.com/Nick-ui911/loghub-nick-cli/internal/hostexec"
	"github.com/Nick-ui911/loghub-nick-cli/internal/python"
)

// Deps are the side effects the commands use; tests replace them.
type Deps struct {
	Stdout, Stderr    io.Writer
	Environ           []string
	Euid              int
	Runner            hostexec.Runner
	Dial              func(ctx context.Context, network, addr string) (net.Conn, error)
	FindManagedConfig func(root string) (string, error)
	InstallAlloy      func(context.Context, alloy.Options) (*alloy.Result, error)
	InterfaceIP       func(name string) (string, error)
	InstallPython     func(context.Context, python.InstallOptions) (*python.InstallResult, error)
	RunPython         func([]string, python.RunOptions) error
	LookPath          func(string) (string, error)
	Exec              func(argv0 string, argv, envv []string) error

	hostConfigErr error // unknown [host] keys in loghub.toml; only `install` fails on it
	onEB          bool  // this is an Elastic Beanstalk host
}

// Execute runs the CLI and returns the process exit code.
func Execute(version string) int {
	return Run(version, os.Args[1:], Deps{
		Stdout:            os.Stdout,
		Stderr:            os.Stderr,
		Environ:           os.Environ(),
		Euid:              os.Geteuid(),
		Runner:            hostexec.OS{},
		Dial:              (&net.Dialer{}).DialContext,
		FindManagedConfig: alloy.FindManagedConfig,
		InstallAlloy:      alloy.Install,
		InterfaceIP:       alloy.InterfaceIPv4,
		InstallPython:     python.Install,
		RunPython:         python.Run,
		LookPath:          exec.LookPath,
		Exec:              execProcess,
	})
}

// usageError is a command-line mistake: exit 2 with a usage hint.
type usageError struct{ error }

// Run executes args against the command tree and returns the exit code.
func Run(version string, args []string, d Deps) int {
	// Flag defaults and commands read d.Environ, so the settings go in first:
	// variables, then Elastic Beanstalk properties, then loghub.toml.
	env, onEB := withEBProperties(context.Background(), d.Runner, d.Environ, d.Stderr)
	env, hostErr, err := withConfig(env)
	if err != nil {
		fmt.Fprintln(d.Stderr, "Error:", err)
		return 1
	}
	d.Environ, d.hostConfigErr, d.onEB = env, hostErr, onEB
	// Cobra's own errors (unknown command, bad flag, wrong args) all happen
	// before PersistentPreRun, so anything failing earlier is a usage error.
	started := false
	root := NewRootCmd(version, d)
	root.PersistentPreRun = func(*cobra.Command, []string) { started = true }
	root.SetArgs(args)
	cmd, err := root.ExecuteC()
	if err == nil {
		return 0
	}
	fmt.Fprintln(d.Stderr, "Error:", err)
	var ue usageError
	var ee *python.ExecError
	switch {
	case !started || errors.As(err, &ue):
		fmt.Fprintf(d.Stderr, "Run '%s --help' for usage.\n", cmd.CommandPath())
		return 2
	case errors.As(err, &ee):
		return ee.Code
	}
	return 1
}

// NewRootCmd builds the command tree.
func NewRootCmd(version string, d Deps) *cobra.Command {
	root := &cobra.Command{
		Use:   "loghub",
		Short: "Onboard EC2 hosts and Python containers onto LogHub telemetry",
		Long: `Onboard EC2 hosts and Python containers onto LogHub telemetry.

On the host, Grafana Alloy ships container and app logs to Loki, host and app metrics
to Prometheus (remote-write), app traces from its OTLP receiver (4317 gRPC /
4318 HTTP) to Tempo, and eBPF profiles to Pyroscope. In the app container,
'loghub run python' launches the app with OpenTelemetry, exporting OTLP
http/protobuf to $LOGHUB_OTLP_ENDPOINT.

Settings come from LOGHUB_* environment variables, or from loghub.toml in the
current directory ($LOGHUB_CONFIG to name another file). A variable that is
set wins over the file. Its [host] table holds the settings of 'loghub install'.`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetOut(d.Stdout)
	root.SetErr(d.Stderr)
	root.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Print the loghub version",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, _ []string) {
			fmt.Fprintf(cmd.OutOrStdout(), "loghub %s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
		},
	})
	root.AddCommand(installCmd(d), runCmd(d), doctorCmd(d))
	return root
}

func installCmd(d Deps) *cobra.Command {
	var dest alloy.Destinations
	var pipe alloy.Pipeline
	var root string
	var dryRun, takeOver bool
	cmd := &cobra.Command{
		Use:   "install",
		Short: "Install or reuse Grafana Alloy and apply the LogHub pipeline config",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if d.hostConfigErr != nil {
				return d.hostConfigErr
			}
			// Not a flag default, so --help never prints the tenant.
			if pipe.TenantID == "" {
				pipe.TenantID = doctor.Getenv(d.Environ, "LOGHUB_TENANT_ID")
			}
			// env and service_name follow the app settings unless a label gives them.
			for _, l := range [][2]string{{"env", "LOGHUB_ENVIRONMENT"}, {"service_name", "LOGHUB_SERVICE_NAME"}} {
				given := slices.ContainsFunc(pipe.Labels, func(s string) bool { return strings.HasPrefix(s, l[0]+"=") })
				if v := doctor.Getenv(d.Environ, l[1]); v != "" && !given {
					pipe.Labels = append(pipe.Labels, l[0]+"="+v)
				}
			}
			for _, b := range []struct {
				flag, env string
				p         *bool
			}{{"take-over", "LOGHUB_TAKE_OVER", &takeOver}, {"eb-logs", "LOGHUB_EB_LOGS", &pipe.EBLogs}} {
				if v := doctor.Getenv(d.Environ, b.env); v != "" && !cmd.Flags().Changed(b.flag) {
					on, err := strconv.ParseBool(v)
					if err != nil {
						return usageError{fmt.Errorf("%s=%q is not true or false", b.env, v)}
					}
					*b.p = on
				}
			}
			// alloy.Install reports progress and its outcome to Out.
			_, err := d.InstallAlloy(cmd.Context(), alloy.Options{
				Runner: d.Runner, Root: root, Destinations: dest, Pipeline: pipe, TakeOver: takeOver,
				DryRun: dryRun, Out: d.Stdout, Euid: d.Euid, InterfaceIP: d.InterfaceIP,
			})
			return err
		},
	}
	f := cmd.Flags()
	urlFlag := func(p *string, name, env, what string) {
		f.StringVar(p, name, doctor.Getenv(d.Environ, env), what+" (env "+env+")")
	}
	urlFlag(&dest.LokiURL, "loki-url", "LOGHUB_LOKI_URL", "Loki push API URL")
	urlFlag(&dest.PrometheusURL, "prometheus-url", "LOGHUB_PROMETHEUS_URL", "Prometheus remote-write URL")
	urlFlag(&dest.TempoURL, "tempo-url", "LOGHUB_TEMPO_URL", "Tempo OTLP/HTTP URL")
	urlFlag(&dest.PyroscopeURL, "pyroscope-url", "LOGHUB_PYROSCOPE_URL", "Pyroscope URL")
	list := func(env, sep string) []string {
		var out []string
		for _, s := range strings.Split(doctor.Getenv(d.Environ, env), sep) {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	f.StringVar(&pipe.TenantID, "tenant-id", "", "tenant sent as the X-Scope-OrgID header to all four destinations (env LOGHUB_TENANT_ID)")
	f.StringVar(&pipe.Listen, "otlp-listen", doctor.Getenv(d.Environ, "LOGHUB_OTLP_LISTEN"),
		"OTLP receiver address: an IP, or an interface such as docker0 resolved at install; empty listens on 0.0.0.0 (env LOGHUB_OTLP_LISTEN)")
	f.StringArrayVar(&pipe.Labels, "label", list("LOGHUB_LABELS", ","),
		"static label name=value added to metrics, logs, spans and profiles that lack it; repeatable (env LOGHUB_LABELS, comma-separated)")
	f.StringArrayVar(&pipe.LogFiles, "log-file", list("LOGHUB_LOG_FILES", ";"),
		"extra log file to tail: path=/abs/file.log,job=name[,label=value...]; repeatable (env LOGHUB_LOG_FILES, ;-separated)")
	f.BoolVar(&takeOver, "take-over", false,
		"move existing Alloy configs that conflict with LogHub to <file>.loghub-disabled instead of stopping (env LOGHUB_TAKE_OVER)")
	f.BoolVar(&pipe.EBLogs, "eb-logs", d.onEB,
		"tail the Elastic Beanstalk log files (nginx, web.stdout.log, eb-engine.log, messages); on by default on Elastic Beanstalk hosts (env LOGHUB_EB_LOGS)")
	f.BoolVar(&dryRun, "dry-run", false, "render and validate the config, change nothing")
	f.StringVar(&root, "root", "/", "filesystem prefix (tests)")
	_ = f.MarkHidden("root")
	cmd.AddCommand(installPythonCmd(d))
	return cmd
}

func installPythonCmd(d Deps) *cobra.Command {
	var py string
	cmd := &cobra.Command{
		Use:   "python",
		Short: "Install OpenTelemetry instrumentation into the app's Python environment",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// python.Install prints the selection report to Out.
			_, err := d.InstallPython(cmd.Context(), python.InstallOptions{Runner: d.Runner, Python: py, Out: d.Stdout})
			return err
		},
	}
	cmd.Flags().StringVar(&py, "python", "", "interpreter (default $LOGHUB_PYTHON, then python3, then python)")
	return cmd
}

func runCmd(d Deps) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run an application with LogHub instrumentation",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			return usageError{errors.New("missing subcommand, e.g. loghub run python -- gunicorn app:app")}
		},
	}
	const needDash = "put the application command after --, e.g. loghub run python -- gunicorn app:app"
	py := &cobra.Command{
		Use:   "python -- <command> [args...]",
		Short: "Launch a Python app under opentelemetry-instrument",
		Long: `Launch a Python app under opentelemetry-instrument, replacing this process.
LOGHUB_SERVICE_NAME, LOGHUB_ENVIRONMENT and LOGHUB_OTLP_ENDPOINT are mapped to
OpenTelemetry settings. Everything after -- is passed to the app unchanged.`,
		Example: "  loghub run python -- gunicorn app:app",
		Args:    cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.ArgsLenAtDash() != 0 || len(args) == 0 {
				return usageError{errors.New(needDash)}
			}
			return d.RunPython(args, python.RunOptions{Environ: d.Environ, LookPath: d.LookPath, Exec: d.Exec, Stderr: d.Stderr})
		},
	}
	// App flags typed without the -- separator (e.g. `gunicorn -b x`) land here.
	py.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return usageError{fmt.Errorf("%w; %s", err, needDash)}
	})
	cmd.AddCommand(py)
	return cmd
}

func doctorCmd(d Deps) *cobra.Command {
	opts := doctor.Options{Runner: d.Runner, Environ: d.Environ, Dial: d.Dial, FindManagedConfig: d.FindManagedConfig}
	report := func(rs []doctor.Result) error {
		if n := doctor.Print(d.Stdout, rs); n > 0 {
			return fmt.Errorf("%d check(s) failed", n)
		}
		return nil
	}
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check Alloy and the local OTLP receiver on this host",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return report(doctor.Host(cmd.Context(), opts))
		},
	}
	cmd.Flags().StringVar(&opts.Root, "root", "/", "filesystem prefix (tests)")
	_ = cmd.Flags().MarkHidden("root")
	cmd.AddCommand(&cobra.Command{
		Use:   "python",
		Short: "Check the instrumentation setup inside the app container",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return report(doctor.Python(cmd.Context(), opts))
		},
	})
	return cmd
}
