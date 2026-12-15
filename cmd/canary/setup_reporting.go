// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/osauer/canary/v3/internal/cli"
	"github.com/osauer/canary/v3/internal/config"
	"github.com/osauer/canary/v3/internal/dial"
	"github.com/osauer/canary/v3/internal/flexstmt"
	"github.com/osauer/canary/v3/internal/reportingsetup"
	"github.com/osauer/canary/v3/internal/rpc"
	"github.com/osauer/canary/v3/internal/rpc/api"
)

func setupReporting(args []string) int {
	fs := flag.NewFlagSet("canary setup reporting", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	webMode := fs.Bool("web", false, "open the local browser setup window (default on desktop)")
	terminalMode := fs.Bool("terminal", false, "use the interactive terminal wizard instead of a browser window")
	noOpen := fs.Bool("no-open", false, "print the local browser setup link without opening a browser")
	printURLJSON := fs.Bool("print-url-json", false, "emit the local setup URL as one JSON line and wait until complete")
	acceptUnproved := fs.Bool("accept-unproved", false, "activate when absent or empty sections cannot yet prove their selected fields")
	noRestart := fs.Bool("no-restart", false, "write validated configuration without restarting the daemon")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printSetupReportingUsage(os.Stdout)
			return 0
		}
		fmt.Fprintf(os.Stderr, "canary setup reporting: %v\n", err)
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "canary setup reporting: no positional arguments are accepted")
		return 2
	}
	if *webMode && *terminalMode {
		fmt.Fprintln(os.Stderr, "canary setup reporting: choose either --web or --terminal, not both")
		return 2
	}
	if *terminalMode && (*noOpen || *printURLJSON) {
		fmt.Fprintln(os.Stderr, "canary setup reporting: --no-open and --print-url-json only apply to browser setup mode")
		return 2
	}

	useWeb := *webMode || *noOpen || *printURLJSON || (!*terminalMode && !*acceptUnproved && canOpenLocalBrowser())
	if useWeb {
		return setupReportingWeb(*noOpen, *printURLJSON, *noRestart)
	}
	return setupReportingTerminal(*acceptUnproved, *noRestart)
}

// reportingSetupWindowIdle is how long the setup window stays up without a
// request. Creating the Flex query and the token at IBKR happens in another
// tab and takes a first-time user longer than ten minutes.
const reportingSetupWindowIdle = 30 * time.Minute

// runReportingRestart is the restart a successful setup ends with.
var runReportingRestart = cli.RunRestart

func setupReportingWeb(noOpen, printURLJSON, noRestart bool) int {
	srv, err := reportingsetup.Start(reportingsetup.Options{
		IdleTimeout: reportingSetupWindowIdle,
		Callbacks: reportingsetup.Callbacks{
			Validate: validateReportingCandidate,
			Activate: func(ctx context.Context, queryID, candidatePath string) (reportingsetup.Activation, error) {
				msg, saved, err := activateReportingCandidate(ctx, queryID, candidatePath, noRestart, io.Discard, io.Discard)
				return reportingsetup.Activation{Message: msg, Saved: saved}, err
			},
		},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "canary setup reporting: could not start local setup window: %v\n", err)
		return 1
	}
	defer srv.Close()

	launchURL := srv.LaunchURL()
	opened := false
	if !noOpen {
		if err := openLocalBrowserURL(launchURL); err == nil {
			opened = true
		}
	}
	if printURLJSON {
		payload, _ := json.Marshal(struct {
			URL              string `json:"url"`
			Opened           bool   `json:"opened"`
			ExpiresInSeconds int    `json:"expires_in_seconds"`
		}{URL: launchURL, Opened: opened, ExpiresInSeconds: int(reportingSetupWindowIdle / time.Second)})
		fmt.Fprintln(os.Stdout, string(payload))
	} else {
		if opened {
			fmt.Fprintln(os.Stdout, "Opened Canary reporting setup in your browser.")
			fmt.Fprintf(os.Stdout, "If it did not appear, open: %s\n", launchURL)
		} else {
			fmt.Fprintf(os.Stdout, "Open this link in your browser to connect IBKR statements:\n  %s\n", launchURL)
		}
		fmt.Fprintln(os.Stdout, "Waiting for you to finish in the browser (closes automatically, Ctrl-C to cancel)...")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Wait lets an activation in flight finish after the first signal; a
	// second one ends the process the usual way.
	context.AfterFunc(ctx, stop)
	if srv.Wait(ctx) {
		if !printURLJSON {
			fmt.Fprintln(os.Stdout, "Connected! Canary is now fetching your IBKR statements.")
		}
		return 0
	}
	return 1
}

func setupReportingTerminal(acceptUnproved, noRestart bool) int {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, "canary setup reporting: an interactive terminal is required so the token is never echoed")
		return 1
	}
	defer tty.Close()
	reader := bufio.NewReader(tty)

	printReportingChecklist(os.Stdout)
	fmt.Fprint(os.Stdout, "IBKR Activity Flex Query ID: ")
	queryID, err := reader.ReadString('\n')
	if err != nil {
		fmt.Fprintln(os.Stderr, "canary setup reporting: could not read the Query ID")
		return 1
	}
	queryID = strings.TrimSpace(queryID)
	if !validSetupReportingQueryID(queryID) {
		fmt.Fprintln(os.Stderr, "canary setup reporting: the Query ID must contain only digits")
		return 1
	}
	printSetupReportingTokenPrompt(os.Stdout)
	token, err := readSetupSecret(tty, reader)
	fmt.Fprintln(os.Stdout)
	if err != nil || len(token) == 0 {
		clear(token)
		fmt.Fprintln(os.Stderr, "canary setup reporting: could not read a non-empty token")
		return 1
	}
	defer clear(token)
	fmt.Fprintln(os.Stdout, "Token received; validating it without displaying or logging it.")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	validation, candidatePath, cleanup, err := validateReportingCandidate(ctx, queryID, token)
	clear(token)
	promoted := false
	if cleanup != nil {
		defer func() {
			if !promoted {
				cleanup()
			}
		}()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "canary setup reporting: %v\n", err)
		return 1
	}
	renderSetupReportingValidation(os.Stdout, validation)
	if !validation.ReadyForRotation {
		fmt.Fprintln(os.Stderr, "Existing reporting configuration was not changed.")
		return 1
	}
	if validation.Outcome == rpc.ReportingValidationUnproved && !acceptUnproved {
		if !confirmUnprovedReportingActivation(os.Stdout, reader, validation) {
			fmt.Fprintln(os.Stderr, "Existing reporting configuration was not changed.")
			return 1
		}
	}

	msg, saved, err := activateReportingCandidate(ctx, queryID, candidatePath, noRestart, os.Stdout, os.Stderr)
	promoted = saved
	if err != nil {
		fmt.Fprintf(os.Stderr, "canary setup reporting: %v\n", err)
		return 1
	}
	if msg != "" {
		fmt.Fprintln(os.Stdout, msg)
	}
	if noRestart {
		return 0
	}
	return printPostSetupReportingStatus(ctx)
}

func validateReportingCandidate(ctx context.Context, queryID string, token []byte) (*rpc.ReportingValidationResult, string, func(), error) {
	configPath, err := filepath.Abs(config.DefaultPath())
	if err != nil {
		return nil, "", nil, errors.New("the local config path could not be resolved")
	}
	configPath = filepath.Clean(configPath)
	candidatePath, err := writeCandidateReportingToken(filepath.Dir(configPath), token)
	if err != nil {
		return nil, "", nil, errors.New("could not create the private candidate token file")
	}
	cleanup := func() { _ = os.Remove(candidatePath) }

	callCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	conn, err := dial.Connect(dial.DefaultSocketPath())
	if errors.Is(err, dial.ErrSocketMissing) {
		conn, err = dial.AutospawnAndConnectContext(callCtx, dial.DefaultSocketPath())
	}
	if err != nil {
		cleanup()
		return nil, "", nil, errors.New("the Canary daemon could not be reached; existing reporting configuration was not changed")
	}
	var validation rpc.ReportingValidationResult
	err = rpc.Call(callCtx, conn, api.ReportingValidate, rpc.ReportingValidateParams{QueryID: queryID, TokenPath: candidatePath, OptionalSections: true}, &validation)
	_ = conn.Close()
	if err != nil {
		cleanup()
		return nil, "", nil, errors.New("candidate validation failed safely; existing reporting configuration was not changed")
	}
	return &validation, candidatePath, cleanup, nil
}

// activateReportingCandidate points the local config at the candidate token
// and restarts the daemon. saved is true once the config names the candidate
// file, also when the restart then fails: the caller keeps the file from
// then on, because the next daemon start reads it.
func activateReportingCandidate(ctx context.Context, queryID, candidatePath string, noRestart bool, out, errOut io.Writer) (msg string, saved bool, err error) {
	configPath, err := filepath.Abs(config.DefaultPath())
	if err != nil {
		return "", false, errors.New("the local config path could not be resolved")
	}
	configPath = filepath.Clean(configPath)
	backup, err := config.UpdateFlexConfigAtomic(configPath, queryID, candidatePath)
	if err != nil {
		return "", false, errors.New("candidate was valid, but local configuration promotion failed")
	}
	fmt.Fprintln(out, "Validated reporting configuration activated atomically.")
	if backup != "" {
		fmt.Fprintln(out, "The previous local config and token remain available for rollback.")
	}
	keepTokens := []string{candidatePath}
	if backup != "" {
		backupConfig, loadErr := config.Load(backup)
		if loadErr != nil {
			fmt.Fprintln(errOut, "Reporting is active, but superseded token cleanup was skipped because the rollback config could not be read.")
		} else {
			keepTokens = append(keepTokens, backupConfig.Flex.TokenPath)
			if err := pruneSupersededReportingTokens(filepath.Dir(configPath), keepTokens...); err != nil {
				fmt.Fprintln(errOut, "Reporting is active, but a superseded private token file could not be removed.")
			}
		}
	} else if err := pruneSupersededReportingTokens(filepath.Dir(configPath), keepTokens...); err != nil {
		fmt.Fprintln(errOut, "Reporting is active, but a superseded private token file could not be removed.")
	}
	if noRestart {
		return "Run `canary restart`, then `canary reporting status` to load and check it.", true, nil
	}
	if code := runReportingRestart(ctx, nil, out, errOut); code != 0 {
		return "", true, errors.New("reporting configuration is saved, but the daemon restart failed; run `canary restart`")
	}
	return "Canary saved your credentials privately, restarted the daemon, and started fetching your statements. No Claude Desktop restart is needed.", true, nil
}

func canOpenLocalBrowser() bool {
	if os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != "" {
		return false
	}
	switch runtime.GOOS {
	case "darwin":
		return true
	case "linux":
		return os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
	default:
		return false
	}
}

func openLocalBrowserURL(url string) error {
	switch runtime.GOOS {
	case "darwin":
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, "open", url).Run()
	case "linux":
		cmd := exec.Command("xdg-open", url)
		if err := cmd.Start(); err != nil {
			return err
		}
		go func() { _ = cmd.Wait() }()
		return nil
	default:
		return errors.New("browser launch unsupported on this platform")
	}
}

func printSetupReportingUsage(out io.Writer) {
	fmt.Fprintln(out, "canary setup reporting — securely validate and activate IBKR broker reporting")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Usage: canary setup reporting [--web|--terminal] [--no-open] [--accept-unproved] [--no-restart]")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "By default on desktop, Canary opens a private local browser setup window (127.0.0.1)")
	fmt.Fprintln(out, "with a 1-click IBKR AI prompt and masked token entry. Use --terminal over SSH or in")
	fmt.Fprintln(out, "headless shells. Credentials are validated before changing local config.")
}

func printReportingChecklist(out io.Writer) {
	fmt.Fprintln(out, "IBKR Activity Flex Query — one-pass setup checklist:")
	fmt.Fprintln(out, "  Session tip: logging into Client Portal with your Gateway username disconnects")
	fmt.Fprintln(out, "  IB Gateway/TWS. Log out of Client Portal after saving so Gateway reconnects,")
	fmt.Fprintln(out, "  or use a second IBKR username.")
	fmt.Fprintln(out, "  Portal path: Performance & Reports → Flex Queries → Activity Flex Query (+)")
	fmt.Fprintln(out, "  Configure with AI can draft the query; open Edit Manually to verify before saving.")
	fmt.Fprintln(out, "  Required sections (choose Select All fields in each, leave Filters empty):")
	for _, section := range flexstmt.CanonicalQueryManifest() {
		detail := ""
		if section.LevelOfDetail != "" {
			detail = " — " + section.LevelOfDetail
		}
		fmt.Fprintf(out, "  - %s%s\n", section.Label, detail)
	}
	fmt.Fprintln(out, "  Optional sections (add now for FX attribution, cash rates & stock lending):")
	for _, section := range flexstmt.OptionalQueryManifest() {
		fmt.Fprintf(out, "  - %s (%s)\n", section.Label, section.Purpose)
	}
	fmt.Fprintln(out, "  Delivery: single account, Format = XML, Period = Last 365 Calendar Days.")
	fmt.Fprintln(out, "  General:  Date = yyyyMMdd, Time = HHmmss (24h), Separator = ;, real Account ID.")
	fmt.Fprintln(out, "  Token:    Flex Web Service Configuration → Enable → Expiry = 1 Year (not 6 Hours).")
	fmt.Fprintln(out, "  Canary validates a saved Query ID; IBKR exposes no documented query-definition API.")
	fmt.Fprintln(out, "  Validation distinguishes absent sections, returned-empty sections, and missing fields.")
	fmt.Fprintln(out, "  Guide, AI prompt & visuals: https://osauer.dev/canary/docs/start/reporting.html")
	fmt.Fprintln(out)
}

func confirmUnprovedReportingActivation(out io.Writer, reader *bufio.Reader, result *rpc.ReportingValidationResult) bool {
	equityProved := false
	absentLabels := make([]string, 0, len(result.Requirements))
	for _, req := range result.Requirements {
		if req.Key == "equity" && (req.Status == flexstmt.QueryRequirementObserved || req.Status == flexstmt.QueryRequirementEmpty) {
			equityProved = true
		}
		if req.Status == flexstmt.QueryRequirementAbsent {
			absentLabels = append(absentLabels, req.Label)
		}
	}
	if equityProved {
		if len(absentLabels) > 0 {
			fmt.Fprintf(out, "Note: IBKR omits enabled sections that had no activity in the last 35 days (%s).\n", strings.Join(absentLabels, ", "))
		}
		fmt.Fprint(out, "Core account equity passed with zero missing fields. Activate now? [Y/n]: ")
		answer, err := reader.ReadString('\n')
		if err != nil {
			return false
		}
		trimmed := strings.TrimSpace(answer)
		return trimmed == "" || strings.EqualFold(trimmed, "y") || strings.EqualFold(trimmed, "yes")
	}
	fmt.Fprint(out, "Activate this candidate while absent or empty sections remain unproved? [y/N]: ")
	answer, err := reader.ReadString('\n')
	if err != nil {
		return false
	}
	trimmed := strings.TrimSpace(answer)
	return strings.EqualFold(trimmed, "y") || strings.EqualFold(trimmed, "yes")
}

func printSetupReportingTokenPrompt(out io.Writer) {
	fmt.Fprintln(out, "Paste the Flex Web Service token using your terminal's Paste command")
	fmt.Fprintln(out, "(Command-V on macOS), then press Return. Nothing will appear while you paste.")
	fmt.Fprint(out, "Token: ")
}

func readSetupSecretLine(reader *bufio.Reader) ([]byte, error) {
	line, err := reader.ReadString('\n')
	if err != nil {
		return nil, err
	}
	return []byte(strings.TrimSpace(line)), nil
}

func renderSetupReportingValidation(out io.Writer, result *rpc.ReportingValidationResult) {
	fmt.Fprintf(out, "Candidate validation: %s", result.Outcome)
	if result.Reason != "" {
		fmt.Fprintf(out, " (%s)", result.Reason)
	}
	if result.BrokerCode != "" {
		fmt.Fprintf(out, " · IBKR code %s", result.BrokerCode)
	}
	fmt.Fprintln(out)
	for _, requirement := range result.Requirements {
		detail := ""
		if requirement.LevelOfDetail != "" {
			detail = "; detail=" + requirement.LevelOfDetail
		}
		switch requirement.Status {
		case "missing":
			if len(requirement.MissingFields) == 0 {
				fmt.Fprintf(out, "  missing: %s (%s%s)\n", requirement.Key, requirement.Label, detail)
			} else {
				fmt.Fprintf(out, "  missing: %s.%s (%s%s; choose Select All)\n", requirement.Key, strings.Join(requirement.MissingFields, ", "+requirement.Key+"."), requirement.Label, detail)
			}
		case "absent":
			fmt.Fprintf(out, "  absent: %s (%s%s; section was not returned)\n", requirement.Key, requirement.Label, detail)
		case "empty":
			fmt.Fprintf(out, "  empty: %s (%s%s; section returned with no rows)\n", requirement.Key, requirement.Label, detail)
		}
	}
	if len(result.OptionalSections) > 0 {
		var present, absent []string
		for _, opt := range result.OptionalSections {
			if opt.Status == flexstmt.QueryRequirementObserved || opt.Status == flexstmt.QueryRequirementEmpty {
				present = append(present, opt.Label)
			} else if opt.Status == flexstmt.QueryRequirementAbsent {
				absent = append(absent, opt.Label)
			}
		}
		if len(present) > 0 {
			fmt.Fprintf(out, "  optional observed: %s\n", strings.Join(present, ", "))
		}
		if len(absent) > 0 {
			fmt.Fprintf(out, "  optional not returned: %s (non-blocking)\n", strings.Join(absent, ", "))
		}
	}
	if result.SchemaFingerprint != "" {
		fmt.Fprintf(out, "  schema: %s\n", result.SchemaFingerprint)
	}
	if result.Action != "" {
		fmt.Fprintf(out, "  action: %s\n", result.Action)
	}
}

func writeCandidateReportingToken(dir string, token []byte) (string, error) {
	if len(token) == 0 {
		return "", errors.New("empty token")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, "flex-token-*")
	if err != nil {
		return "", err
	}
	path := tmp.Name()
	ok := false
	defer func() {
		_ = tmp.Close()
		if !ok {
			_ = os.Remove(path)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return "", err
	}
	if _, err := tmp.Write(append(append([]byte(nil), token...), '\n')); err != nil {
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	ok = true
	return path, nil
}

func pruneSupersededReportingTokens(dir string, keepPaths ...string) error {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if filepath.Dir(dir) == dir {
		return errors.New("refusing to prune reporting tokens from a filesystem root")
	}
	keep := make(map[string]bool, len(keepPaths))
	for _, path := range keepPaths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		absolute, err := absoluteReportingTokenPath(path)
		if err != nil {
			return err
		}
		keep[filepath.Clean(absolute)] = true
		if !filepath.IsAbs(path) && path != "~" && !strings.HasPrefix(path, "~/") {
			keep[filepath.Clean(filepath.Join(dir, path))] = true
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "flex-token-") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if keep[path] {
			continue
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return nil
}

func absoluteReportingTokenPath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if path == "~" {
			path = home
		} else {
			path = filepath.Join(home, strings.TrimPrefix(path, "~/"))
		}
	}
	return filepath.Abs(path)
}

func validSetupReportingQueryID(value string) bool {
	if len(value) == 0 || len(value) > 32 {
		return false
	}
	for i := range len(value) {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

func printPostSetupReportingStatus(ctx context.Context) int {
	conn, err := dial.Connect(dial.DefaultSocketPath())
	if err != nil {
		fmt.Fprintln(os.Stderr, "Reporting configuration is active; run `canary reporting status` to inspect it.")
		return 0
	}
	defer conn.Close()
	var status rpc.ReportingStatusResult
	if err := rpc.Call(ctx, conn, api.ReportingStatus, rpc.ReportingStatusParams{}, &status); err != nil {
		fmt.Fprintln(os.Stderr, "Reporting configuration is active; run `canary reporting status` to inspect it.")
		return 0
	}
	fmt.Fprintf(os.Stdout, "Reporting is now %s", status.State)
	if status.Reason != "" {
		fmt.Fprintf(os.Stdout, " (%s)", status.Reason)
	}
	fmt.Fprintln(os.Stdout, ".")
	fmt.Fprintln(os.Stdout, "Edge will pace four year-backfill chunks, then collect exact-contract daily bars; check `canary edge --window 365d` in several minutes.")
	return 0
}
