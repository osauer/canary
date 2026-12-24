// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/osauer/canary/v5/internal/app"
	"github.com/osauer/canary/v5/internal/dial"
	"github.com/osauer/canary/v5/internal/procinfo"
	"github.com/osauer/canary/v5/internal/productidentity"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	"github.com/osauer/canary/v5/internal/update"
)

const restartDefaultTimeout = 15 * time.Second
const restartDefaultAppAddr = "0.0.0.0:8765"

type restartOptions struct {
	jsonOut         bool
	force           bool
	app             bool
	timeout         time.Duration
	appAddr         string
	appAddrSet      bool
	appPublicURL    string
	appPublicURLSet bool
	appRemote       bool
	appRemoteSet    bool
	appRemoteURL    string
	appRemoteURLSet bool
	appStateDir     string
	appStateDirSet  bool
	out             io.Writer
	err             io.Writer
}

type restartDeps struct {
	find           func(context.Context, string) (update.DaemonProcess, error)
	stop           func(int, time.Duration) error
	kill           func(int, time.Duration) error
	startAndHealth func(context.Context, string, io.Writer, bool) (int, rpc.HealthResult, error)
	// quiesceAgent unloads the daemon's launchd agent before the start
	// (macOS; dial.QuiesceDaemonAgent in production). It is a dependency so
	// that no test can reach the user's launchd: nil does nothing.
	quiesceAgent func(context.Context, string) error
}

// signalPolicy is the graceful-stop budget shared by `restart` and `stop`:
// SIGTERM, wait up to timeout, and escalate to SIGKILL only when force is
// set. quiet suppresses progress lines for the machine-readable modes.
type signalPolicy struct {
	force   bool
	quiet   bool
	timeout time.Duration
	out     io.Writer
	err     io.Writer
}

func (o *restartOptions) signalPolicy() signalPolicy {
	return signalPolicy{force: o.force, quiet: o.jsonOut, timeout: o.timeout, out: o.out, err: o.err}
}

type restartResult struct {
	Action     string            `json:"action"`
	Target     string            `json:"target"`
	WasRunning bool              `json:"was_running"`
	Started    bool              `json:"started"`
	Forced     bool              `json:"forced"`
	Graceful   bool              `json:"graceful"`
	OldPID     int               `json:"old_pid,omitempty"`
	NewPID     int               `json:"new_pid,omitempty"`
	OldCommand string            `json:"old_command,omitempty"`
	Foreground bool              `json:"foreground,omitempty"`
	SocketPath string            `json:"socket_path"`
	LockPath   string            `json:"lock_path"`
	Health     rpc.HealthResult  `json:"health"`
	App        *appRestartResult `json:"app,omitempty"`
	ElapsedMS  int64             `json:"elapsed_ms"`
}

type appProcess struct {
	PID               int
	Command           string
	Args              []string
	CurrentExecutable bool
}

type appRestartDeps struct {
	preflight        func(context.Context) error
	verifySupervisor func(context.Context, appSupervisor) error
	find             func(context.Context) (appProcess, error)
	stop             func(int, time.Duration) error
	kill             func(int, time.Duration) error
	start            func(context.Context, []string) (int, error)
	executablePaths  map[string]struct{}
	// supervisor reports a loaded launchd job owning the app. migrate performs
	// the one-shot pre-rename executable rewrite/reload; kickstart restarts an
	// already-canonical job in place. All are nil outside macOS wiring and most
	// tests.
	supervisor func(context.Context) (appSupervisor, bool)
	migrate    func(context.Context, appSupervisor) error
	kickstart  func(context.Context, string) error
	rewrite    func(context.Context, appSupervisor) error
	unload     func(context.Context, appSupervisor) error
	load       func(context.Context, appSupervisor) error
}

type appRestartBehavior struct {
	startWhenMissing bool
	prefix           string
	pairHint         bool
}

type appRestartResult struct {
	Action     string   `json:"action"`
	Reason     string   `json:"reason,omitempty"`
	Target     string   `json:"target"`
	Supervisor string   `json:"supervisor,omitempty"`
	WasRunning bool     `json:"was_running"`
	Started    bool     `json:"started"`
	Forced     bool     `json:"forced"`
	Graceful   bool     `json:"graceful"`
	OldPID     int      `json:"old_pid,omitempty"`
	NewPID     int      `json:"new_pid,omitempty"`
	OldCommand string   `json:"old_command,omitempty"`
	Args       []string `json:"args,omitempty"`
	// QuiescedAt and QuiesceRecord describe a launchd app job booted out by a
	// stack restart: when it was unloaded and, while it stays unloaded, the
	// record the next restart resumes it from.
	QuiescedAt    string `json:"quiesced_at,omitempty"`
	QuiesceRecord string `json:"quiesce_record,omitempty"`
	ElapsedMS     int64  `json:"elapsed_ms"`
}

var (
	errAppNotRunning  = errors.New("app not running")
	errAppUnverified  = errors.New("app process could not be verified")
	errAppStopTimeout = errors.New("app stop timed out")
)

// RunRestart is the top-level "canary restart" entrypoint. It intentionally does
// not take an Env: restart is local process management and must run before the
// normal autospawn+dial path in cmd/canary/main.go.
func RunRestart(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts := restartOptions{
		timeout: restartDefaultTimeout,
		out:     stdout,
		err:     stderr,
	}
	env := (&Env{Stdout: stdout, Stderr: stderr}).forArgs("restart", args)
	fs := flagSet(env, "restart")
	fs.BoolVar(&opts.jsonOut, "json", false, "emit machine-readable restart result")
	fs.BoolVar(&opts.force, "force", false, "send SIGKILL if graceful SIGTERM does not stop the target process before --timeout")
	fs.BoolVar(&opts.app, "app", false, "restart/start only the HyperServe app process instead of the daemon")
	fs.DurationVar(&opts.timeout, "timeout", restartDefaultTimeout, "how long to wait for graceful process stop before failing or forcing")
	fs.StringVar(&opts.appAddr, "addr", "", "app listen address to use with --app")
	fs.StringVar(&opts.appPublicURL, "public-url", "", "app public URL to use with --app")
	fs.BoolVar(&opts.appRemote, "remote", false, "enable the outbound Cloudflare Worker relay with --app")
	fs.StringVar(&opts.appRemoteURL, "remote-url", "", "Cloudflare Worker relay base URL to use with --app")
	fs.StringVar(&opts.appStateDir, "state-dir", "", "app state directory to use with --app")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	opts.appAddrSet = restartFlagWasSet(fs, "addr")
	opts.appPublicURLSet = restartFlagWasSet(fs, "public-url")
	opts.appRemoteSet = restartFlagWasSet(fs, "remote")
	opts.appRemoteURLSet = restartFlagWasSet(fs, "remote-url")
	opts.appStateDirSet = restartFlagWasSet(fs, "state-dir")
	if fs.NArg() != 0 {
		return failUnexpectedArgs(env, fs)
	}
	if !opts.app && (opts.appAddrSet || opts.appPublicURLSet || opts.appRemoteSet || opts.appRemoteURLSet || opts.appStateDirSet) {
		return failUsage(env, "restart", nil, "--addr, --public-url, --remote, --remote-url, and --state-dir require --app")
	}
	if opts.timeout <= 0 {
		return failUsage(env, "restart", nil, "--timeout must be positive")
	}

	return env.runProse(func(stderr io.Writer) int {
		opts.err = stderr
		appDeps := productionAppRestartDeps()
		if opts.app {
			return runRestartAppCore(ctx, &opts, appDeps)
		}
		return runRestartAllCore(ctx, &opts, productionDaemonRestartDeps(), appDeps)
	})
}

func productionDaemonRestartDeps() restartDeps {
	if executable, err := os.Executable(); err == nil && strings.TrimSpace(executable) != "" {
		return productionDaemonRestartDepsForExecutable(executable)
	}
	return restartDeps{
		find:           update.FindDaemonProcess,
		stop:           update.StopDaemon,
		kill:           update.KillDaemon,
		startAndHealth: startDaemonAndFetchHealth,
	}
}

func productionDaemonRestartDepsForExecutable(executable string) restartDeps {
	return restartDeps{
		find: update.FindDaemonProcess,
		stop: update.StopDaemon,
		kill: update.KillDaemon,
		startAndHealth: func(ctx context.Context, socketPath string, progress io.Writer, quiet bool) (int, rpc.HealthResult, error) {
			return startDaemonAndFetchHealthUsing(ctx, socketPath, progress, quiet, func(ctx context.Context, socketPath string) (*dial.Conn, error) {
				return dial.AutospawnAndConnectContextFromExecutableWithTimeout(ctx, socketPath, executable, restartStartupTimeout(ctx))
			})
		},
		quiesceAgent: dial.QuiesceDaemonAgent,
	}
}

func productionAppRestartDeps() appRestartDeps {
	return productionAppRestartDepsForExecutable("")
}

func productionAppRestartDepsForExecutable(executable string) appRestartDeps {
	executablePaths := currentExecutablePaths()
	start := startAppProcess
	currentExecutable := strings.TrimSpace(executable)
	if currentExecutable != "" {
		executablePaths = executablePathVariants(executable)
		start = func(ctx context.Context, args []string) (int, error) {
			return startAppProcessFromExecutable(ctx, executable, args)
		}
	} else if bin, err := os.Executable(); err == nil {
		currentExecutable = bin
	}
	return appRestartDeps{
		preflight: func(ctx context.Context) error { return verifyAppScope(ctx, executablePaths) },
		find: func(ctx context.Context) (appProcess, error) {
			return findAppProcessForExecutables(ctx, executablePaths)
		},
		stop: func(pid int, timeout time.Duration) error {
			return signalVerifiedApp(pid, timeout, procinfo.Inspect, stopAppProcess)
		},
		kill: func(pid int, timeout time.Duration) error {
			return signalVerifiedApp(pid, timeout, procinfo.Inspect, killAppProcess)
		},
		verifySupervisor: verifySelectedSupervisor,
		start:            start,
		executablePaths:  executablePaths,
		supervisor:       findAppLaunchAgent,
		migrate: func(ctx context.Context, sup appSupervisor) error {
			return migrateAppLaunchAgent(ctx, sup, currentExecutable)
		},
		kickstart: kickstartLaunchAgent,
		rewrite: func(_ context.Context, sup appSupervisor) error {
			return rewriteAppLaunchAgentForMigration(sup, currentExecutable)
		},
		unload: unloadAppLaunchAgent,
		load: func(ctx context.Context, sup appSupervisor) error {
			if err := verifySupervisorDefinition(sup); err != nil {
				return err
			}
			return loadAppLaunchAgent(ctx, sup)
		},
	}
}

type restartStackBehavior struct {
	startDaemonWhenMissing bool
}

func runRestartAllCore(ctx context.Context, opts *restartOptions, daemonDeps restartDeps, appDeps appRestartDeps) int {
	return runRestartStackCore(ctx, opts, daemonDeps, appDeps, restartStackBehavior{startDaemonWhenMissing: true})
}

func runRestartStackCore(ctx context.Context, opts *restartOptions, daemonDeps restartDeps, appDeps appRestartDeps, behavior restartStackBehavior) int {
	if !dial.SocketPathOverridden() && appDeps.preflight != nil {
		if err := appDeps.preflight(ctx); err != nil {
			fmt.Fprintf(opts.err, "canary restart: %v; no process was stopped\n", err)
			return 1
		}
	}
	ctx, release, err := dial.WithStartupLock(ctx, dial.DefaultSocketPath())
	if err != nil {
		fmt.Fprintf(opts.err, "%s restart: reserve daemon startup: %v\n", productidentity.Executable, err)
		return 1
	}
	defer release()
	if behavior.startDaemonWhenMissing {
		if err := dial.AllowAutostart(dial.DefaultSocketPath()); err != nil {
			fmt.Fprintf(opts.err, "%s restart: clear stop intent: %v\n", productidentity.Executable, err)
			return 1
		}
	}
	// App discovery is by process name (findAppProcess) and cannot tell
	// which daemon scope a found app belongs to. When CANARY_SOCKET points
	// at a non-default scope, the only app this command could find is one
	// outside that scope, so implicit app management must stay hands-off.
	// Decide that before either process can be mutated. `canary restart --app`
	// remains available as the explicit, separate path.
	var appRes *appRestartResult
	var appPlan appStackRestartPlan
	if dial.SocketPathOverridden() {
		appRes = &appRestartResult{Action: "skipped", Reason: "socket_overridden", Target: "app"}
		if !opts.jsonOut {
			fmt.Fprintf(opts.out, "%s restart: CANARY_SOCKET is set; leaving the app untouched and restarting only that daemon scope (use `%s restart --app` as a separate explicit, non-atomic operation)\n", productidentity.Executable, productidentity.Executable)
		}
	} else {
		var appExit int
		appPlan, appExit = quiesceAppForDaemonRestart(ctx, opts, appDeps)
		if appExit != 0 {
			fmt.Fprintf(opts.err, "%s restart: app quiesce failed; daemon was not touched\n", productidentity.Executable)
			return appExit
		}
		if appPlan.ran {
			appRes = &appPlan.result
		}
	}

	res, exit := restartDaemonWithBehavior(ctx, opts, daemonDeps, behavior.startDaemonWhenMissing)
	res.App = appRes
	if exit != 0 {
		if appPlan.ran {
			fmt.Fprintf(opts.err, "%s restart: daemon stage failed while the app was quiesced; the app remains stopped so it cannot autospawn a competing daemon (fix the reported failure and rerun `%s restart`)\n", productidentity.Executable, productidentity.Executable)
			if appPlan.result.QuiesceRecord != "" {
				fmt.Fprintf(opts.err, "%s restart: the quiesce record at %s persists; the next successful `%s restart` will resume the supervised app\n", productidentity.Executable, appPlan.result.QuiesceRecord, productidentity.Executable)
			}
		}
		if opts.jsonOut {
			if jsonExit := printJSON(&Env{Stdout: opts.out, Stderr: opts.err}, res); jsonExit != 0 {
				return jsonExit
			}
		}
		return exit
	}
	if appPlan.ran && !res.Started {
		if appPlan.pendingResume {
			// Nothing changed in this run: the job was already booted out by
			// an earlier restart, and resuming it now would autospawn a daemon
			// outside any restart stage. The record stays for the next run.
			if opts.jsonOut {
				return printJSON(&Env{Stdout: opts.out, Stderr: opts.err}, res)
			}
			fmt.Fprintf(opts.out, "%s restart: daemon left stopped; the app supervisor quiesced by an earlier restart stays stopped (its quiesce record persists; the next `%s restart` that starts the daemon will resume it)\n", productidentity.Executable, productidentity.Executable)
			return 0
		}
		fmt.Fprintf(opts.err, "%s restart: daemon remained stopped while the app was quiesced; refusing to resume the app because it would autospawn a daemon outside this restart stage\n", productidentity.Executable)
		if opts.jsonOut {
			if jsonExit := printJSON(&Env{Stdout: opts.out, Stderr: opts.err}, res); jsonExit != 0 {
				return jsonExit
			}
		}
		return 1
	}
	if appPlan.ran {
		completed, appExit := resumeAppAfterDaemonRestart(ctx, opts, appDeps, appPlan)
		res.App = &completed
		if appExit != 0 {
			if appPlan.supervisor == nil {
				fmt.Fprintf(opts.err, "canary restart: daemon restarted but app resume failed; after fixing the failure, run %s\n", appRecoveryCommand(appPlan.args))
			} else {
				fmt.Fprintf(opts.err, "canary restart: daemon restarted but app resume failed; fix the reported failure and rerun `canary restart`\n")
			}
			if opts.jsonOut {
				if jsonExit := printJSON(&Env{Stdout: opts.out, Stderr: opts.err}, res); jsonExit != 0 {
					return jsonExit
				}
			}
			return appExit
		}
	}
	if !opts.jsonOut && res.Started {
		renderRestartStarted(opts.out, res)
	}
	if opts.jsonOut {
		return printJSON(&Env{Stdout: opts.out, Stderr: opts.err}, res)
	}
	return 0
}

type appStackRestartPlan struct {
	result      appRestartResult
	args        []string
	supervisor  *appSupervisor
	currentPath map[string]struct{}
	startedAt   time.Time
	ran         bool
	// pendingResume marks a plan rebuilt from a quiesce record: the job was
	// booted out by an earlier restart whose daemon stage failed.
	pendingResume bool
	quiescedAt    time.Time
}

// quiesceAppForDaemonRestart removes every running app instance managed by a
// stack restart before the daemon socket can disappear. A running app is a
// daemon client with autospawn authority; restarting it before the daemon
// creates a race in which the app and restart command compete for the daemon
// lock. The app is resumed only after daemon health succeeds.
func quiesceAppForDaemonRestart(ctx context.Context, opts *restartOptions, deps appRestartDeps) (appStackRestartPlan, int) {
	startedAt := time.Now()
	prefix := productidentity.Executable + " restart"
	plan := appStackRestartPlan{
		result:    appRestartResult{Action: "restarted", Target: "app", Args: []string{"app"}},
		args:      []string{"app"},
		startedAt: startedAt,
	}
	proc, findErr := deps.find(ctx)
	if deps.supervisor != nil {
		if sup, ok := deps.supervisor(ctx); ok {
			discardStaleRestartQuiesceMarker(opts, prefix)
			if supervisedRestartApplies(proc, findErr, sup) {
				return quiesceSupervisedAppForDaemonRestart(ctx, opts, deps, prefix, proc, findErr, sup, plan)
			}
			if findErr == nil {
				// A different --state-dir isolates the app lock, not the daemon
				// socket. The independent process and the loaded shared supervisor
				// can therefore both autospawn the default daemon. This single-result
				// restart contract cannot stop and faithfully restore both app
				// lifecycles, so leave every process untouched rather than restart
				// the daemon under one still-loaded client.
				fmt.Fprintf(opts.err, "%s: an independent app process and the shared launchd supervisor %s are both present; refusing stack restart because both may autospawn the default daemon (stop the isolated app or its supervisor, then rerun)\n", prefix, sup.Target)
				return plan, 1
			}
			// Ambiguous or failed process discovery retains its exact error and
			// flows to the fail-closed switch below. It is not evidence that
			// launchd safely owns every possible app.
		}
	}
	switch {
	case findErr == nil:
		plan.ran = true
		plan.result.WasRunning = true
		plan.result.OldPID = proc.PID
		plan.result.OldCommand = proc.Command
		if len(proc.Args) > 0 {
			plan.args = append([]string(nil), proc.Args...)
		}
		plan.result.Args = append([]string(nil), plan.args...)
		forced, exit := stopAppWithPolicy(opts.signalPolicy(), deps, prefix, proc.PID)
		if exit != 0 {
			return plan, exit
		}
		plan.result.Forced = forced
		plan.result.Graceful = !forced
		return plan, 0
	case errors.Is(findErr, errAppNotRunning):
		if pending, ok := findPendingSupervisorResume(opts, deps, prefix); ok {
			return planPendingSupervisorResume(ctx, opts, deps, prefix, plan, pending)
		}
		if !opts.jsonOut {
			fmt.Fprintf(opts.out, "%s: no app was running; app not restarted\n", prefix)
		}
		return plan, 0
	default:
		fmt.Fprintf(opts.err, "%s: %v\n", prefix, findErr)
		return plan, 1
	}
}

func quiesceSupervisedAppForDaemonRestart(ctx context.Context, opts *restartOptions, deps appRestartDeps, prefix string, proc appProcess, findErr error, sup appSupervisor, plan appStackRestartPlan) (appStackRestartPlan, int) {
	if deps.verifySupervisor != nil {
		if err := deps.verifySupervisor(ctx, sup); err != nil {
			fmt.Fprintf(opts.err, "%s: %v\n", prefix, err)
			return plan, 1
		}
	}
	plan.ran = true
	plan.supervisor = &sup
	plan.currentPath = restartExecutablePaths(deps)
	plan.args = append([]string(nil), sup.Args...)
	plan.result.Supervisor = sup.Target
	plan.result.Args = append([]string(nil), sup.Args...)
	if sup.ParseError != "" || !isAppServerArgs(sup.Args) {
		fmt.Fprintf(opts.err, "%s: launchd job %s is untrusted or unparseable (%s); refusing to rewrite, stop, or restart it\n", prefix, sup.Target, supervisorParseFailure(sup))
		return plan, 1
	}
	migrate := !executablePathMatches(sup.Executable, plan.currentPath)
	if migrate && (filepath.Base(sup.Executable) != productidentity.PreUpgradeExecutable || deps.rewrite == nil) {
		fmt.Fprintf(opts.err, "%s: launchd job %s points at %q, not the current installed Canary executable or the explicit pre-upgrade executable; refusing to rewrite or restart it\n", prefix, sup.Target, sup.Executable)
		return plan, 1
	}
	if deps.unload == nil || deps.load == nil {
		fmt.Fprintf(opts.err, "%s: staged launchd restart adapters are unavailable\n", prefix)
		return plan, 1
	}
	if findErr == nil && proc.PID > 0 {
		plan.result.WasRunning = true
		plan.result.OldPID = proc.PID
		plan.result.OldCommand = proc.Command
		if proc.PID != sup.PID {
			forced, exit := stopAppWithPolicy(opts.signalPolicy(), deps, prefix, proc.PID)
			if exit != 0 {
				return plan, exit
			}
			plan.result.Forced = forced
			plan.result.Graceful = !forced
		}
	}
	if migrate {
		if err := deps.rewrite(ctx, sup); err != nil {
			fmt.Fprintf(opts.err, "%s: rewrite pre-upgrade launchd app supervisor: %v\n", prefix, err)
			return plan, 1
		}
		plan.result.Reason = "migrated_pre_upgrade_supervisor"
	}
	// Record the job before booting it out: an unloaded job is invisible to
	// `launchctl print` and to process discovery, so if the daemon stage
	// fails only this record lets the next restart resume the app.
	recordPath := restartQuiesceMarkerPath()
	quiescedAt := time.Now()
	if err := writeRestartQuiesceMarker(recordPath, sup, quiescedAt); err != nil {
		fmt.Fprintf(opts.err, "%s: record quiesced launchd app supervisor: %v\n", prefix, err)
		return plan, 1
	}
	plan.quiescedAt = quiescedAt
	plan.result.QuiescedAt = quiescedAt.UTC().Format(time.RFC3339)
	plan.result.QuiesceRecord = recordPath
	if err := deps.unload(ctx, sup); err != nil {
		fmt.Fprintf(opts.err, "%s: quiesce launchd app supervisor: %v\n", prefix, err)
		return plan, 1
	}
	if !opts.jsonOut {
		fmt.Fprintf(opts.out, "%s: quiesced supervised app before daemon restart (%s)\n", prefix, sup.Target)
	}
	return plan, 0
}

func resumeAppAfterDaemonRestart(ctx context.Context, opts *restartOptions, deps appRestartDeps, plan appStackRestartPlan) (appRestartResult, int) {
	res := plan.result
	prefix := productidentity.Executable + " restart"
	if plan.supervisor == nil {
		newPID, err := deps.start(ctx, plan.args)
		if err != nil {
			fmt.Fprintf(opts.err, "%s: start app after daemon restart: %v\n", prefix, err)
			return res, 1
		}
		res.Started = true
		res.NewPID = newPID
		res.ElapsedMS = time.Since(plan.startedAt).Milliseconds()
		if !opts.jsonOut {
			fmt.Fprintf(opts.out, "%s: started app pid %d after daemon restart\n", prefix, newPID)
		}
		return res, 0
	}
	return bootstrapQuiescedSupervisor(ctx, opts, deps, prefix, plan)
}

// bootstrapQuiescedSupervisor loads the booted-out launchd job again, waits
// for its canonical respawn, and retires the quiesce record. The stack
// restart and `restart --app` share it, since either may find a record left
// by an earlier run whose daemon stage failed.
func bootstrapQuiescedSupervisor(ctx context.Context, opts *restartOptions, deps appRestartDeps, prefix string, plan appStackRestartPlan) (appRestartResult, int) {
	res := plan.result
	sup := *plan.supervisor
	if err := deps.load(ctx, sup); err != nil {
		fmt.Fprintf(opts.err, "%s: resume launchd app supervisor: %v\n", prefix, err)
		return res, 1
	}
	newPID, err := waitForCanonicalSupervisor(ctx, opts.timeout, deps.supervisor, sup, plan.currentPath, res.OldPID)
	if err != nil {
		fmt.Fprintf(opts.err, "%s: %v\n", prefix, err)
		return res, 1
	}
	res.Started = true
	res.NewPID = newPID
	res.ElapsedMS = time.Since(plan.startedAt).Milliseconds()
	if plan.pendingResume {
		res.Action = "started"
		res.Reason = "resumed_quiesced_supervisor"
	}
	if err := removeRestartQuiesceMarker(res.QuiesceRecord); err != nil {
		fmt.Fprintf(opts.err, "%s: remove quiesce record %s: %v (delete it by hand; it is stale now that the job is loaded)\n", prefix, res.QuiesceRecord, err)
	} else {
		res.QuiesceRecord = ""
	}
	if !opts.jsonOut {
		if plan.pendingResume {
			fmt.Fprintf(opts.out, "%s: resumed app supervisor quiesced by an earlier restart at %s (pid %d, %s)\n", prefix, plan.quiescedAt.Local().Format(time.RFC3339), newPID, sup.Target)
		} else {
			fmt.Fprintf(opts.out, "%s: resumed supervised app pid %d after daemon restart (%s)\n", prefix, newPID, sup.Target)
		}
	}
	return res, 0
}

func restartDaemonWithBehavior(ctx context.Context, opts *restartOptions, deps restartDeps, startWhenMissing bool) (restartResult, int) {
	startedAt := time.Now()
	socketPath := dial.DefaultSocketPath()
	lockPath := dial.LockPath(socketPath)
	res := restartResult{
		Action:     "started",
		Target:     "daemon",
		SocketPath: socketPath,
		LockPath:   lockPath,
	}

	// --timeout is the graceful-stop budget and stays tight; readiness is a
	// different quantity that scales with the authority the daemon verifies
	// before it serves. Taking the larger of the two keeps --timeout usable
	// as an upward override without letting a 15s stop budget declare a
	// healthy 50s boot dead.
	startupBudget := max(dial.StartupBudget(), opts.timeout)

	proc, err := deps.find(ctx, socketPath)
	switch {
	case err == nil:
		res.Action = "restarted"
		res.WasRunning = true
		res.OldPID = proc.PID
		res.OldCommand = proc.Command
		res.Foreground = proc.Foreground
		res.SocketPath = proc.SocketPath
		res.LockPath = proc.LockPath
		forced, exit := stopDaemonWithPolicy(opts.signalPolicy(), deps, productidentity.Executable+" restart", proc.PID)
		if exit != 0 {
			return res, exit
		}
		res.Forced = forced
		res.Graceful = !forced
		if !opts.jsonOut {
			fmt.Fprintf(opts.out, "%s restart: starting daemon (waiting up to %s for readiness)\n", productidentity.Executable, startupBudget)
		}
	case errors.Is(err, update.ErrDaemonNotRunning):
		if !startWhenMissing {
			res.Action = "not_running"
			res.ElapsedMS = time.Since(startedAt).Milliseconds()
			if !opts.jsonOut {
				fmt.Fprintf(opts.out, "%s restart: no daemon was running; daemon left stopped\n", productidentity.Executable)
			}
			return res, 0
		}
		if !opts.jsonOut {
			fmt.Fprintf(opts.out, "%s restart: no daemon was running; starting daemon (waiting up to %s for readiness)\n", productidentity.Executable, startupBudget)
		}
	default:
		fmt.Fprintf(opts.err, "%s restart: %v\n", productidentity.Executable, err)
		return res, 1
	}

	// On macOS launchd restarts a daemon that ended by a kill or a hung
	// shutdown. Unload its agent before the start budget begins: ending
	// that daemon can take as long as its shutdown, and the start itself
	// installs the agent again.
	if deps.quiesceAgent != nil && !dial.SocketPathOverridden() {
		if err := deps.quiesceAgent(ctx, socketPath); err != nil {
			fmt.Fprintf(opts.err, "%s restart: stop the daemon's launchd agent: %v\n", productidentity.Executable, err)
			return res, 1
		}
	}
	startCtx := ctx
	cancel := func() {}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		startCtx, cancel = context.WithTimeout(ctx, startupBudget)
	}
	defer cancel()
	newPID, health, err := deps.startAndHealth(startCtx, socketPath, opts.err, opts.jsonOut)
	if err != nil {
		fmt.Fprintf(opts.err, "%s restart: start daemon: %v\n", productidentity.Executable, err)
		return res, 1
	}
	res.Started = true
	res.NewPID = newPID
	res.Health = health
	res.ElapsedMS = time.Since(startedAt).Milliseconds()
	return res, 0
}

func restartStartupTimeout(ctx context.Context) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining > 0 {
			return remaining
		}
	}
	return dial.StartupBudget()
}

func runRestartAppCore(ctx context.Context, opts *restartOptions, deps appRestartDeps) int {
	if deps.preflight != nil {
		if err := deps.preflight(ctx); err != nil {
			fmt.Fprintf(opts.err, "canary restart: %v; no process was stopped\n", err)
			return 1
		}
	}
	res, _, exit := restartApp(ctx, opts, deps, appRestartBehavior{
		startWhenMissing: true,
		prefix:           productidentity.Executable + " restart --app",
		pairHint:         true,
	})
	if exit != 0 {
		return exit
	}
	if opts.jsonOut {
		return printJSON(&Env{Stdout: opts.out, Stderr: opts.err}, res)
	}
	return 0
}

func restartApp(ctx context.Context, opts *restartOptions, deps appRestartDeps, behavior appRestartBehavior) (appRestartResult, bool, int) {
	prefix := strings.TrimSpace(behavior.prefix)
	if prefix == "" {
		prefix = productidentity.Executable + " restart --app"
	}
	startedAt := time.Now()
	res := appRestartResult{Action: "started", Target: "app", Args: []string{"app"}}
	args := []string{"app"}
	argsFinalized := false
	finalizeArgs := func() {
		if argsFinalized {
			return
		}
		args = appArgsWithRestartOverrides(args, opts)
		res.Args = append([]string(nil), args...)
		argsFinalized = true
	}

	proc, err := deps.find(ctx)
	if deps.supervisor != nil {
		if sup, ok := deps.supervisor(ctx); ok {
			discardStaleRestartQuiesceMarker(opts, prefix)
			if supervisedRestartApplies(proc, err, sup) {
				return restartSupervisedApp(ctx, opts, deps, prefix, startedAt, proc, err, sup)
			}
		}
	}
	switch {
	case err == nil:
		res.Action = "restarted"
		res.WasRunning = true
		res.OldPID = proc.PID
		res.OldCommand = proc.Command
		if len(proc.Args) > 0 {
			args = append([]string(nil), proc.Args...)
		}
		finalizeArgs()
		forced, exit := stopAppWithPolicy(opts.signalPolicy(), deps, prefix, proc.PID)
		if exit != 0 {
			return res, true, exit
		}
		res.Forced = forced
		res.Graceful = !forced
		if restarted, ok, err := waitForAppRespawn(ctx, deps.find, args, 2*time.Second); err != nil {
			fmt.Fprintf(opts.err, "%s: %v\n", prefix, err)
			return res, true, 1
		} else if ok {
			res.Started = true
			res.NewPID = restarted.PID
			res.ElapsedMS = time.Since(startedAt).Milliseconds()
			if !opts.jsonOut {
				fmt.Fprintf(opts.out, "%s: app respawned by supervisor pid %d\n", prefix, restarted.PID)
			}
			return res, true, 0
		}
		if !opts.jsonOut {
			fmt.Fprintf(opts.out, "%s: starting app\n", prefix)
		}
	case errors.Is(err, errAppNotRunning):
		finalizeArgs()
		if pending, ok := findPendingSupervisorResume(opts, deps, prefix); ok {
			return resumePendingSupervisorApp(ctx, opts, deps, prefix, startedAt, pending)
		}
		if !behavior.startWhenMissing {
			res.Action = "not_running"
			res.ElapsedMS = time.Since(startedAt).Milliseconds()
			if !opts.jsonOut {
				fmt.Fprintf(opts.out, "%s: no app was running; app not restarted\n", prefix)
			}
			return res, false, 0
		}
		if !opts.jsonOut {
			fmt.Fprintf(opts.out, "%s: no app was running; starting app\n", prefix)
		}
	default:
		fmt.Fprintf(opts.err, "%s: %v\n", prefix, err)
		return res, false, 1
	}

	finalizeArgs()
	newPID, err := deps.start(ctx, args)
	if err != nil {
		fmt.Fprintf(opts.err, "%s: start app: %v\n", prefix, err)
		return res, true, 1
	}
	res.Started = true
	res.NewPID = newPID
	res.Args = append([]string(nil), args...)
	res.ElapsedMS = time.Since(startedAt).Milliseconds()
	if !opts.jsonOut {
		fmt.Fprintf(opts.out, "%s: started app pid %d\n", prefix, newPID)
		if behavior.pairHint {
			fmt.Fprintf(opts.out, "%s: pair a phone with `%s app pair`\n", prefix, productidentity.Executable)
		}
	}
	return res, true, 0
}

// stopAppWithPolicy SIGTERMs pid with the graceful/force policy shared by
// the supervised and unsupervised restart paths, reporting forced=true when
// SIGKILL was needed. A non-zero exit means the stop failed.
func stopAppWithPolicy(policy signalPolicy, deps appRestartDeps, prefix string, pid int) (forced bool, exit int) {
	return signalProcessWithPolicy(policy, deps.stop, deps.kill, errAppStopTimeout, prefix, "app", pid)
}

// stopDaemonWithPolicy is stopAppWithPolicy for the daemon process.
func stopDaemonWithPolicy(policy signalPolicy, deps restartDeps, prefix string, pid int) (forced bool, exit int) {
	return signalProcessWithPolicy(policy, deps.stop, deps.kill, update.ErrStopTimeout, prefix, "daemon", pid)
}

func signalProcessWithPolicy(policy signalPolicy, stop, kill func(int, time.Duration) error, timeoutErr error, prefix, target string, pid int) (forced bool, exit int) {
	stopErr := stop(pid, policy.timeout)
	if stopErr != nil {
		if !policy.force || !errors.Is(stopErr, timeoutErr) {
			fmt.Fprintf(policy.err, "%s: %v\n", prefix, stopErr)
			if !policy.force && errors.Is(stopErr, timeoutErr) {
				fmt.Fprintf(policy.err, "%s: re-run with --force to send SIGKILL after the graceful timeout\n", prefix)
			}
			return false, 1
		}
		if !policy.quiet {
			fmt.Fprintf(policy.out, "%s: %s pid %d ignored SIGTERM; forcing SIGKILL\n", prefix, target, pid)
		}
		if err := kill(pid, policy.timeout); err != nil {
			fmt.Fprintf(policy.err, "%s: %v\n", prefix, err)
			return false, 1
		}
		forced = true
	}
	if !policy.quiet {
		mode := "gracefully"
		if forced {
			mode = "with SIGKILL"
		}
		fmt.Fprintf(policy.out, "%s: stopped %s pid %d %s\n", prefix, target, pid, mode)
	}
	return forced, 0
}

// supervisedRestartApplies reports whether the launchd job owns this
// restart. The app lock lives in the state directory, so lock identity —
// not pid or argv equality — is the orphan test: a found process that
// resolves to the job's state dir is the supervised app or its orphan,
// while one resolving elsewhere is an independent instance (an isolated
// smoke or preview app with its own --state-dir) — kickstarting the
// shared host in its place would restart the wrong app and strand the
// instance the caller asked about.
func supervisedRestartApplies(proc appProcess, findErr error, sup appSupervisor) bool {
	if findErr != nil {
		return errors.Is(findErr, errAppNotRunning)
	}
	if proc.PID == sup.PID {
		return true
	}
	return appArgsStateDir(proc.Args) == appArgsStateDir(sup.Args)
}

// appArgsStateDir resolves the state directory a `canary app` argv locks:
// the --state-dir value when present, else the shared default (a plist
// whose arguments could not be parsed resolves to the default too).
// Symlinked spellings (macOS /tmp vs /private/tmp) resolve to one
// canonical path so equal locks never read as different.
func appArgsStateDir(args []string) string {
	dir := strings.TrimSpace(appValueArg(args, "state-dir"))
	if dir == "" {
		dir = app.DefaultStateDir()
	}
	dir = filepath.Clean(dir)
	if resolved, err := filepath.EvalSymlinks(dir); err == nil && resolved != "" {
		return resolved
	}
	return dir
}

// restartSupervisedApp restarts the app through its launchd job. Stopping
// the supervised process by hand races launchd's KeepAlive respawn: whoever
// loses the race leaves an orphan holding the app state lock while launchd
// crash-loops against it, and the app then runs without any supervisor.
func restartSupervisedApp(ctx context.Context, opts *restartOptions, deps appRestartDeps, prefix string, startedAt time.Time, proc appProcess, findErr error, sup appSupervisor) (appRestartResult, bool, int) {
	if deps.verifySupervisor != nil {
		if err := deps.verifySupervisor(ctx, sup); err != nil {
			fmt.Fprintf(opts.err, "%s: %v\n", prefix, err)
			return appRestartResult{}, true, 1
		}
	}
	res := appRestartResult{Action: "restarted", Target: "app", Supervisor: sup.Target, Args: sup.Args}
	if sup.ParseError != "" || !isAppServerArgs(sup.Args) {
		fmt.Fprintf(opts.err, "%s: launchd job %s is untrusted or unparseable (%s); refusing to rewrite, stop, or restart it (repair it with `%s setup app`, reload it, then rerun)\n", prefix, sup.Target, supervisorParseFailure(sup), productidentity.Executable)
		return res, true, 1
	}
	if opts.appAddrSet || opts.appPublicURLSet || opts.appRemoteSet || opts.appRemoteURLSet || opts.appStateDirSet {
		fmt.Fprintf(opts.err, "%s: app flag overrides do not apply to the launchd-supervised app (%s); rewrite and reload its plist with `%s setup app`, then rerun\n", prefix, sup.Target, productidentity.Executable)
		return res, true, 1
	}
	currentPaths := restartExecutablePaths(deps)
	migrate := !executablePathMatches(sup.Executable, currentPaths)
	if migrate && (filepath.Base(sup.Executable) != productidentity.PreUpgradeExecutable || deps.migrate == nil) {
		fmt.Fprintf(opts.err, "%s: launchd job %s points at %q, not the current installed Canary executable or the explicit pre-upgrade executable; refusing to rewrite or restart it\n", prefix, sup.Target, sup.Executable)
		return res, true, 1
	}
	if findErr == nil && proc.PID > 0 {
		res.WasRunning = true
		res.OldPID = proc.PID
		res.OldCommand = proc.Command
		if proc.PID != sup.PID {
			// Orphan from an earlier hand-spawned restart: it holds the app
			// state lock, so launchd's respawns crash-loop until it is gone.
			if !opts.jsonOut {
				fmt.Fprintf(opts.out, "%s: stopping unsupervised app pid %d so the launchd job can own the app again\n", prefix, proc.PID)
			}
			forced, exit := stopAppWithPolicy(opts.signalPolicy(), deps, prefix, proc.PID)
			if exit != 0 {
				return res, true, exit
			}
			res.Forced = forced
			res.Graceful = !forced
		}
	}
	if migrate {
		if err := deps.migrate(ctx, sup); err != nil {
			fmt.Fprintf(opts.err, "%s: migrate pre-upgrade launchd app supervisor: %v\n", prefix, err)
			return res, true, 1
		}
		res.Reason = "migrated_pre_upgrade_supervisor"
	} else {
		if deps.kickstart == nil {
			fmt.Fprintf(opts.err, "%s: launchd restart adapter is unavailable; daemon was not touched\n", prefix)
			return res, true, 1
		}
		if err := deps.kickstart(ctx, sup.Target); err != nil {
			fmt.Fprintf(opts.err, "%s: %v\n", prefix, err)
			return res, true, 1
		}
	}
	newPID, err := waitForCanonicalSupervisor(ctx, opts.timeout, deps.supervisor, sup, currentPaths, res.OldPID)
	if err != nil {
		fmt.Fprintf(opts.err, "%s: %v\n", prefix, err)
		return res, true, 1
	}
	res.Started = true
	res.NewPID = newPID
	res.ElapsedMS = time.Since(startedAt).Milliseconds()
	if !opts.jsonOut {
		action := "kickstart"
		if migrate {
			action = "one-shot executable migration"
		}
		fmt.Fprintf(opts.out, "%s: restarted supervised app pid %d via launchctl %s (%s)\n", prefix, res.NewPID, action, sup.Target)
	}
	return res, true, 0
}

func waitForCanonicalSupervisor(ctx context.Context, timeout time.Duration, find func(context.Context) (appSupervisor, bool), before appSupervisor, currentPaths map[string]struct{}, oldPID int) (int, error) {
	if find == nil {
		return 0, errors.New("launchd supervisor verification adapter is unavailable")
	}
	// launchd may throttle the respawn (about 10s after a crash-loop), so
	// the wait budget must comfortably exceed the throttle interval. Accept
	// the new pid only after two consecutive samples agree: the first spawn
	// can lose a short lock race and be replaced by a throttled second spawn.
	deadline := time.Now().Add(max(timeout, 25*time.Second))
	lastPID := 0
	for {
		now, ok := find(ctx)
		canonical := ok &&
			now.ParseError == "" &&
			now.Target == before.Target &&
			executablePathMatches(now.Executable, currentPaths) &&
			slices.Equal(now.Args, before.Args)
		if canonical && now.PID > 0 && now.PID != before.PID && now.PID != oldPID {
			if now.PID == lastPID {
				return now.PID, nil
			}
			lastPID = now.PID
		} else {
			lastPID = 0
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("launchd did not respawn %s in time; check `launchctl print %s` and ~/Library/Logs/ibkr/app.err.log", before.Target, before.Target)
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func supervisorParseFailure(sup appSupervisor) string {
	if strings.TrimSpace(sup.ParseError) != "" {
		return sup.ParseError
	}
	return "ProgramArguments is not a Canary app server command"
}

func restartFlagWasSet(fs *commandFlagSet, name string) bool {
	seen := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			seen = true
		}
	})
	return seen
}

func appArgsWithRestartOverrides(args []string, opts *restartOptions) []string {
	if len(args) == 0 {
		args = []string{"app"}
	}
	out := append([]string(nil), args...)
	if opts == nil {
		return out
	}
	if opts.appAddrSet {
		out = setAppValueArg(out, "addr", strings.TrimSpace(opts.appAddr))
		if !opts.appPublicURLSet {
			out = removeAppValueArg(out, "public-url")
		}
	}
	if opts.appPublicURLSet {
		out = setAppValueArg(out, "public-url", strings.TrimSpace(opts.appPublicURL))
	}
	if opts.appRemoteSet {
		if opts.appRemote {
			out = setAppBoolArg(out, "remote")
		} else {
			out = removeAppBoolArg(out, "remote")
		}
	}
	if opts.appRemoteURLSet {
		out = setAppValueArg(out, "remote-url", strings.TrimSpace(opts.appRemoteURL))
	}
	if opts.appStateDirSet {
		out = setAppValueArg(out, "state-dir", strings.TrimSpace(opts.appStateDir))
	}
	return out
}

func setAppBoolArg(args []string, name string) []string {
	out := removeAppBoolArg(args, name)
	return append(out, "--"+name)
}

func removeAppBoolArg(args []string, name string) []string {
	flagName := "--" + name
	out := make([]string, 0, len(args))
	for _, arg := range args {
		if arg == flagName || strings.HasPrefix(arg, flagName+"=") {
			continue
		}
		out = append(out, arg)
	}
	return out
}

func setAppValueArg(args []string, name, value string) []string {
	out := removeAppValueArg(args, name)
	return append(out, "--"+name, value)
}

func removeAppValueArg(args []string, name string) []string {
	flagName := "--" + name
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == flagName:
			if i+1 < len(args) {
				i++
			}
			continue
		case strings.HasPrefix(arg, flagName+"="):
			continue
		default:
			out = append(out, arg)
		}
	}
	return out
}

func startDaemonAndFetchHealth(ctx context.Context, socketPath string, progress io.Writer, quiet bool) (int, rpc.HealthResult, error) {
	return startDaemonAndFetchHealthUsing(ctx, socketPath, progress, quiet, dial.AutospawnAndConnectContext)
}

type daemonConnectFunc func(context.Context, string) (*dial.Conn, error)

func startDaemonAndFetchHealthUsing(ctx context.Context, socketPath string, progress io.Writer, quiet bool, connect daemonConnectFunc) (int, rpc.HealthResult, error) {
	conn, err := connect(ctx, socketPath)
	if err != nil {
		return 0, rpc.HealthResult{}, err
	}
	defer conn.Close()

	fetch := func(ctx context.Context) (rpc.HealthResult, error) {
		var res rpc.HealthResult
		err := rpc.Call(ctx, conn, api.StatusHealth, rpc.HealthParams{}, &res)
		return res, err
	}
	health, err := fetch(ctx)
	if err != nil {
		return 0, rpc.HealthResult{}, err
	}
	if isHandshakeInFlight(health) {
		if quiet {
			health = waitForHandshakeQuiet(ctx, fetch, health, handshakeWaitBudget, handshakePollInterval)
		} else {
			health = waitForHandshake(ctx, progress, fetch, health, handshakeWaitBudget, handshakePollInterval)
		}
	}
	return dial.LockHolderPID(dial.LockPath(socketPath)), health, nil
}

func waitForHandshakeQuiet(ctx context.Context, fetch healthFetcher, initial rpc.HealthResult, budget, pollInterval time.Duration) rpc.HealthResult {
	res := initial
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return res
		case <-time.After(pollInterval):
		}
		next, err := fetch(ctx)
		if err != nil {
			return res
		}
		res = next
		if !isHandshakeInFlight(res) {
			return res
		}
	}
	return res
}

func renderRestartStarted(w io.Writer, res restartResult) {
	fmt.Fprintf(w, "%s restart: started daemon pid %d", productidentity.Executable, res.NewPID)
	if res.Health.DaemonVersion != "" {
		fmt.Fprintf(w, " (%s)", res.Health.DaemonVersion)
	}
	fmt.Fprintln(w)
	if res.Foreground {
		fmt.Fprintf(w, "%s restart: previous daemon was foreground; replacement is detached\n", productidentity.Executable)
	}
	switch {
	case res.Health.Connected:
		fmt.Fprintf(w, "%s restart: gateway connected at %s:%d (client %d)\n", productidentity.Executable, res.Health.GatewayHost, res.Health.GatewayPort, res.Health.ClientID)
	case res.Health.LastError != "":
		fmt.Fprintf(w, "%s restart: daemon is running; gateway not connected: %s\n", productidentity.Executable, res.Health.LastError)
	default:
		fmt.Fprintf(w, "%s restart: daemon is running; gateway handshake still in progress\n", productidentity.Executable)
	}
}

func waitForAppRespawn(ctx context.Context, find func(context.Context) (appProcess, error), expectedArgs []string, timeout time.Duration) (appProcess, bool, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		proc, err := find(ctx)
		if err == nil {
			if slices.Equal(proc.Args, expectedArgs) {
				if !proc.CurrentExecutable {
					return appProcess{}, false, errors.New("app respawned from a different executable; refusing to accept a stale binary")
				}
				return proc, true, nil
			}
			return appProcess{}, false, nil
		}
		// An ambiguous find (other app instances, e.g. the shared host or
		// a preview) means "no unambiguous respawn yet", not a failure —
		// aborting here would leave the just-stopped app stopped.
		if !errors.Is(err, errAppNotRunning) && !errors.Is(err, errAppUnverified) {
			return appProcess{}, false, err
		}
		select {
		case <-ctx.Done():
			return appProcess{}, false, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return appProcess{}, false, nil
}

func findAppProcessForExecutables(ctx context.Context, executablePaths map[string]struct{}) (appProcess, error) {
	procs, err := procinfo.List(ctx)
	if err != nil {
		return appProcess{}, fmt.Errorf("list processes to find the Canary app: %w", err)
	}
	self := os.Getpid()
	var exactMatches []appProcess
	var genericMatches []appProcess
	for _, p := range procs {
		if p.PID == self || !dial.IsProcessAlive(p.PID) {
			continue
		}
		_, _, ok := appCommandMatch(p.Command, executablePaths)
		if p.Args != nil {
			_, _, ok = appArgvMatch(p.Args, executablePaths)
		}
		if !ok {
			continue
		}
		invocation, err := procinfo.Inspect(p.PID)
		if err != nil {
			return appProcess{}, fmt.Errorf("%w: cannot read exact launch arguments for pid %d: %v; app left untouched", errAppUnverified, p.PID, err)
		}
		args, exact, ok := appArgvMatch(invocation.Args, executablePaths)
		if !ok {
			continue
		}
		proc := appProcess{PID: p.PID, Command: p.Command, Args: args, CurrentExecutable: exact}
		if exact {
			exactMatches = append(exactMatches, proc)
		} else {
			genericMatches = append(genericMatches, proc)
		}
	}
	matches := genericMatches
	if len(exactMatches) > 0 {
		matches = exactMatches
	}
	switch len(matches) {
	case 0:
		return appProcess{}, errAppNotRunning
	case 1:
		return matches[0], nil
	default:
		return appProcess{}, fmt.Errorf("%w: multiple Canary app processes found", errAppUnverified)
	}
}

// appArgvMatch only accepts a direct executable and app subcommand; wrappers
// and arguments mentioning a product executable do not confer process identity.
func appArgvMatch(argv []string, exactPaths map[string]struct{}) ([]string, bool, bool) {
	if len(argv) < 2 || !productidentity.IsManagedProcessExecutableBase(filepath.Base(argv[0])) || !isAppServerArgs(argv[1:]) {
		return nil, false, false
	}
	return slices.Clone(argv[1:]), executablePathMatches(argv[0], exactPaths), true
}

func appCommandMatch(cmdline string, exactPaths map[string]struct{}) ([]string, bool, bool) {
	executable, args, ok := update.SplitManagedCommand(cmdline, "app")
	if !ok || !isAppServerArgs(args) {
		return nil, false, false
	}
	exact := false
	for candidate := range executablePathVariants(executable) {
		if _, ok := exactPaths[candidate]; ok {
			exact = true
			break
		}
	}
	return args, exact, true
}

func currentExecutablePaths() map[string]struct{} {
	paths := map[string]struct{}{}
	bin, err := os.Executable()
	if err != nil || bin == "" {
		return paths
	}
	for path := range executablePathVariants(bin) {
		paths[path] = struct{}{}
	}
	return paths
}

func restartExecutablePaths(deps appRestartDeps) map[string]struct{} {
	if len(deps.executablePaths) > 0 {
		return deps.executablePaths
	}
	return currentExecutablePaths()
}

func executablePathMatches(path string, current map[string]struct{}) bool {
	for candidate := range executablePathVariants(path) {
		if _, ok := current[candidate]; ok {
			return true
		}
	}
	return false
}

func executablePathVariants(path string) map[string]struct{} {
	paths := map[string]struct{}{}
	path = strings.TrimSpace(path)
	if path == "" {
		return paths
	}
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	path = filepath.Clean(path)
	paths[path] = struct{}{}
	if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != "" {
		paths[filepath.Clean(resolved)] = struct{}{}
	}
	return paths
}

func isAppServerArgs(args []string) bool {
	if len(args) == 0 || args[0] != "app" {
		return false
	}
	if len(args) == 1 {
		return true
	}
	switch args[1] {
	case "pair", "help", "--help", "-h", "-help":
		return false
	default:
		return true
	}
}

func stopAppProcess(pid int, timeout time.Duration) error {
	return signalAppProcess(pid, syscall.SIGTERM, timeout, errAppStopTimeout)
}

func killAppProcess(pid int, timeout time.Duration) error {
	return signalAppProcess(pid, syscall.SIGKILL, timeout, errors.New("app kill timed out"))
}

func signalAppProcess(pid int, sig syscall.Signal, timeout time.Duration, timeoutErr error) error {
	if pid <= 0 {
		return errors.New("invalid app PID")
	}
	if timeout <= 0 {
		timeout = restartDefaultTimeout
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("find app pid %d: %w", pid, err)
	}
	if err := proc.Signal(sig); err != nil {
		if errors.Is(err, syscall.ESRCH) || errors.Is(err, os.ErrProcessDone) {
			return nil
		}
		return fmt.Errorf("signal app pid %d: %w", pid, err)
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !dial.IsProcessAlive(pid) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("%w: app (pid %d) did not exit within %s after %s", timeoutErr, pid, timeout, sig)
}

func startAppProcess(ctx context.Context, args []string) (int, error) {
	bin, err := os.Executable()
	if err != nil {
		return 0, fmt.Errorf("locate self: %w", err)
	}
	return startAppProcessFromExecutable(ctx, bin, args)
}

func startAppProcessFromExecutable(ctx context.Context, executable string, args []string) (int, error) {
	if len(args) == 0 {
		args = []string{"app"}
	}
	executable = strings.TrimSpace(executable)
	if executable == "" {
		return 0, errors.New("app executable is empty")
	}
	// The app owns its structured log through --log (rotating writer inside
	// the process); the stdout/stderr redirect below stays as the backstop
	// for panic output and pre-parse failures. An operator-supplied --log in
	// args wins.
	if appValueArg(args, "log") == "" {
		if path := appRestartLogPath(); path != "" {
			args = setAppValueArg(append([]string(nil), args...), "log", path)
		}
	}
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Stdin = nil
	logFile, err := openAppRestartLog()
	if err == nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		defer logFile.Close()
	} else {
		devnull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
		if err != nil {
			return 0, fmt.Errorf("open app stdio fallback: %w", err)
		}
		cmd.Stdout = devnull
		cmd.Stderr = devnull
		defer devnull.Close()
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	if err := cmd.Process.Release(); err != nil {
		return 0, err
	}
	if err := waitForAppProcessReady(ctx, pid, args, 5*time.Second); err != nil {
		return 0, err
	}
	return pid, nil
}

func waitForAppProcessReady(ctx context.Context, pid int, args []string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	addr := appValueArg(args, "addr")
	if strings.TrimSpace(addr) == "" {
		addr = restartDefaultAppAddr
	}
	url := "http://" + appLoopbackAddrForLocalConnect(addr) + "/manifest.webmanifest"
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 500 * time.Millisecond}
	var lastErr error
	for time.Now().Before(deadline) {
		if !dial.IsProcessAlive(pid) {
			return fmt.Errorf("app pid %d exited before becoming ready; check %s", pid, appRestartLogPath())
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		res, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, res.Body)
			_ = res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return nil
			}
			lastErr = fmt.Errorf("GET %s: %s", url, res.Status)
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	if lastErr != nil {
		return fmt.Errorf("app pid %d did not become ready at %s within %s: %w; check %s", pid, url, timeout, lastErr, appRestartLogPath())
	}
	return fmt.Errorf("app pid %d did not become ready at %s within %s; check %s", pid, url, timeout, appRestartLogPath())
}

func appValueArg(args []string, name string) string {
	flagName := "--" + name
	for i := range args {
		arg := args[i]
		if arg == flagName {
			if i+1 < len(args) {
				return args[i+1]
			}
			return ""
		}
		if value, ok := strings.CutPrefix(arg, flagName+"="); ok {
			return value
		}
	}
	return ""
}

func appLoopbackAddrForLocalConnect(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		addr = restartDefaultAppAddr
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

func openAppRestartLog() (*os.File, error) {
	path := appRestartLogPath()
	if path == "" {
		return nil, errors.New("no app log path")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func appRestartLogPath() string {
	if v := os.Getenv("XDG_STATE_HOME"); v != "" {
		return filepath.Join(v, "ibkr", "ibkr-app.log")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "state", "ibkr", "ibkr-app.log")
}

// appRecoveryCommand retains argument boundaries, including quotes and empty
// values, in the manual recovery command for an unsupervised app.
func appRecoveryCommand(args []string) string {
	parts := []string{"canary", "app"}
	for _, arg := range args[1:] {
		parts = append(parts, "'"+strings.ReplaceAll(arg, "'", "'\\''")+"'")
	}
	return strings.Join(parts, " ")
}
