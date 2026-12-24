// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/dial"
)

// RunPolicyLocal runs the policy subcommands that need no daemon: default
// (print a template), ensure (write missing files, review/apply conversions)
// and check --offline (the file-only plausibility read).
// The install path runs "canary policy ensure" before any daemon exists.
func RunPolicyLocal(ctx context.Context, env *Env, args []string) int {
	env = env.forArgs("policy", args)
	sub := ""
	if idx := firstPositionalIndex("policy", args); idx >= 0 {
		sub = args[idx]
		args = append(append([]string{}, args[:idx]...), args[idx+1:]...)
	}
	// cmd/canary routes these here before its generic --help path, so the
	// action's own help, with the effects `canary policy --help` promises, is
	// printed here rather than a bare flag list.
	if slices.ContainsFunc(args, helpArg) {
		return printPolicyActionUsage(env, sub)
	}
	switch sub {
	case "default":
		return runPolicyDefault(ctx, env, args)
	case "ensure":
		return runPolicyEnsure(ctx, env, args)
	case "check":
		return runPolicyCheck(ctx, env, args)
	default:
		return fail(env, "policy: %q needs the daemon", sub)
	}
}

// PolicyLocalSubcommand reports whether args name a policy subcommand that
// runs without the daemon: default, ensure, and check --offline.
func PolicyLocalSubcommand(args []string) bool {
	idx := firstPositionalIndex("policy", args)
	if idx < 0 {
		return false
	}
	switch args[idx] {
	case "default", "ensure":
		return true
	case "check":
		for _, a := range args {
			if a == "--offline" || a == "-offline" || a == "--offline=true" {
				return true
			}
		}
	}
	return false
}

// runPolicyEnsure writes every missing policy file from Canary's template and
// previews existing files. The daemon applies their migration at its next
// start, never the installer, so a running older daemon never reads keys it
// does not know; --apply-plan applies a reviewed plan now.
// It never replaces owner settings: an explicitly applied migration backs the
// file up first, adds new keys at their defaults and comments out retired
// ones; recommendations are reported, never applied.
func runPolicyEnsure(_ context.Context, env *Env, args []string) int {
	fs := flagSet(env, "policy ensure")
	applyPlan := fs.String("apply-plan", "", "apply an exact reviewed JSON dry-run plan, with backups")
	dryRun := fs.Bool("dry-run", false, "report what would be written or migrated without writing anything")
	jsonOut := fs.Bool("json", false, "emit the actions as JSON")
	configPath := fs.String("config", "", "config file that names the policy paths (default: the daemon's config)")
	socketPath := fs.String("socket", "", "the daemon's unix socket, whose instance lock --apply-plan takes (default $XDG_RUNTIME_DIR/ibkr/ibkr.sock, as canary daemon)")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return fail(env, "policy ensure: usage is `canary policy ensure [--dry-run | --apply-plan FILE] [--json]`")
	}
	if *dryRun && *applyPlan != "" {
		return fail(env, "policy ensure: choose --dry-run or --apply-plan")
	}
	approved := map[string]policyfiles.MigrationApproval{}
	if *applyPlan != "" {
		// A running daemon rereads the policy files and writes them for a
		// save from Desk; an out-of-process write under it would race both.
		// The daemon's own instance lock is the mutex, resolved as `canary
		// daemon` resolves its socket: --socket, else the default path.
		lockSocket := *socketPath
		if lockSocket == "" {
			lockSocket = dial.DefaultSocketPath()
		}
		lock, err := dial.AcquireInstanceLock(lockSocket)
		if errors.Is(err, dial.ErrAlreadyRunning) {
			return fail(env, "policy ensure: a Canary daemon is running and owns the policy files; it migrates them itself at its next start (canary restart), or stop it first (canary stop)")
		}
		if err != nil {
			return fail(env, "policy ensure: cannot take the daemon's lock to apply the plan: %v", err)
		}
		defer lock.Release()
		file, err := os.Open(*applyPlan)
		if err != nil {
			return fail(env, "policy ensure: read reviewed plan: %v", err)
		}
		data, err := io.ReadAll(io.LimitReader(file, (1<<20)+1))
		file.Close()
		if err != nil {
			return fail(env, "policy ensure: read reviewed plan: %v", err)
		}
		if len(data) > 1<<20 {
			return fail(env, "policy ensure: reviewed plan exceeds 1 MiB")
		}
		var plan struct {
			Actions []policyfiles.FileAction `json:"actions"`
		}
		if err := json.Unmarshal(data, &plan); err != nil {
			return fail(env, "policy ensure: invalid plan: %v", err)
		}
		for _, a := range plan.Actions {
			if a.Action != policyfiles.ActionWouldMigrate {
				continue
			}
			if _, duplicate := approved[a.Policy]; duplicate {
				return fail(env, "policy ensure: duplicate policy in plan")
			}
			if a.BeforeSHA256 == "" || a.AfterSHA256 == "" {
				return fail(env, "policy ensure: plan lacks exact file hashes")
			}
			approved[a.Policy] = policyfiles.MigrationApproval{Path: a.Path, BeforeSHA256: a.BeforeSHA256, AfterSHA256: a.AfterSHA256}
		}
		if len(approved) == 0 {
			return fail(env, "policy ensure: plan contains no reviewed conversion")
		}
	}
	set, cfgErr := policyfiles.FileSetFromConfigFile(*configPath)
	if cfgErr != nil && *applyPlan != "" {
		return fail(env, "policy ensure: cannot apply a plan with unreadable configuration: %v", cfgErr)
	}
	actions := policyfiles.EnsureFiles(set, policyfiles.EnsureOptions{Release: env.Version, DryRun: *dryRun, Approved: approved})
	failed := false
	for _, a := range actions {
		if a.Action == policyfiles.ActionFailed {
			failed = true
		}
	}
	if *jsonOut {
		code := printJSON(env, struct {
			ConfigError string                   `json:"config_error,omitempty"`
			Actions     []policyfiles.FileAction `json:"actions"`
		}{errString(cfgErr), actions})
		if code == 0 && failed {
			return 1
		}
		return code
	}
	if cfgErr != nil {
		env.warn(fmt.Sprintf("policy ensure: config unreadable (%v); using the default policy paths", cfgErr))
	}
	for _, a := range actions {
		fmt.Fprintf(env.Stdout, "%-12s %-13s %s\n", a.Policy, strings.ReplaceAll(a.Action, "_", " "), a.Path)
		if a.Backup != "" {
			fmt.Fprintf(env.Stdout, "    backup   %s\n", a.Backup)
		}
		for _, c := range a.Changes {
			fmt.Fprintf(env.Stdout, "    change   %s\n", c)
		}
		for _, n := range a.Notes {
			fmt.Fprintf(env.Stdout, "    note     %s\n", n)
		}
		if a.Action == policyfiles.ActionWouldMigrate && a.Diff != "" {
			fmt.Fprint(env.Stdout, a.Diff)
		}
		if a.Error != "" {
			fmt.Fprintf(env.Stdout, "    error    %s\n", a.Error)
		}
		if a.Action == policyfiles.ActionFailed {
			failed = true
		}
	}
	if failed {
		return 1
	}
	return 0
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
