// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"

	"github.com/osauer/canary/v5/internal/productidentity"
	"github.com/osauer/canary/v5/internal/update"
)

// updateOptions is the parsed flag state for `canary update`. Carries
// the four orthogonal axes plus the installed-version string the
// caller injects (cmd/canary/main.go stamps it from `var version`).
type updateOptions struct {
	check     bool
	force     bool
	restart   bool
	noRestart bool

	// installedVersion is the running binary's version string (e.g.
	// "v0.32.0" or "dev"). Injected via RunUpdate so this package
	// stays buildable without a circular dependency on cmd/canary.
	installedVersion string

	// in/out/err are the I/O streams. Stdin is read for the
	// interactive [Y/n] prompt; tests inject a buffer.
	in  io.Reader
	out io.Writer
	err io.Writer

	// isTTY is the result of TTY detection for in. Tests inject
	// directly rather than touching os.Stdin.Fd().
	isTTY bool
}

// RunUpdate is the entrypoint cmd/canary/main.go dispatches to. It does
// not match the CommandFunc signature because update has no Env (no
// daemon connection) — "update" is registered in cli.commands with
// Fn=nil and the binary's main.go calls this function directly, the
// same pattern "setup" uses.
//
// args are the raw CLI args after "canary update". version is the
// installed binary's version string (cmd/canary stamps it at build).
// stdin / stdout / stderr are the process I/O streams.
//
// Returns the process exit code.
func RunUpdate(ctx context.Context, args []string, version string, stdin io.Reader, stdout, stderr io.Writer) int {
	opts := updateOptions{
		installedVersion: version,
		in:               stdin,
		out:              stdout,
		err:              stderr,
		isTTY:            isStdinTTY(stdin),
	}
	if exit, ok := parseUpdateFlags(args, &opts, stdout, stderr); !ok {
		return exit
	}
	if updateTradingBuild && !opts.check {
		renderTradingUpdateRefusal(stderr)
		return 2
	}
	if updateTradingBuild {
		fmt.Fprintln(stderr, "canary update: checking standard read-only releases; trading builds require the verified trading archive or a source rebuild")
	}
	return runUpdateCore(ctx, &opts, fetchLatestReleaseAdapter, runInstallAdapter, restartInstalledStackAdapter)
}

// parseUpdateFlags wires a flag.FlagSet against opts. Returns
// (exit-code, ok); ok=false means the caller should return exit-code
// immediately (flag parse failure, --help, a stray argument, or --restart
// with --no-restart).
func parseUpdateFlags(args []string, opts *updateOptions, stdout, stderr io.Writer) (int, bool) {
	env := (&Env{Stdout: stdout, Stderr: stderr}).forArgs("update", args)
	fs := flagSet(env, "update")
	fs.BoolVar(&opts.check, "check", false, "dry-run: report what would change, do not install")
	fs.BoolVar(&opts.force, "force", false, "install latest even if same version as current (corrupt-binary recovery)")
	fs.BoolVar(&opts.restart, "restart", false, "restart the running app first, then the daemon, after install (skip prompt)")
	fs.BoolVar(&opts.noRestart, "no-restart", false, "do not restart the app or daemon after install (skip prompt)")
	if err := fs.Parse(args); err != nil {
		return parseExit(err), false
	}
	if fs.NArg() != 0 {
		return failUnexpectedArgs(env, fs), false
	}
	if opts.restart && opts.noRestart {
		fmt.Fprintf(stderr, "%s update: --restart and --no-restart are mutually exclusive\n", productidentity.Executable)
		return 2, false
	}
	return 0, true
}

// runUpdateCore is the testable core: takes injectable adapters for
// the three side-effectful operations (fetch metadata, run install,
// restart the local stack) so unit tests can exercise the flag matrix and
// version branches without HTTP / disk / signals.
type fetchFunc func(ctx context.Context, installedVersion string) (*update.Release, error)
type installFunc func(ctx context.Context, plan *update.Plan) error
type stackRestartFunc func(ctx context.Context, installedExecutable string, stdout, stderr io.Writer) int

func runUpdateCore(ctx context.Context, opts *updateOptions, fetch fetchFunc, doInstall installFunc, restart stackRestartFunc) int {
	// TTY ambiguity gate: in non-interactive mode without an explicit
	// restart decision, refuse to install. Silent default-to-N would
	// be a footgun for systemd timers expecting auto-restart. The
	// `--check` flag is a query, not an install, so it is exempt.
	if !opts.check && !opts.isTTY && !opts.restart && !opts.noRestart {
		fmt.Fprintf(opts.err, "%s update: ambiguous in non-interactive mode — pass --restart or --no-restart\n", productidentity.Executable)
		return 2
	}

	installed := normalizeVersion(opts.installedVersion)
	rel, err := fetch(ctx, installed)
	if err != nil {
		// A line that is no longer released drops off GitHub's list of the
		// newest releases. That is not a network failure, and it is the case
		// where the user most needs to hear about the newer line.
		if lineErr, ok := errors.AsType[*update.NoReleaseOnMajorError](err); ok {
			fmt.Fprintf(opts.err, "%s update: no %s release is listed among the newest releases, so this command has nothing to install\n", productidentity.Executable, lineErr.Major)
			renderNewerMajor(opts.out, lineErr.NewerMajor)
			return 1
		}
		fmt.Fprintf(opts.err, "%s update: could not reach GitHub releases API: %v\n", productidentity.Executable, err)
		return 1
	}

	// Printed last on every outcome, a failed install included.
	defer renderNewerMajor(opts.out, rel.NewerMajor)

	latest := normalizeVersion(rel.TagName)

	// The shared decision treats git-describe ahead/dirty builds as
	// incomparable. Plain semver would rank vX.Y.Z-N-gSHA below vX.Y.Z and
	// silently turn a stable update check into a development-build downgrade.
	availability := update.EvaluateAvailability(installed, latest)
	// --force remains the explicit operator override for recovery or a
	// deliberate replacement of an incomparable local build.
	needsInstall := opts.force || availability.Available

	if opts.check {
		renderCheck(opts.out, availability, needsInstall, opts.force)
		return 0
	}

	if !needsInstall {
		renderNoInstall(opts.out, availability)
		return 0
	}

	// Confirm the platform has an asset before fetching anything.
	if _, _, ok := rel.AssetForHost(); !ok {
		fmt.Fprintf(opts.err, "%s update: no release asset for %s/%s on %s\n", productidentity.Executable, runtime.GOOS, runtime.GOARCH, latest)
		return 1
	}
	plan, err := update.PlanFor(rel)
	if err != nil {
		fmt.Fprintf(opts.err, "%s update: %v\n", productidentity.Executable, err)
		return 1
	}

	fmt.Fprintf(opts.out, "%s update: installing %s -> %s\n", productidentity.Executable, latest, plan.DestPath)
	if err := doInstall(ctx, plan); err != nil {
		if errors.Is(err, update.ErrInstallInProgress) {
			fmt.Fprintf(opts.err, "%s update: another Canary update is already running\n", productidentity.Executable)
			return 1
		}
		fmt.Fprintf(opts.err, "%s update: install failed: %v\n", productidentity.Executable, err)
		return 1
	}
	fmt.Fprintf(opts.out, "%s update: installed %s at %s\n", productidentity.Executable, latest, plan.DestPath)

	// Local stack restart decision. This deliberately reuses the canonical
	// app-first restart path: a running app must be on the newly-installed
	// binary before the daemon is stopped and started.
	doRestart := opts.restart
	if !opts.restart && !opts.noRestart && opts.isTTY {
		doRestart = promptRestart(opts.in, opts.out)
	}

	if doRestart {
		fmt.Fprintf(opts.out, "%s update: restarting the local app/daemon stack (app first)\n", productidentity.Executable)
		if restart == nil {
			fmt.Fprintf(opts.err, "%s update: restart adapter unavailable\n", productidentity.Executable)
			return 1
		}
		if exit := restart(ctx, plan.DestPath, opts.out, opts.err); exit != 0 {
			fmt.Fprintf(opts.err, "%s update: stack restart failed; app and daemon stages are ordered but non-atomic, and successful earlier stages are not rolled back (follow the failed stage’s recovery instructions)\n", productidentity.Executable)
			return exit
		}
		fmt.Fprintf(opts.out, "%s update: requested restart stages completed; previously stopped processes remain stopped\n", productidentity.Executable)
		return 0
	}

	fmt.Fprintf(opts.out, "%s update: app and daemon were not restarted; run `%s restart` to move running processes to the installed binary\n", productidentity.Executable, productidentity.Executable)
	return 0
}

// promptRestart reads stdin for a [Y/n] response. Defaults to Y on
// enter. EOF without a response is cancellation, never approval.
func promptRestart(in io.Reader, out io.Writer) bool {
	fmt.Fprint(out, "Restart the local app/daemon stack now? [Y/n] ")
	br := bufio.NewReader(in)
	line, err := br.ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		// No response was supplied.
		return false
	}
	line = strings.TrimSpace(strings.ToLower(line))
	if line == "" || line == "y" || line == "yes" {
		return true
	}
	return false
}

// renderCheck prints the dry-run summary. Exit code per design
// (open-decision #1): 0 on already-latest, 0 on update-available
// (informational), non-zero only on actual fetch failures. So
// `canary update --check && canary update` is the idiomatic confirm-then-
// install pattern.
func renderCheck(w io.Writer, availability update.Availability, needsInstall bool, forced bool) {
	installed := availability.InstalledVersion
	latest := availability.LatestVersion
	switch {
	case forced:
		fmt.Fprintf(w, "installed: %s\nlatest:    %s\n--force was set; `%s update` would re-install %s\n", installed, latest, productidentity.Executable, latest)
	case needsInstall:
		fmt.Fprintf(w, "installed: %s\nlatest:    %s\n`%s update` would install %s\n", installed, latest, productidentity.Executable, latest)
	default:
		fmt.Fprintf(w, "installed: %s\nlatest:    %s\n", installed, latest)
		renderNoInstall(w, availability)
	}
}

func renderNoInstall(w io.Writer, availability update.Availability) {
	switch availability.State {
	case update.AvailabilityDevelopmentBuild, update.AvailabilityInvalidVersion:
		fmt.Fprintf(w, "%s update: %s is a development or unversioned build; stable release ordering is not provable, so no update is offered (latest is %s; use --force only for an intentional replacement)\n", productidentity.Executable, availability.InstalledVersion, availability.LatestVersion)
	case update.AvailabilityNewerInstalled:
		fmt.Fprintf(w, "%s update: installed %s is newer than latest stable %s; refusing to downgrade\n", productidentity.Executable, availability.InstalledVersion, availability.LatestVersion)
	case update.AvailabilityDifferentMajor:
		fmt.Fprintf(w, "%s update: latest %s is on a different major from installed %s; refusing to cross major lines\n", productidentity.Executable, availability.LatestVersion, availability.InstalledVersion)
	default:
		fmt.Fprintf(w, "%s update: already on %s (latest is %s)\n", productidentity.Executable, availability.InstalledVersion, availability.LatestVersion)
	}
}

// majorUpdateGuideURL is where renderNewerMajor sends a user who wants the
// newer major line. Released binaries on an older line keep this address for
// good, so the section it names must stay on the Updating page.
const majorUpdateGuideURL = "https://osauer.dev/canary/docs/start/updating.html#moving-to-a-new-major-version"

// renderNewerMajor names a stable release on a later major line. This command
// stays on the installed major, so without this line a user on an older line
// is told they are current and never learns that a newer line exists.
func renderNewerMajor(w io.Writer, newerMajor string) {
	if newerMajor == "" {
		return
	}
	fmt.Fprintf(w, "%s update: %s is available as a new major version. This command stays on the installed major version; to move, install Canary again: %s\n", productidentity.Executable, newerMajor, majorUpdateGuideURL)
}

// normalizeVersion canonicalises a version string so semver comparison
// works regardless of whether the source ("dev", "0.32.0", "v0.32.0")
// included the v prefix. "dev" and the empty string stay as-is;
// update.EvaluateAvailability classifies them as development builds.
func normalizeVersion(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || v == "dev" {
		return v
	}
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	return v
}

// isStdinTTY requires terminal ioctls to succeed; character devices such as
// /dev/null cannot grant human origin or interactive restart approval.
func isStdinTTY(in io.Reader) bool {
	f, ok := in.(*os.File)
	return ok && isTerminalFD(int(f.Fd()))
}

// --- production adapters (thin shims so runUpdateCore stays pure). ---

func fetchLatestReleaseAdapter(ctx context.Context, installedVersion string) (*update.Release, error) {
	return update.FetchLatestRelease(ctx, installedVersion)
}

func runInstallAdapter(ctx context.Context, plan *update.Plan) error {
	return update.RunInstall(ctx, plan)
}

func restartInstalledStackAdapter(ctx context.Context, installedExecutable string, stdout, stderr io.Writer) int {
	return restartInstalledStackAdapterUsing(ctx, installedExecutable, stdout, stderr, productionDaemonRestartDepsForExecutable, productionAppRestartDepsForExecutable)
}

type daemonRestartDepsFactory func(string) restartDeps
type appRestartDepsFactory func(string) appRestartDeps

func restartInstalledStackAdapterUsing(ctx context.Context, installedExecutable string, stdout, stderr io.Writer, daemonFactory daemonRestartDepsFactory, appFactory appRestartDepsFactory) int {
	opts := &restartOptions{
		timeout: restartDefaultTimeout,
		out:     stdout,
		err:     stderr,
	}
	return runRestartStackCore(ctx, opts, daemonFactory(installedExecutable), appFactory(installedExecutable), restartStackBehavior{startDaemonWhenMissing: false})
}

func renderTradingUpdateRefusal(out io.Writer) {
	fmt.Fprintln(out, "canary update: this trading build cannot use the standard read-only update channel; install the verified trading release archive or rebuild with make install. To deliberately switch to read-only, use the standard installer.")
}
