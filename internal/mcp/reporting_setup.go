// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/osauer/canary/v3/internal/dial"
	"github.com/osauer/canary/v3/internal/rpc"
)

// Owner decision 2026-12-13 11:11 CET: allow MCP hosts (such as Claude Desktop)
// to launch Canary's ephemeral local-browser reporting setup window without
// requiring Terminal. This tool accepts no credentials, touches no broker
// state, and writes no configuration itself; only the human's direct
// submission in the loopback browser validates and updates local Flex config.
var reportingSetupTool = Tool{
	Name:         "canary_reporting_setup",
	Title:        "Open Canary IBKR Statement Setup",
	ReadOnlyHint: new(false),
	// Owner instruction 2026-12-18 19:54 CET: every non-read-only tool states
	// destructiveHint false. This one opens a local page and writes nothing.
	DestructiveHint: new(false),
	DaemonOptional:  true,
	RPCMethods:      []string{rpc.MethodReportingStatus},
	Description:     "Open Canary's private local browser setup window (127.0.0.1) so the user can connect or renew their IBKR Activity Flex statement in three guided steps without touching Terminal. Use when the user asks to set up, connect, fix, or renew IBKR reporting/statements, or after canary_reporting, canary_edge, canary_reporting_performance, canary_reporting_fx, or canary_recon_status reports `mcp_setup` needing setup and the user wants to proceed. Do NOT call just to check status (use canary_reporting instead), do NOT call silently without user intent, and NEVER ask the user to paste a Flex token, Query ID, or account ID into chat. Accepts no parameters and writes no config or broker state itself. When the user submits in the browser, Canary saves the credentials locally and restarts its daemon, so reads may fail briefly until it is back; no Claude Desktop restart is needed.",
	JSONSchema:      schemaObject(nil, nil),
	Handler: func(ctx context.Context, _ *dial.Conn, args json.RawMessage) (json.RawMessage, error) {
		var empty struct{}
		if err := unmarshalArgs(args, &empty); err != nil {
			return nil, err
		}
		return launchReportingSetupWindow(ctx)
	},
}

type reportingSetupHelperLine struct {
	URL              string `json:"url"`
	Opened           bool   `json:"opened"`
	ExpiresInSeconds int    `json:"expires_in_seconds"`
}

type reportingSetupLaunchResult struct {
	Opened              bool   `json:"opened"`
	URL                 string `json:"url,omitempty"`
	ExpiresInSeconds    int    `json:"expires_in_seconds"`
	HostRestartRequired bool   `json:"host_restart_required"`
	Guidance            string `json:"guidance"`
}

var (
	reportingSetupExecutable = os.Executable
	reportingSetupLaunchWait = 10 * time.Second

	activeReportingSetupMu   sync.Mutex
	activeReportingSetupProc *exec.Cmd
)

func launchReportingSetupWindow(ctx context.Context) (json.RawMessage, error) {
	exe, err := reportingSetupExecutable()
	if err != nil || strings.TrimSpace(exe) == "" {
		return nil, errors.New("could not locate the Canary binary to open the local setup window")
	}

	stopActiveReportingSetup()

	cmd := exec.Command(exe, "setup", "reporting", "--web", "--print-url-json")
	cmd.Env = reportingSetupSafeEnv(os.Getenv)
	var stderr limitedBuffer
	stderr.limit = 4096
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("could not prepare local setup window: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("could not start local setup window: %w", err)
	}

	type readOutcome struct {
		line string
		err  error
	}
	ch := make(chan readOutcome, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 4096), 16*1024)
		if scanner.Scan() {
			ch <- readOutcome{line: strings.TrimSpace(scanner.Text())}
			return
		}
		if err := scanner.Err(); err != nil {
			ch <- readOutcome{err: err}
			return
		}
		ch <- readOutcome{err: errors.New("setup helper exited before publishing a local URL")}
	}()

	timer := time.NewTimer(reportingSetupLaunchWait)
	defer timer.Stop()

	var outcome readOutcome
	select {
	case outcome = <-ch:
	case <-timer.C:
		terminateAndWait(cmd)
		return nil, errors.New("timed out starting the local setup window")
	case <-ctx.Done():
		terminateAndWait(cmd)
		return nil, ctx.Err()
	}

	if outcome.err != nil {
		terminateAndWait(cmd)
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return nil, fmt.Errorf("could not start local setup window: %s", detail)
		}
		return nil, fmt.Errorf("could not start local setup window: %w", outcome.err)
	}

	var parsed reportingSetupHelperLine
	if err := json.Unmarshal([]byte(outcome.line), &parsed); err != nil {
		terminateAndWait(cmd)
		return nil, errors.New("local setup window returned an unexpected launch response")
	}
	if !isLoopbackSetupURL(parsed.URL) {
		terminateAndWait(cmd)
		return nil, errors.New("local setup window returned a non-loopback address")
	}
	_ = stdout.Close()

	activeReportingSetupMu.Lock()
	activeReportingSetupProc = cmd
	activeReportingSetupMu.Unlock()
	go func() {
		_ = cmd.Wait()
		activeReportingSetupMu.Lock()
		if activeReportingSetupProc == cmd {
			activeReportingSetupProc = nil
		}
		activeReportingSetupMu.Unlock()
	}()

	expires := parsed.ExpiresInSeconds
	if expires <= 0 {
		expires = 1800
	}
	res := reportingSetupLaunchResult{
		Opened:              parsed.Opened,
		ExpiresInSeconds:    expires,
		HostRestartRequired: false,
	}
	if parsed.Opened {
		// Omit the one-time setup nonce from chat transcripts when the OS
		// browser has already opened the window directly.
		res.Guidance = "Canary opened the local IBKR statement setup window in your browser. Follow the 3 steps there (copy the IBKR prompt, paste Query ID and 1-year Token, click Test & Connect). Never paste your Flex token or account ID into this chat. When it says Connected, come right back here — no restart is needed."
	} else {
		res.URL = parsed.URL
		res.Guidance = "Open the local url above in your browser to finish the 3-step IBKR statement setup. Never paste your Flex token or account ID into this chat. When it says Connected, come right back here — no restart is needed."
	}
	return json.Marshal(res)
}

func stopActiveReportingSetup() {
	activeReportingSetupMu.Lock()
	prev := activeReportingSetupProc
	activeReportingSetupProc = nil
	activeReportingSetupMu.Unlock()
	if prev != nil && prev.Process != nil {
		// Ask, never kill: the helper may be halfway through a daemon
		// restart the user just started in the browser. On SIGTERM it stops
		// listening and exits once that restart is done.
		if err := prev.Process.Signal(syscall.SIGTERM); err != nil {
			_ = prev.Process.Kill()
		}
	}
}

func terminateAndWait(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	_ = cmd.Wait()
}

func isLoopbackSetupURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return u.Scheme == "http" && u.Hostname() == "127.0.0.1" && u.Port() != ""
}

// reportingSetupSafeEnv passes only OS UI variables, Canary path-scope
// variables and what a daemon restart needs to the setup helper subprocess,
// so unrelated MCP host secrets are never inherited.
func reportingSetupSafeEnv(getenv func(string) string) []string {
	pathScopeKeys := []string{
		"HOME",
		"CANARY_SOCKET",
		"CANARY_CONFIG",
		"CANARY_LOG",
		"CANARY_APP_STATE_DIR",
		"XDG_CONFIG_HOME",
		"XDG_STATE_HOME",
		"XDG_CACHE_HOME",
		"XDG_RUNTIME_DIR",
	}
	uiKeys := []string{
		"PATH",
		"USER",
		"LOGNAME",
		"TMPDIR",
		"DISPLAY",
		"WAYLAND_DISPLAY",
		"DBUS_SESSION_BUS_ADDRESS",
		"LANG",
		"LC_ALL",
		"LC_CTYPE",
		"TERM",
	}
	env := make([]string, 0, len(pathScopeKeys)+len(uiKeys))
	for _, key := range pathScopeKeys {
		if value := getenv(key); value != "" {
			if abs, err := filepath.Abs(value); err == nil {
				value = abs
			}
			env = append(env, key+"="+value)
		}
	}
	for _, key := range uiKeys {
		if value := getenv(key); value != "" {
			env = append(env, key+"="+value)
		}
	}
	// The helper restarts the daemon. It carries what decides the daemon's
	// scope and feeds, or the restart starts another daemon than the one
	// that was running.
	for _, key := range dial.DaemonStartEnvKeys() {
		if slices.Contains(pathScopeKeys, key) {
			continue
		}
		if value := getenv(key); value != "" {
			env = append(env, key+"="+value)
		}
	}
	return env
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if b.buf.Len() < b.limit {
		rem := b.limit - b.buf.Len()
		if len(p) > rem {
			p = p[:rem]
		}
		_, _ = b.buf.Write(p)
	}
	return n, nil
}

func (b *limitedBuffer) String() string {
	return b.buf.String()
}
