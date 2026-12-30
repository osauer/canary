// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The end-to-end tests run the real canary binary, as a person or an AI
// assistant does, against canary-sim running as a process of its own. The
// broker is scripted only through the control channel, and what it received is
// read back from there.
//
// Both binaries are built with -tags trading whatever tags the test itself
// has: without it the daemon places nothing. The files carry no build tag, so
// every run of this package covers them.

// e2eBuild is the pair of binaries the running tests share. Each test takes
// it before it calls t.Parallel, so the last one to end removes it.
var e2eBuild struct {
	sync.Mutex
	dir   string
	users int
	// inUse is the directory's lock file, held as long as a process may use
	// the binaries in it.
	inUse *os.File
}

const (
	e2eBinPrefix = "canary-e2e-bin-"
	e2eBinInUse  = "in-use"
	// e2eBinUnlockedAge is when a directory without a lock file counts as
	// abandoned: no test run lasts that long.
	e2eBinUnlockedAge = 24 * time.Hour
)

// lockE2EBin marks dir as in use. The kernel drops the lock with the last
// process that holds the file, however that process ends.
func lockE2EBin(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, e2eBinInUse), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// removeAbandonedE2EBins removes what killed runs left in temp. A run removes
// its binaries, about 110 MB, in a test's cleanup, and no cleanup runs when
// the process is killed, interrupted or ended by go test's timeout.
func removeAbandonedE2EBins(temp string, now time.Time) {
	dirs, _ := filepath.Glob(filepath.Join(temp, e2eBinPrefix+"*"))
	for _, dir := range dirs {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, e2eBinInUse)); err != nil {
			// A run that is just starting has no lock file yet.
			if errors.Is(err, os.ErrNotExist) && now.Sub(info.ModTime()) > e2eBinUnlockedAge {
				_ = os.RemoveAll(dir)
			}
			continue
		}
		if lock, err := lockE2EBin(dir); err == nil {
			_ = os.RemoveAll(dir)
			_ = lock.Close()
		}
	}
}

// e2eBinaries returns the directory that holds canary and canary-sim, both
// built from this checkout.
func e2eBinaries(t *testing.T) string {
	t.Helper()
	e2eBuild.Lock()
	defer e2eBuild.Unlock()
	if e2eBuild.users == 0 {
		root := findCanaryRepoRoot()
		if root == "" {
			t.Fatal("could not locate the canary checkout")
		}
		removeAbandonedE2EBins(os.TempDir(), time.Now())
		dir, err := os.MkdirTemp("", e2eBinPrefix)
		if err != nil {
			t.Fatal(err)
		}
		inUse, err := lockE2EBin(dir)
		if err != nil {
			_ = os.RemoveAll(dir)
			t.Fatal(err)
		}
		cmd := exec.Command("go", "build", "-tags", "trading", "-o", dir+string(filepath.Separator), "./cmd/canary", "./cmd/canary-sim")
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			_ = os.RemoveAll(dir)
			_ = inUse.Close()
			t.Fatalf("build canary and canary-sim: %v\n%s", err, out)
		}
		e2eBuild.dir, e2eBuild.inUse = dir, inUse
	}
	e2eBuild.users++
	t.Cleanup(func() {
		e2eBuild.Lock()
		defer e2eBuild.Unlock()
		if e2eBuild.users--; e2eBuild.users == 0 {
			_ = os.RemoveAll(e2eBuild.dir)
			_ = e2eBuild.inUse.Close()
		}
	})
	return e2eBuild.dir
}

// e2eCanary is a canary binary and the only environment it runs in. The
// environment is written out, never inherited: a variable of the machine's
// own session could name its daemon, and an AI agent's marker would change
// who the daemon takes the caller for.
type e2eCanary struct {
	bin string
	env []string
}

// e2eStack is one simulated broker with its daemon.
type e2eStack struct {
	e2eCanary
	dir string
}

// startE2E gives a test a stack of its own beside the other tests' stacks.
func startE2E(t *testing.T) *e2eStack {
	t.Helper()
	bin := e2eBinaries(t)
	t.Parallel()
	return startE2EStack(t, bin)
}

// startE2EStack starts canary-sim with the US stock session open and returns
// once its daemon can size a stock add.
func startE2EStack(t *testing.T, bin string) *e2eStack {
	t.Helper()
	// A Unix socket path is limited to about 100 bytes: /tmp, not TempDir.
	dir, err := os.MkdirTemp("/tmp", "canary-e2e-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	s := &e2eStack{dir: dir, bin: filepath.Join(bin, "canary"), env: append([]string{"PATH=/usr/bin:/bin"}, newStack(dir).env...)}

	sim := exec.Command(filepath.Join(bin, "canary-sim"), "-dir", dir, "-session", "us_equity open")
	sim.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + filepath.Join(dir, "operator")}
	output, err := os.Create(filepath.Join(dir, "canary-sim.out"))
	if err != nil {
		t.Fatal(err)
	}
	sim.Stdout, sim.Stderr = output, output
	// It outlives a killed test for a while, and holds the binaries as long.
	sim.ExtraFiles = []*os.File{e2eBuild.inUse}
	if err := sim.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() { _ = sim.Wait(); close(ended) }()
	t.Cleanup(func() {
		_ = sim.Process.Signal(syscall.SIGTERM)
		select {
		case <-ended:
		case <-time.After(30 * time.Second):
			_ = sim.Process.Kill()
			<-ended
			t.Error("canary-sim did not stop")
		}
		_ = output.Close()
		if t.Failed() {
			for _, name := range []string{"canary-sim.out", "ibkr-daemon.log"} {
				raw, _ := os.ReadFile(filepath.Join(dir, name))
				t.Logf("%s:\n%s", name, raw[max(0, len(raw)-4000):])
			}
		}
	})

	// The socket comes first: a canary command that finds none starts a
	// daemon of its own.
	e2eWait(t, "the daemon's socket", func() bool {
		select {
		case <-ended:
			raw, _ := os.ReadFile(output.Name())
			t.Fatalf("canary-sim ended at its start:\n%s", raw)
		default:
		}
		_, err := os.Stat(filepath.Join(dir, "ibkr.sock"))
		return err == nil
	})
	e2eWait(t, "a stock add the daemon can size", func() bool {
		res := s.run(t, "add", "plan", "SYNA", "--currency", "USD", "--limit", "50.10", "--quantity", "10", "--json")
		var plan struct {
			Quantity int               `json:"quantity"`
			Blockers []json.RawMessage `json:"blockers"`
		}
		return res.exit == 0 && json.Unmarshal(res.stdout, &plan) == nil && plan.Quantity == 10 && len(plan.Blockers) == 0
	})
	return s
}

// e2eWait polls until ok reports true.
func e2eWait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(60 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// cliResult is what one canary command left behind.
type cliResult struct {
	args           []string
	stdout, stderr []byte
	exit           int
	err            error // it could not be run at all
}

// run runs canary without a terminal, as a script or an assistant does.
func (c e2eCanary) run(t *testing.T, args ...string) cliResult {
	t.Helper()
	return c.command(t, args, c.bin, args...)
}

func (c e2eCanary) command(t *testing.T, args []string, name string, argv ...string) cliResult {
	t.Helper()
	res := <-c.start(t.Context(), args, name, argv...)
	if res.err != nil {
		t.Fatalf("canary %v: %v", args, res.err)
	}
	return res
}

// start runs a command beside the test and sends its result once it has ended.
func (c e2eCanary) start(ctx context.Context, args []string, name string, argv ...string) <-chan cliResult {
	done := make(chan cliResult, 1)
	go func() {
		ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, name, argv...)
		cmd.Env = c.env
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		if _, exited := errors.AsType[*exec.ExitError](err); exited {
			err = nil // the exit status is part of the result
		}
		done <- cliResult{args: args, stdout: stdout.Bytes(), stderr: stderr.Bytes(), exit: cmd.ProcessState.ExitCode(), err: err}
	}()
	return done
}

// atTerminal runs canary on a terminal of its own, as a person does. The
// controls that govern orders are changed there and nowhere else.
func (c e2eCanary) atTerminal(t *testing.T, args ...string) {
	t.Helper()
	script, err := exec.LookPath("script")
	if err != nil {
		t.Skip("no script program on this machine to give canary a terminal")
	}
	argv := append([]string{"-q", "/dev/null", c.bin}, args...)
	if runtime.GOOS == "linux" {
		quoted := make([]string, 0, len(args)+1)
		for _, a := range append([]string{c.bin}, args...) {
			quoted = append(quoted, shellQuote(a))
		}
		argv = []string{"-qec", strings.Join(quoted, " "), "/dev/null"}
	}
	if res := c.command(t, args, script, argv...); res.exit != 0 {
		t.Fatalf("canary %v at a terminal: exit %d\n%s%s", args, res.exit, res.stdout, res.stderr)
	}
}

// result decodes the JSON of a command that must succeed.
func (r cliResult) result(t *testing.T, into any) {
	t.Helper()
	if r.exit != 0 || len(r.stderr) != 0 {
		t.Fatalf("canary %v: exit %d, standard error %q", r.args, r.exit, r.stderr)
	}
	if err := json.Unmarshal(r.stdout, into); err != nil {
		t.Fatalf("canary %v: standard output is not one JSON value: %v\n%s", r.args, err, r.stdout)
	}
}

// cliFailure is the object a failed command writes with --json.
type cliFailure struct {
	Error    string `json:"error"`
	Code     string `json:"code"`
	Reason   string `json:"reason"`
	Blockers []struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"blockers"`
}

func (f cliFailure) blockedBy(code string) bool {
	for _, b := range f.Blockers {
		if b.Code == code && b.Message != "" {
			return true
		}
	}
	return false
}

// failure decodes the one JSON object of a command that must fail with exit:
// standard output stays empty and standard error holds nothing else.
func (r cliResult) failure(t *testing.T, exit int) cliFailure {
	t.Helper()
	if r.exit != exit || len(r.stdout) != 0 {
		t.Fatalf("canary %v: exit %d, want %d; standard output %q, want none; standard error %q", r.args, r.exit, exit, r.stdout, r.stderr)
	}
	var f cliFailure
	d := json.NewDecoder(bytes.NewReader(r.stderr))
	if err := d.Decode(&f); err != nil {
		t.Fatalf("canary %v: standard error is not JSON: %v\n%s", r.args, err, r.stderr)
	}
	if err := d.Decode(new(any)); !errors.Is(err, io.EOF) {
		t.Fatalf("canary %v: standard error holds more than one JSON object: %q", r.args, r.stderr)
	}
	if f.Error == "" {
		t.Fatalf("canary %v: the failure has no message for a person: %s", r.args, r.stderr)
	}
	return f
}

// ctl runs one control command and returns its JSON.
func (s *e2eStack) ctl(t *testing.T, args ...string) []byte {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := runCtl(append([]string{"-dir", s.dir}, args...), &stdout, &stderr); code != 0 {
		t.Fatalf("ctl %v: exit %d: %s", args, code, stderr.String())
	}
	return stdout.Bytes()
}

// brokerOrder is an order as the broker received it, or as it now stands.
type brokerOrder struct {
	Account, Symbol, Action, OrderType, TIF, OrderRef, Status string
	OrderID, PermID                                           int
	Quantity, LimitPrice, Filled                              float64
	Transmit, WhatIf                                          bool
}

type brokerFrame struct {
	Name   string
	Fields []string
	Order  *brokerOrder
}

// frames are the requests the broker received so far, in order.
func (s *e2eStack) frames(t *testing.T) []brokerFrame {
	t.Helper()
	var got struct {
		Frames []brokerFrame `json:"frames"`
	}
	if err := json.Unmarshal(s.ctl(t, "frames"), &got); err != nil {
		t.Fatal(err)
	}
	return got.Frames
}

// placed are the orders the broker was sent, transmitted or not, without the
// WhatIf requests of the reviews.
func (s *e2eStack) placed(t *testing.T) []brokerOrder {
	t.Helper()
	var out []brokerOrder
	for _, f := range s.frames(t) {
		if f.Name == "placeOrder" && f.Order != nil && !f.Order.WhatIf {
			out = append(out, *f.Order)
		}
	}
	return out
}

// requirePlaced fails unless the broker was sent exactly n orders so far.
func (s *e2eStack) requirePlaced(t *testing.T, n int, after string) {
	t.Helper()
	if got := s.placed(t); len(got) != n {
		t.Fatalf("after %s the broker had been sent %d orders, want %d: %+v", after, len(got), n, got)
	}
}

// brokerOrders are the orders in the broker's own book.
func (s *e2eStack) brokerOrders(t *testing.T) []brokerOrder {
	t.Helper()
	var out []brokerOrder
	if err := json.Unmarshal(s.ctl(t, "orders"), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// reviewBuy previews a stock buy and returns the token that places it.
func (s *e2eStack) reviewBuy(t *testing.T, limit string) string {
	t.Helper()
	var preview struct {
		PreviewToken   string `json:"preview_token"`
		SubmitEligible bool   `json:"submit_eligible"`
	}
	s.run(t, "order", "preview", "buy", "SYNA", "10", "--limit", limit, "--json").result(t, &preview)
	if preview.PreviewToken == "" || !preview.SubmitEligible {
		t.Fatalf("the review of a plain buy cannot be placed: %+v", preview)
	}
	return preview.PreviewToken
}

// waitTrading waits until `trading status` does, or does not, say that orders
// are blocked.
func (s *e2eStack) waitTrading(t *testing.T, blocked bool) {
	t.Helper()
	what := "orders to be possible again"
	if blocked {
		what = "orders to be blocked"
	}
	e2eWait(t, what, func() bool {
		var status struct {
			Blocked  *bool `json:"blocked"`
			CanWrite *bool `json:"can_write"`
		}
		s.run(t, "trading", "status", "--json").result(t, &status)
		if blocked {
			return status.Blocked != nil && *status.Blocked
		}
		return status.CanWrite != nil && *status.CanWrite
	})
}

// mcpSession is `canary mcp` spoken to over its standard input and output.
type mcpSession struct {
	t      *testing.T
	stdin  io.WriteCloser
	lines  chan []byte
	stderr *bytes.Buffer
	id     int
	// version is the protocol version the server answered with.
	version string
}

// mcp starts `canary mcp` and asks for a protocol version.
func (c e2eCanary) mcp(t *testing.T, version string) *mcpSession {
	t.Helper()
	cmd := exec.Command(c.bin, "mcp")
	cmd.Env = c.env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	m := &mcpSession{t: t, stdin: stdin, lines: make(chan []byte, 16), stderr: new(bytes.Buffer)}
	cmd.Stderr = m.stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	read := make(chan struct{})
	go func() {
		defer close(read)
		defer close(m.lines)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(nil, 8<<20)
		for sc.Scan() {
			m.lines <- slices.Clone(sc.Bytes())
		}
	}()
	t.Cleanup(func() {
		// An assistant ends the server by closing its input.
		_ = stdin.Close()
		select {
		case <-read:
		case <-time.After(20 * time.Second):
			_ = cmd.Process.Kill()
			t.Error("canary mcp did not end when its input closed")
		}
		if err := cmd.Wait(); err != nil && !t.Failed() {
			t.Errorf("canary mcp: %v\n%s", err, m.stderr)
		}
	})
	var hello struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	m.request("initialize", map[string]any{"protocolVersion": version, "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "e2e", "version": "1"}}, &hello)
	m.version = hello.ProtocolVersion
	m.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	return m
}

func (m *mcpSession) send(message any) {
	m.t.Helper()
	raw, err := json.Marshal(message)
	if err != nil {
		m.t.Fatal(err)
	}
	if _, err := m.stdin.Write(append(raw, '\n')); err != nil {
		m.t.Fatal(err)
	}
}

// request sends one request and decodes its result; a protocol error fails.
func (m *mcpSession) request(method string, params, into any) {
	m.t.Helper()
	m.id++
	m.send(map[string]any{"jsonrpc": "2.0", "id": m.id, "method": method, "params": params})
	select {
	case line, ok := <-m.lines:
		var reply struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if !ok {
			m.t.Fatalf("canary mcp ended before it answered %s", method)
		}
		if err := json.Unmarshal(line, &reply); err != nil || reply.ID != m.id || reply.Error != nil {
			m.t.Fatalf("%s: %v: %s", method, err, line)
		}
		if err := json.Unmarshal(reply.Result, into); err != nil {
			m.t.Fatalf("%s: %v: %s", method, err, line)
		}
	case <-time.After(60 * time.Second):
		m.t.Fatalf("canary mcp did not answer %s", method)
	}
}

// call calls a tool and returns its text and whether the tool refused.
func (m *mcpSession) call(tool string, arguments map[string]any) (text string, refused bool) {
	m.t.Helper()
	var res struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	m.request("tools/call", map[string]any{"name": tool, "arguments": arguments}, &res)
	if len(res.Content) != 1 {
		m.t.Fatalf("%s answered %d parts, want one", tool, len(res.Content))
	}
	return res.Content[0].Text, res.IsError
}
