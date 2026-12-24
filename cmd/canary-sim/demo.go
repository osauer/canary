// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon"
	"github.com/osauer/canary/v5/internal/dial"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

const demoBanner = "SYNTHETIC DEMO — account U1234567 (twssim loopback, isolated from ~/.config/ibkr and ~/.local/state/ibkr)"

const subcommandUsage = `Turnkey synthetic demo commands (no TWS/Gateway or ~/.config/ibkr required):
  canary-sim demo [--json]     boot showcase stack, run CLI showcase tour, clean up
  canary-sim exec <args...>    boot showcase stack, run canary <args...>, clean up
  canary-sim mcp [flags]       boot silent showcase stack and bridge stdio to canary mcp`

type stackOptions struct {
	dir       string
	tempPref  string
	listen    string
	bookPath  string
	preset    string
	session   string
	ephemeral bool
	seedDemo  bool
}

type savedEnvVar struct {
	key, val string
	had      bool
}

type managedStack struct {
	stack     stack
	book      *twssim.Book
	sim       *twssim.Server
	ctl       net.Listener
	frames    *os.File
	logFile   *os.File
	srv       *daemon.Server
	srvDone   chan error
	cancel    context.CancelFunc
	savedEnv  []savedEnvVar
	ephemeral bool
}

func startManagedStack(opts stackOptions) (*managedStack, error) {
	if opts.preset == "" {
		opts.preset = "default"
	}
	if opts.preset != "default" && opts.preset != "showcase" {
		return nil, fmt.Errorf("unknown -preset %q (expected default or showcase)", opts.preset)
	}
	if opts.listen == "" {
		opts.listen = "127.0.0.1:0"
	}
	if opts.tempPref == "" {
		opts.tempPref = "canary-sim-"
	}

	operator := operatorSockets(os.Getenv)
	dir := opts.dir
	var err error
	if dir == "" {
		dir, err = os.MkdirTemp("/tmp", opts.tempPref)
	} else {
		dir, err = filepath.Abs(dir)
		if err == nil {
			err = os.MkdirAll(dir, 0o700)
		}
	}
	if err != nil {
		return nil, err
	}
	cleanupDirOnErr := opts.ephemeral || opts.dir == ""
	failCleanup := func(m *managedStack, err error) (*managedStack, error) {
		if m != nil {
			m.closeWithClean(cleanupDirOnErr)
		} else if cleanupDirOnErr {
			_ = os.RemoveAll(dir)
		}
		return nil, err
	}

	s := newStack(dir)
	frames, err := os.OpenFile(filepath.Join(dir, "twssim-frames.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return failCleanup(nil, err)
	}

	now := time.Now()
	var book *twssim.Book
	switch {
	case opts.bookPath != "":
		if book, err = twssim.LoadBook(opts.bookPath); err != nil {
			_ = frames.Close()
			return failCleanup(nil, err)
		}
	case opts.preset == "showcase":
		book = twssim.ShowcaseBook(now)
	default:
		book = twssim.FuturesBook(now)
	}

	sim, err := twssim.Listen(twssim.Options{Listen: opts.listen, Book: book, Recorder: &twssim.Recorder{Sink: frames}})
	if err != nil {
		_ = frames.Close()
		return failCleanup(nil, err)
	}

	m := &managedStack{
		stack:     s,
		book:      book,
		sim:       sim,
		frames:    frames,
		ephemeral: opts.ephemeral,
	}

	if err := checkIsolation(s, operator, "127.0.0.1", sim.Port()); err != nil {
		return failCleanup(m, err)
	}

	for name, cal := range twssim.CalendarMarkets() {
		session, serr := marketcal.New().SessionAt(marketcal.Market(cal), now)
		sim.SetSession(name, serr == nil && session.IsOpen)
	}
	if opts.preset == "showcase" {
		if err := sim.SimulateSession("us_equity", now, "open"); err != nil {
			return failCleanup(m, err)
		}
		if err := sim.SimulateSession("us_options", now, "open"); err != nil {
			return failCleanup(m, err)
		}
	}
	if spec := strings.Fields(opts.session); len(spec) > 0 {
		if len(spec) < 2 {
			return failCleanup(m, errors.New(`-session needs a market and its hours, as in "us_equity open"`))
		}
		if err := sim.SimulateSession(spec[0], now, spec[1:]...); err != nil {
			return failCleanup(m, fmt.Errorf("-session: %w", err))
		}
	}

	ctl, err := net.Listen("unix", filepath.Join(dir, "ctl.sock"))
	if err != nil {
		return failCleanup(m, err)
	}
	m.ctl = ctl
	go serveControl(ctl, sim)

	// The in-process daemon takes the preset from the environment (see
	// envSimPreset in internal/daemon); set here so a -preset flag reaches it.
	prevPreset, hadPreset := os.LookupEnv("CANARY_SIM_PRESET")
	m.savedEnv = append(m.savedEnv, savedEnvVar{key: "CANARY_SIM_PRESET", val: prevPreset, had: hadPreset})
	if err := os.Setenv("CANARY_SIM_PRESET", opts.preset); err != nil {
		return failCleanup(m, err)
	}
	for _, entry := range s.env {
		key, value, _ := strings.Cut(entry, "=")
		prev, had := os.LookupEnv(key)
		m.savedEnv = append(m.savedEnv, savedEnvVar{key: key, val: prev, had: had})
		if err := os.Setenv(key, value); err != nil {
			return failCleanup(m, err)
		}
		if strings.HasPrefix(key, "XDG_") || key == "HOME" {
			if err := os.MkdirAll(value, 0o700); err != nil {
				return failCleanup(m, err)
			}
		}
	}

	cfgText := fmt.Sprintf("# canary-sim: the simulated broker. A CLI that autospawns a daemon from this\n# file reaches only this port.\n[gateway]\nhost = \"127.0.0.1\"\nport = %d\nclient_id = 15\naccount = %q\ntls = false\n\n[trading]\nmode = \"live\"\n\n[cash_ledger]\nurl = \"http://127.0.0.1:1/v1/api\"\n", sim.Port(), book.Account())
	if err := os.WriteFile(s.config, []byte(cfgText), 0o600); err != nil {
		return failCleanup(m, err)
	}
	if err := daemon.WriteSimulatorPolicies(config.PolicyDir(), book.Base()); err != nil {
		return failCleanup(m, err)
	}
	if opts.seedDemo || opts.preset == "showcase" {
		stmtDir := filepath.Join(dir, "state", "ibkr", "statements")
		if err := os.MkdirAll(stmtDir, 0o700); err != nil {
			return failCleanup(m, err)
		}
		xmlText := buildShowcaseFlexXML(book.Account(), now)
		if err := os.WriteFile(filepath.Join(stmtDir, "flex-showcase.xml"), []byte(xmlText), 0o600); err != nil {
			return failCleanup(m, err)
		}
	}

	cfg, issues, err := config.LoadForDaemon(s.config)
	if err != nil {
		return failCleanup(m, err)
	}
	resolved, err := cfg.Resolve()
	if err != nil {
		return failCleanup(m, err)
	}
	resolved.Daemon.SetIdleTimeout(0)

	logFile, err := os.OpenFile(s.log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return failCleanup(m, err)
	}
	m.logFile = logFile

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	m.cancel = cancel
	m.srv = daemon.New(daemon.Options{
		Config: resolved, SocketPath: s.socket, Version: buildVersion(),
		Logger:              daemon.NewLogger(logFile, resolved.Daemon.LogLevel),
		DisableMacroSources: true, ConfigIssues: issues, Simulator: true,
	})
	m.srvDone = make(chan error, 1)
	go func() { m.srvDone <- m.srv.Start(ctx) }()
	return m, nil
}

func (m *managedStack) close() {
	if m == nil {
		return
	}
	m.closeWithClean(m.ephemeral)
}

func (m *managedStack) closeWithClean(removeDir bool) {
	if m == nil {
		return
	}
	if m.cancel != nil {
		m.cancel()
	}
	if m.srv != nil {
		m.srv.Stop()
	}
	if m.srvDone != nil {
		select {
		case <-m.srvDone:
		case <-time.After(10 * time.Second):
		}
	}
	if m.ctl != nil {
		_ = m.ctl.Close()
	}
	if m.sim != nil {
		m.sim.Close()
	}
	if m.logFile != nil {
		_ = m.logFile.Close()
	}
	if m.frames != nil {
		_ = m.frames.Close()
	}
	for _, s := range slices.Backward(m.savedEnv) {
		if s.had {
			_ = os.Setenv(s.key, s.val)
		} else {
			_ = os.Unsetenv(s.key)
		}
	}
	if removeDir && m.stack.dir != "" {
		_ = os.RemoveAll(m.stack.dir)
	}
}

func (m *managedStack) waitReady(ctx context.Context, showcase bool) error {
	deadline := time.Now().Add(45 * time.Second)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		select {
		case err := <-m.srvDone:
			m.srvDone = nil
			if err != nil {
				return fmt.Errorf("daemon exited early: %w", err)
			}
			return errors.New("daemon stopped before becoming ready")
		default:
		}
		if err := m.probeReady(ctx, showcase); err == nil {
			return nil
		} else if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for demo daemon readiness: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func (m *managedStack) probeReady(ctx context.Context, showcase bool) error {
	conn, err := dial.Connect(m.stack.socket)
	if err != nil {
		return err
	}
	defer conn.Close()

	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	var health rpc.HealthResult
	if err := rpc.Call(callCtx, conn, api.StatusHealth, rpc.HealthParams{}, &health); err != nil {
		return err
	}
	if !health.Connected || !strings.EqualFold(health.ConnectedAccount, m.book.Account()) {
		return fmt.Errorf("broker session not ready (connected=%v account=%q)", health.Connected, health.ConnectedAccount)
	}
	if !showcase {
		return nil
	}

	var rules rpc.RulesResult
	if err := rpc.Call(callCtx, conn, api.RulesSnapshot, rpc.RulesSnapshotParams{}, &rules); err != nil {
		return err
	}
	if len(rules.Rules) == 0 {
		return errors.New("rulebook not evaluated yet")
	}

	var regime rpc.RegimeSnapshotResult
	if err := rpc.Call(callCtx, conn, api.RegimeSnapshot, rpc.RegimeSnapshotParams{}, &regime); err != nil {
		return err
	}
	if regime.Composite.Verdict == "" {
		return errors.New("regime snapshot not ready yet")
	}

	var edge rpc.EdgeResult
	if err := rpc.Call(callCtx, conn, api.EdgeSnapshot, rpc.EdgeSnapshotParams{}, &edge); err != nil {
		return err
	}
	if edge.State == "" || edge.State == rpc.EdgeStateBackfilling {
		return fmt.Errorf("edge still backfilling (%s)", edge.State)
	}

	var props rpc.TradeProposalSnapshot
	if err := rpc.Call(callCtx, conn, api.TradeProposalsSnapshot, rpc.TradeProposalSnapshotParams{}, &props); err != nil || len(props.Proposals) == 0 {
		if rerr := rpc.Call(callCtx, conn, api.TradeProposalsRefresh, rpc.TradeProposalRefreshParams{}, &props); rerr != nil {
			return rerr
		}
	}
	return nil
}

// canaryRunner invokes the real canary CLI binary without embedding it or
// letting cmd/canary import twssim.
type canaryRunner struct {
	bin     string
	baseArg []string
	workDir string
}

func resolveCanaryRunner(stackDir string) (*canaryRunner, error) {
	// docgen:env CANARY_BIN | Override the `canary` CLI binary path executed by `canary-sim demo`, `exec`, and `mcp`.
	if v := strings.TrimSpace(os.Getenv("CANARY_BIN")); v != "" {
		if isExecutableFile(v) {
			return &canaryRunner{bin: v}, nil
		}
		return nil, fmt.Errorf("CANARY_BIN=%q is not an executable file", v)
	}
	if exe, err := os.Executable(); err == nil {
		for _, candidate := range []string{
			filepath.Join(filepath.Dir(exe), "canary"),
			filepath.Join(filepath.Dir(exe), "bin", "canary"),
			filepath.Join(filepath.Dir(exe), "..", "bin", "canary"),
		} {
			if isExecutableFile(candidate) {
				return &canaryRunner{bin: candidate}, nil
			}
		}
	}
	// Inside a checkout the simulator proves that checkout. An installed canary,
	// or one built earlier into bin/, can be another version and would answer
	// for it unnoticed.
	if repoRoot := findCanaryRepoRoot(); repoRoot != "" {
		built := filepath.Join(stackDir, "canary")
		cmd := exec.Command("go", "build", "-o", built, "./cmd/canary")
		cmd.Dir = repoRoot
		var buildOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &buildOut, &buildOut
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("build ./cmd/canary: %w\n%s", err, buildOut.String())
		}
		return &canaryRunner{bin: built}, nil
	}
	if pathBin, err := exec.LookPath("canary"); err == nil && isExecutableFile(pathBin) {
		return &canaryRunner{bin: pathBin}, nil
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Path != "" {
		ver := bi.Main.Version
		if ver == "" || ver == "(devel)" {
			ver = "latest"
		}
		return &canaryRunner{bin: "go", baseArg: []string{"run", bi.Main.Path + "/cmd/canary@" + ver}}, nil
	}
	return nil, errors.New("could not locate canary binary (set CANARY_BIN or add canary to PATH)")
}

func findCanaryRepoRoot() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for {
		modPath := filepath.Join(dir, "go.mod")
		cmdPath := filepath.Join(dir, "cmd", "canary", "main.go")
		if data, err := os.ReadFile(modPath); err == nil {
			if strings.Contains(string(data), "module github.com/osauer/canary/v5") {
				if _, err := os.Stat(cmdPath); err == nil {
					return dir
				}
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}

func (r *canaryRunner) command(ctx context.Context, m *managedStack, args ...string) *exec.Cmd {
	fullArgs := append(append([]string(nil), r.baseArg...), args...)
	cmd := exec.CommandContext(ctx, r.bin, fullArgs...)
	if r.workDir != "" {
		cmd.Dir = r.workDir
	}
	cmd.Env = m.childEnv()
	return cmd
}

func (m *managedStack) childEnv() []string {
	override := map[string]string{}
	for _, entry := range m.stack.env {
		k, v, _ := strings.Cut(entry, "=")
		override[k] = v
	}
	env := make([]string, 0, len(os.Environ())+len(m.stack.env))
	for _, entry := range os.Environ() {
		k, _, _ := strings.Cut(entry, "=")
		// Nothing of the caller's Canary environment reaches the child: an
		// exported app address or app state directory would point a command
		// run here at the real installation's port or pairing state.
		if _, skip := override[k]; skip || strings.HasPrefix(k, "CANARY_") || strings.HasPrefix(k, "IBKR_") {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, m.stack.env...)
	return env
}

func runDemo(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("canary-sim demo", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		fmt.Fprintln(stderr, "canary-sim demo [--json] [-book FILE] [-keep]: run a turnkey showcase tour against the isolated simulator stack")
		flags.PrintDefaults()
	}
	jsonOut := flags.Bool("json", false, "output structured JSON from the live CLI tour instead of human text")
	bookPath := flags.String("book", "", "override JSON book file (default: curated showcase book)")
	preset := flags.String("preset", "showcase", "book and regime preset (showcase or default)")
	keep := flags.Bool("keep", false, "keep the temporary /tmp/canary-demo-* directory after exit")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	m, err := startManagedStack(stackOptions{
		tempPref:  "canary-demo-",
		bookPath:  *bookPath,
		preset:    *preset,
		ephemeral: !*keep,
		seedDemo:  *preset == "showcase",
	})
	if err != nil {
		fmt.Fprintln(stderr, "canary-sim demo:", err)
		return 1
	}
	defer m.close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := m.waitReady(ctx, *preset == "showcase"); err != nil {
		fmt.Fprintln(stderr, "canary-sim demo:", err)
		return 1
	}
	runner, err := resolveCanaryRunner(m.stack.dir)
	if err != nil {
		fmt.Fprintln(stderr, "canary-sim demo:", err)
		return 1
	}

	tour := []struct {
		key   string
		title string
		args  []string
	}{
		{key: "brief", title: "Daily Brief", args: []string{"brief"}},
		{key: "positions", title: "Positions & Multi-Currency Cash", args: []string{"positions"}},
		{key: "rules", title: "Rulebook Evaluation", args: []string{"rules"}},
		{key: "proposals", title: "Actionable Proposals", args: []string{"proposals", "list"}},
		{key: "regime", title: "Macro & Vol Regime", args: []string{"regime"}},
		{key: "edge", title: "Post-Trade Edge Review", args: []string{"edge"}},
		{key: "recon", title: "Statement Reconciliation", args: []string{"recon"}},
	}

	if *jsonOut {
		payload := struct {
			Demo    bool                       `json:"demo"`
			Account string                     `json:"account"`
			Banner  string                     `json:"banner"`
			Preset  string                     `json:"preset"`
			Dir     string                     `json:"dir,omitempty"`
			Tour    map[string]json.RawMessage `json:"tour"`
		}{
			Demo:    true,
			Account: m.book.Account(),
			Banner:  demoBanner,
			Preset:  *preset,
			Tour:    make(map[string]json.RawMessage, len(tour)),
		}
		if *keep {
			payload.Dir = m.stack.dir
		}
		for _, step := range tour {
			var out, errBuf bytes.Buffer
			cmd := runner.command(ctx, m, append(append([]string(nil), step.args...), "--json")...)
			cmd.Stdout, cmd.Stderr = &out, &errBuf
			if runErr := cmd.Run(); runErr != nil {
				fmt.Fprintf(stderr, "canary-sim demo: canary %s --json failed: %v\n%s", strings.Join(step.args, " "), runErr, errBuf.String())
				return 1
			}
			raw := bytes.TrimSpace(out.Bytes())
			if !json.Valid(raw) {
				fmt.Fprintf(stderr, "canary-sim demo: invalid JSON from canary %s --json\n", strings.Join(step.args, " "))
				return 1
			}
			payload.Tour[step.key] = raw
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(payload); err != nil {
			fmt.Fprintln(stderr, "canary-sim demo:", err)
			return 1
		}
		return 0
	}

	fmt.Fprintln(stdout, demoBanner)
	if *keep {
		fmt.Fprintf(stdout, "Stack directory kept at: %s\n", m.stack.dir)
	}
	for _, step := range tour {
		fmt.Fprintf(stdout, "\n=== %s (`canary %s`) ===\n", step.title, strings.Join(step.args, " "))
		cmd := runner.command(ctx, m, step.args...)
		cmd.Stdout, cmd.Stderr = stdout, stderr
		if runErr := cmd.Run(); runErr != nil {
			fmt.Fprintf(stderr, "canary-sim demo: canary %s exited with error: %v\n", strings.Join(step.args, " "), runErr)
			return 1
		}
	}
	fmt.Fprintf(stdout, "\nTry individual commands or MCP without TWS:\n")
	fmt.Fprintf(stdout, "  canary-sim exec brief\n")
	fmt.Fprintf(stdout, "  canary-sim exec rules --json\n")
	fmt.Fprintf(stdout, "  canary-sim exec edge\n")
	fmt.Fprintf(stdout, "  canary-sim mcp\n")
	return 0
}

func runExec(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintln(stderr, "canary-sim exec <canary-args...>: run any canary CLI command against an ephemeral showcase simulator stack")
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	// docgen:env CANARY_SIM_PRESET | Simulator preset (`showcase` or `default`) for `canary-sim exec`; canary-sim also sets it for the simulated daemon it starts, which reads it only in simulator mode.
	preset := strings.TrimSpace(os.Getenv("CANARY_SIM_PRESET"))
	if preset == "" {
		preset = "showcase"
	}
	// docgen:env CANARY_SIM_BOOK | Override the JSON simulator book file path used by `canary-sim exec`.
	bookPath := strings.TrimSpace(os.Getenv("CANARY_SIM_BOOK"))
	m, err := startManagedStack(stackOptions{
		tempPref:  "canary-demo-",
		bookPath:  bookPath,
		preset:    preset,
		ephemeral: true,
		seedDemo:  preset == "showcase",
	})
	if err != nil {
		fmt.Fprintln(stderr, "canary-sim exec:", err)
		return 1
	}
	defer m.close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := m.waitReady(ctx, preset == "showcase"); err != nil {
		fmt.Fprintln(stderr, "canary-sim exec:", err)
		return 1
	}
	runner, err := resolveCanaryRunner(m.stack.dir)
	if err != nil {
		fmt.Fprintln(stderr, "canary-sim exec:", err)
		return 1
	}
	// On stderr, so --json output stays parseable: figures shown without the
	// tour's banner would otherwise carry nothing that says they are invented.
	fmt.Fprintln(stderr, demoBanner)
	cmd := runner.command(ctx, m, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	if err := cmd.Run(); err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			return exitErr.ExitCode()
		}
		fmt.Fprintln(stderr, "canary-sim exec:", err)
		return 1
	}
	return 0
}

func runMCP(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("canary-sim mcp", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		fmt.Fprintln(stderr, "canary-sim mcp [--profile full|monitor] [-book FILE]: serve canary mcp over stdio backed by an ephemeral showcase simulator")
		flags.PrintDefaults()
	}
	profile := flags.String("profile", "", "MCP tool profile forwarded to `canary mcp --profile` (full or monitor)")
	bookPath := flags.String("book", "", "override JSON book file (default: curated showcase book)")
	preset := flags.String("preset", "showcase", "book and regime preset (showcase or default)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	m, err := startManagedStack(stackOptions{
		tempPref:  "canary-demo-",
		bookPath:  *bookPath,
		preset:    *preset,
		ephemeral: true,
		seedDemo:  *preset == "showcase",
	})
	if err != nil {
		fmt.Fprintln(stderr, "canary-sim mcp:", err)
		return 1
	}
	defer m.close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := m.waitReady(ctx, *preset == "showcase"); err != nil {
		fmt.Fprintln(stderr, "canary-sim mcp:", err)
		return 1
	}
	runner, err := resolveCanaryRunner(m.stack.dir)
	if err != nil {
		fmt.Fprintln(stderr, "canary-sim mcp:", err)
		return 1
	}
	mcpArgs := []string{"mcp"}
	if *profile != "" {
		mcpArgs = append(mcpArgs, "--profile", *profile)
	}
	mcpArgs = append(mcpArgs, flags.Args()...)
	fmt.Fprintln(stderr, demoBanner)
	cmd := runner.command(ctx, m, mcpArgs...)
	// Keep stdout dedicated strictly to JSON-RPC frames from `canary mcp`.
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	if err := cmd.Run(); err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			return exitErr.ExitCode()
		}
		if ctx.Err() != nil {
			return 0
		}
		fmt.Fprintln(stderr, "canary-sim mcp:", err)
		return 1
	}
	return 0
}

func buildShowcaseFlexXML(account string, now time.Time) string {
	weekdayAt := func(daysAgo int) time.Time {
		d := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -daysAgo)
		for d.Weekday() == time.Saturday || d.Weekday() == time.Sunday {
			d = d.AddDate(0, 0, -1)
		}
		return d
	}
	ymd := func(d time.Time) string { return d.Format("20060102") }

	fromDay := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -240)
	toDay := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	genDay := now.UTC().Truncate(24 * time.Hour)

	dSYNAOpen := weekdayAt(115)
	dSYNAAdd := weekdayAt(72)
	dSYNATrim := weekdayAt(42)

	dSYNBOpen := weekdayAt(75)
	dSYNBAdd := weekdayAt(58)
	dSYNBClose := weekdayAt(38)

	dSYNCOpen := weekdayAt(68)
	dSYNCClose := weekdayAt(44)

	dSYNDOpen := weekdayAt(60)
	dSYNDClose := weekdayAt(39)

	dOptExp := weekdayAt(45)
	dOptOpen := weekdayAt(70)
	optSym := fmt.Sprintf("SYNA  %sP00045000", dOptExp.Format("060102"))

	dTransfer := weekdayAt(80)
	dDividend := weekdayAt(30)

	return fmt.Sprintf(`<FlexQueryResponse><FlexStatements><FlexStatement accountId=%q fromDate="%s" toDate="%s" whenGenerated="%s;010000">
<Trades>
<Trade accountId=%q assetCategory="STK" currency="USD" fxRateToBase="1" symbol="SYNA" conid="900001" underlyingConid="0" underlyingSymbol="" multiplier="1" tradeID="t-syna-open" ibOrderID="o-syna-open" ibExecID="e-syna-open" transactionID="x-syna-open" dateTime="%s;150000" tradeDate="%s" tradeTime="150000" buySell="BUY" quantity="300" tradePrice="42.50" proceeds="-12750" ibCommission="-1.5" ibCommissionCurrency="USD" taxes="0" openCloseIndicator="O" cost="12751.5" fifoPnlRealized="0" mtmPnl="0" closePrice="42.50" netCash="-12751.5" levelOfDetail="EXECUTION" />
<Trade accountId=%q assetCategory="STK" currency="USD" fxRateToBase="1" symbol="SYNA" conid="900001" underlyingConid="0" underlyingSymbol="" multiplier="1" tradeID="t-syna-add" ibOrderID="o-syna-add" ibExecID="e-syna-add" transactionID="x-syna-add" dateTime="%s;150000" tradeDate="%s" tradeTime="150000" buySell="BUY" quantity="200" tradePrice="44.00" proceeds="-8800" ibCommission="-1" ibCommissionCurrency="USD" taxes="0" openCloseIndicator="O" cost="8801" fifoPnlRealized="0" mtmPnl="0" closePrice="44.00" netCash="-8801" levelOfDetail="EXECUTION" />
<Trade accountId=%q assetCategory="STK" currency="USD" fxRateToBase="1" symbol="SYNA" conid="900001" underlyingConid="0" underlyingSymbol="" multiplier="1" tradeID="t-syna-trim" ibOrderID="o-syna-trim" ibExecID="e-syna-trim" transactionID="x-syna-trim" dateTime="%s;150000" tradeDate="%s" tradeTime="150000" buySell="SELL" quantity="150" tradePrice="48.20" proceeds="7230" ibCommission="-1" ibCommissionCurrency="USD" taxes="0" openCloseIndicator="C" cost="0" fifoPnlRealized="855" mtmPnl="0" closePrice="48.20" netCash="7229" levelOfDetail="EXECUTION" />
<Trade accountId=%q assetCategory="STK" currency="USD" fxRateToBase="1" symbol="SYNB" conid="900002" underlyingConid="0" underlyingSymbol="" multiplier="1" tradeID="t-synb-open" ibOrderID="o-synb-open" ibExecID="e-synb-open" transactionID="x-synb-open" dateTime="%s;150000" tradeDate="%s" tradeTime="150000" buySell="BUY" quantity="100" tradePrice="109.00" proceeds="-10900" ibCommission="-1" ibCommissionCurrency="USD" taxes="0" openCloseIndicator="O" cost="10901" fifoPnlRealized="0" mtmPnl="0" closePrice="109.00" netCash="-10901" levelOfDetail="EXECUTION" />
<Trade accountId=%q assetCategory="STK" currency="USD" fxRateToBase="1" symbol="SYNB" conid="900002" underlyingConid="0" underlyingSymbol="" multiplier="1" tradeID="t-synb-add" ibOrderID="o-synb-add" ibExecID="e-synb-add" transactionID="x-synb-add" dateTime="%s;150000" tradeDate="%s" tradeTime="150000" buySell="BUY" quantity="50" tradePrice="112.50" proceeds="-5625" ibCommission="-1" ibCommissionCurrency="USD" taxes="0" openCloseIndicator="O" cost="5626" fifoPnlRealized="0" mtmPnl="0" closePrice="112.50" netCash="-5626" levelOfDetail="EXECUTION" />
<Trade accountId=%q assetCategory="STK" currency="USD" fxRateToBase="1" symbol="SYNB" conid="900002" underlyingConid="0" underlyingSymbol="" multiplier="1" tradeID="t-synb-close" ibOrderID="o-synb-close" ibExecID="e-synb-close" transactionID="x-synb-close" dateTime="%s;150000" tradeDate="%s" tradeTime="150000" buySell="SELL" quantity="150" tradePrice="117.40" proceeds="17610" ibCommission="-1" ibCommissionCurrency="USD" taxes="0" openCloseIndicator="C" cost="0" fifoPnlRealized="1085" mtmPnl="0" closePrice="117.40" netCash="17609" levelOfDetail="EXECUTION" />
<Trade accountId=%q assetCategory="STK" currency="USD" fxRateToBase="1" symbol="SYNC" conid="900003" underlyingConid="0" underlyingSymbol="" multiplier="1" tradeID="t-sync-open" ibOrderID="o-sync-open" ibExecID="e-sync-open" transactionID="x-sync-open" dateTime="%s;150000" tradeDate="%s" tradeTime="150000" buySell="BUY" quantity="200" tradePrice="34.50" proceeds="-6900" ibCommission="-1" ibCommissionCurrency="USD" taxes="0" openCloseIndicator="O" cost="6901" fifoPnlRealized="0" mtmPnl="0" closePrice="34.50" netCash="-6901" levelOfDetail="EXECUTION" />
<Trade accountId=%q assetCategory="STK" currency="USD" fxRateToBase="1" symbol="SYNC" conid="900003" underlyingConid="0" underlyingSymbol="" multiplier="1" tradeID="t-sync-close" ibOrderID="o-sync-close" ibExecID="e-sync-close" transactionID="x-sync-close" dateTime="%s;150000" tradeDate="%s" tradeTime="150000" buySell="SELL" quantity="200" tradePrice="31.80" proceeds="6360" ibCommission="-1" ibCommissionCurrency="USD" taxes="0" openCloseIndicator="C" cost="0" fifoPnlRealized="-540" mtmPnl="0" closePrice="31.80" netCash="6359" levelOfDetail="EXECUTION" />
<Trade accountId=%q assetCategory="STK" currency="USD" fxRateToBase="1" symbol="SYND" conid="900004" underlyingConid="0" underlyingSymbol="" multiplier="1" tradeID="t-synd-open" ibOrderID="o-synd-open" ibExecID="e-synd-open" transactionID="x-synd-open" dateTime="%s;150000" tradeDate="%s" tradeTime="150000" buySell="BUY" quantity="80" tradePrice="72.00" proceeds="-5760" ibCommission="-1" ibCommissionCurrency="USD" taxes="0" openCloseIndicator="O" cost="5761" fifoPnlRealized="0" mtmPnl="0" closePrice="72.00" netCash="-5761" levelOfDetail="EXECUTION" />
<Trade accountId=%q assetCategory="STK" currency="USD" fxRateToBase="1" symbol="SYND" conid="900004" underlyingConid="0" underlyingSymbol="" multiplier="1" tradeID="t-synd-close" ibOrderID="o-synd-close" ibExecID="e-synd-close" transactionID="x-synd-close" dateTime="%s;150000" tradeDate="%s" tradeTime="150000" buySell="SELL" quantity="80" tradePrice="76.50" proceeds="6120" ibCommission="-1" ibCommissionCurrency="USD" taxes="0" openCloseIndicator="C" cost="0" fifoPnlRealized="360" mtmPnl="0" closePrice="76.50" netCash="6119" levelOfDetail="EXECUTION" />
<Trade accountId=%q assetCategory="OPT" currency="USD" fxRateToBase="1" symbol=%q conid="930901" underlyingConid="900001" underlyingSymbol="SYNA" multiplier="100" tradeID="t-syna-opt-open" ibOrderID="o-syna-opt-open" ibExecID="e-syna-opt-open" transactionID="x-syna-opt-open" dateTime="%s;150000" tradeDate="%s" tradeTime="150000" buySell="SELL" quantity="2" tradePrice="2.20" proceeds="440" ibCommission="-1.3" ibCommissionCurrency="USD" taxes="0" openCloseIndicator="O" cost="0" fifoPnlRealized="0" mtmPnl="0" closePrice="2.20" netCash="438.7" levelOfDetail="EXECUTION" />
</Trades>
<SecuritiesInfo>
<SecurityInfo assetCategory="STK" currency="USD" symbol="SYNA" description="SYNTHETIC A INC" conid="900001" underlyingConid="0" underlyingSymbol="" multiplier="1" strike="0" expiry="" putCall="" listingExchange="NASDAQ" />
<SecurityInfo assetCategory="STK" currency="USD" symbol="SYNB" description="SYNTHETIC B CORP" conid="900002" underlyingConid="0" underlyingSymbol="" multiplier="1" strike="0" expiry="" putCall="" listingExchange="NYSE" />
<SecurityInfo assetCategory="STK" currency="USD" symbol="SYNC" description="SYNTHETIC C CORP" conid="900003" underlyingConid="0" underlyingSymbol="" multiplier="1" strike="0" expiry="" putCall="" listingExchange="NASDAQ" />
<SecurityInfo assetCategory="STK" currency="USD" symbol="SYND" description="SYNTHETIC D INC" conid="900004" underlyingConid="0" underlyingSymbol="" multiplier="1" strike="0" expiry="" putCall="" listingExchange="NYSE" />
<SecurityInfo assetCategory="OPT" currency="USD" symbol=%q description="Synthetic SYNA put" conid="930901" underlyingConid="900001" underlyingSymbol="SYNA" multiplier="100" strike="45" expiry="%s" putCall="P" listingExchange="CBOE" />
</SecuritiesInfo>
<OpenPositions></OpenPositions>
<OptionEAE>
<OptionEAE accountId=%q assetCategory="OPT" currency="USD" fxRateToBase="1" symbol=%q conid="930901" underlyingConid="900001" underlyingSymbol="SYNA" date="%s" transactionType="Expiration" quantity="2" tradePrice="0" markPrice="0" proceeds="0" commisionsAndTax="0" costBasis="0" realizedPnl="440" mtmPnl="0" tradeID="oe-syna-opt" />
</OptionEAE>
<CorporateActions></CorporateActions>
<Transfers><Transfer accountId=%q assetCategory="CASH" currency="USD" fxRateToBase="1" symbol="USD" conid="0" date="%s" direction="IN" quantity="0" cashTransfer="15000" positionAmountInBase="0" transactionID="flow-showcase-1" /></Transfers>
<CashTransactions><CashTransaction transactionID="income-showcase-1" type="Dividends" currency="USD" fxRateToBase="1" amount="145" dateTime="%s;120000" settleDate="%s" description="Synthetic dividend distribution" /></CashTransactions>
<EquitySummaryInBase><EquitySummaryByReportDateInBase reportDate="%s" total="100000"/><EquitySummaryByReportDateInBase reportDate="%s" total="125200"/></EquitySummaryInBase>
<ConversionRates><ConversionRate dateTime="%s;000000" fromCurrency="USD" toCurrency="USD" rate="1" /><ConversionRate dateTime="%s;000000" fromCurrency="EUR" toCurrency="USD" rate="1.085" /><ConversionRate dateTime="%s;000000" fromCurrency="HKD" toCurrency="USD" rate="0.1282" /></ConversionRates>
</FlexStatement></FlexStatements></FlexQueryResponse>
`,
		account, ymd(fromDay), ymd(toDay), ymd(genDay),
		account, ymd(dSYNAOpen), ymd(dSYNAOpen),
		account, ymd(dSYNAAdd), ymd(dSYNAAdd),
		account, ymd(dSYNATrim), ymd(dSYNATrim),
		account, ymd(dSYNBOpen), ymd(dSYNBOpen),
		account, ymd(dSYNBAdd), ymd(dSYNBAdd),
		account, ymd(dSYNBClose), ymd(dSYNBClose),
		account, ymd(dSYNCOpen), ymd(dSYNCOpen),
		account, ymd(dSYNCClose), ymd(dSYNCClose),
		account, ymd(dSYNDOpen), ymd(dSYNDOpen),
		account, ymd(dSYNDClose), ymd(dSYNDClose),
		account, optSym, ymd(dOptOpen), ymd(dOptOpen),
		optSym, ymd(dOptExp),
		account, optSym, ymd(dOptExp),
		account, ymd(dTransfer),
		ymd(dDividend), ymd(dDividend),
		ymd(fromDay), ymd(toDay),
		ymd(toDay), ymd(toDay), ymd(toDay),
	)
}
