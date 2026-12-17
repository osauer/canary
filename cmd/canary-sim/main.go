// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Command canary-sim (build it with -tags trading to place orders) runs the real Canary daemon against the TWS simulator in
// pkg/ibkr/twssim, in live mode against a placeholder account (U1234567), inside one directory of its own: socket,
// config, log, policies, state and home. It prints the environment a caller
// sets to point the real canary CLI (or Desk) at it, then serves until a
// signal. It is not a release binary. It refuses to start when any path it
// would use lies outside its directory, when its socket is the operator's
// daemon socket, or when the broker port is one of IBKR's API ports, so it
// can never reach a live daemon, TWS or IB Gateway.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"

	"github.com/osauer/canary/v3/internal/discover"
	"github.com/osauer/canary/v3/pkg/ibkr/twssim"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// stack is one simulated desk's directory and the environment that names it.
type stack struct {
	dir, socket, config, log string
	env                      []string // KEY=value, in print order
}

func newStack(dir string) stack {
	s := stack{dir: dir, socket: filepath.Join(dir, "ibkr.sock"), config: filepath.Join(dir, "config.toml"), log: filepath.Join(dir, "ibkr-daemon.log")}
	s.env = []string{
		"CANARY_SOCKET=" + s.socket,
		"CANARY_CONFIG=" + s.config,
		"CANARY_LOG=" + s.log,
		"HOME=" + filepath.Join(dir, "home"),
		"XDG_CONFIG_HOME=" + filepath.Join(dir, "config"),
		"XDG_STATE_HOME=" + filepath.Join(dir, "state"),
		"XDG_CACHE_HOME=" + filepath.Join(dir, "cache"),
		"XDG_DATA_HOME=" + filepath.Join(dir, "data"),
		"XDG_RUNTIME_DIR=" + filepath.Join(dir, "run"),
	}
	return s
}

// operatorSockets are the daemon sockets the operator's environment resolves
// to before canary-sim changes anything: CANARY_SOCKET, the XDG runtime
// socket and the home cache socket.
func operatorSockets(getenv func(string) string) []string {
	var out []string
	if v := getenv("CANARY_SOCKET"); v != "" {
		out = append(out, v)
	}
	if v := getenv("XDG_RUNTIME_DIR"); v != "" {
		out = append(out, filepath.Join(v, "ibkr", "ibkr.sock"))
	}
	if home := getenv("HOME"); home != "" {
		out = append(out, filepath.Join(home, ".cache", "ibkr", "ibkr.sock"))
	}
	return out
}

// checkIsolation refuses a stack that could touch the operator's daemon or a
// real broker: every path in its environment must sit inside its directory,
// its socket must not be one the operator's environment names, and the
// broker port must be on loopback and off IBKR's API ports.
func checkIsolation(s stack, operator []string, host string, port int) error {
	var problems []string
	for _, entry := range s.env {
		key, value, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(value, s.dir+string(filepath.Separator)) {
			problems = append(problems, fmt.Sprintf("%s=%s is outside %s", key, value, s.dir))
		}
	}
	for _, live := range operator {
		if filepath.Clean(live) == filepath.Clean(s.socket) {
			problems = append(problems, fmt.Sprintf("socket %s is the operator's daemon socket", s.socket))
		}
	}
	if host != "127.0.0.1" && host != "::1" && host != "localhost" {
		problems = append(problems, fmt.Sprintf("broker host %s is not loopback", host))
	}
	if port <= 0 || slices.Contains(discover.StandardPorts, port) || slices.Contains(twssim.LiveAPIPorts, port) {
		problems = append(problems, fmt.Sprintf("broker port %d is not the simulator's own", port))
	}
	if len(problems) > 0 {
		return errors.New("canary-sim refused: " + strings.Join(problems, "; "))
	}
	return nil
}

// buildVersion names the daemon as a canary built from the same tree would:
// the module version when Go stamped one, else "dev".
func buildVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "dev"
}

// tradingBuild reports whether this binary was built with -tags trading,
// without which the daemon previews but never places an order.
func tradingBuild() bool {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, setting := range bi.Settings {
		if setting.Key == "-tags" && slices.Contains(strings.Split(setting.Value, ","), "trading") {
			return true
		}
	}
	return false
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "ctl":
			return runCtl(args[1:], stdout, stderr)
		case "demo":
			return runDemo(args[1:], stdout, stderr)
		case "exec":
			return runExec(args[1:], os.Stdin, stdout, stderr)
		case "mcp":
			return runMCP(args[1:], os.Stdin, stdout, stderr)
		}
	}
	flags := flag.NewFlagSet("canary-sim", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		fmt.Fprintln(stderr, "canary-sim [-dir DIR] [-listen 127.0.0.1:0] [-book FILE] [-preset default|showcase] [-session \"MARKET HOURS\"]: run the real daemon (live mode, placeholder account U1234567) against the TWS simulator in DIR")
		flags.PrintDefaults()
		fmt.Fprintln(stderr, "\n"+subcommandUsage)
		fmt.Fprintln(stderr, "\nThe exchange sessions start as the official calendar has them now, but for -session; the control channel changes them.")
		fmt.Fprintln(stderr, ctlUsage)
	}
	dirFlag := flags.String("dir", "", "the stack's directory (created; default a new one under /tmp); keep it short, a Unix socket path is limited to about 100 bytes")
	listen := flags.String("listen", "127.0.0.1:0", "the simulator's loopback address; port 0 picks a free one")
	bookPath := flags.String("book", "", "a book file (JSON, see internal-docs/guides/tws-simulator.md); empty is the preset's synthetic book")
	preset := flags.String("preset", "default", "synthetic book and regime preset: default or showcase")
	session := flags.String("session", "", "a session the stack starts with, as the control channel's session command takes it (\"us_equity open\"); set before the daemon starts, so a daemon restarted on its own store reads the calendar it wrote under")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	m, err := startManagedStack(stackOptions{
		dir:      *dirFlag,
		tempPref: "canary-sim-",
		listen:   *listen,
		bookPath: *bookPath,
		preset:   *preset,
		session:  *session,
	})
	if err != nil {
		fmt.Fprintln(stderr, "canary-sim:", err)
		return 2
	}
	defer m.close()

	fmt.Fprintf(stdout, "canary-sim: TWS simulator on %s, account %s (live mode, placeholder account), daemon socket %s\n", m.sim.Addr(), m.book.Account(), m.stack.socket)
	if !tradingBuild() {
		fmt.Fprintln(stdout, "canary-sim: this build previews but cannot place orders; build it with: go build -tags trading ./cmd/canary-sim")
	}
	fmt.Fprintf(stdout, "canary-sim: broker frames in %s, daemon log in %s\n", m.frames.Name(), m.stack.log)
	fmt.Fprintf(stdout, "canary-sim: control: canary-sim ctl -dir %s COMMAND (canary-sim -h lists them)\n", m.stack.dir)
	fmt.Fprintln(stdout, "# set these before running canary against the simulator:")
	for _, entry := range m.stack.env {
		key, value, _ := strings.Cut(entry, "=")
		fmt.Fprintf(stdout, "export %s=%q\n", key, value)
	}

	if err := <-m.srvDone; err != nil {
		m.srvDone = nil
		fmt.Fprintln(stderr, "canary-sim:", err)
		return 1
	}
	m.srvDone = nil
	return 0
}
