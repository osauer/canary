// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/internal/rpc/api"
)

// runPolicy renders and operates the risk constitution
// (internal-docs/design/risk-policy.md). show is read-only; the write verbs are
// governance acts (exceptional capital events, one-shot overrides, and
// drawdown repair) — the daemon accepts them from human origins only,
// so agent sessions can read this surface but never operate it. No verb
// here touches broker writes or freeze; the only order limit it reaches is
// the one-shot override of order_limits.max_order_floor_base.
func runPolicy(ctx context.Context, env *Env, args []string) int {
	if len(args) == 1 && helpArg(args[0]) {
		printPolicyUsage(env)
		return 0
	}
	sub := "show"
	if idx := firstPositionalIndex("policy", args); idx >= 0 {
		sub = args[idx]
		args = append(append([]string{}, args[:idx]...), args[idx+1:]...)
	}
	if sub == "help" {
		if len(args) == 0 {
			printPolicyUsage(env)
			return 0
		}
		if len(args) == 1 {
			return printPolicyActionUsage(env, args[0])
		}
		return fail(env, "policy help: expected one action name")
	}
	if len(args) == 1 && helpArg(args[0]) {
		return printPolicyActionUsage(env, sub)
	}
	switch sub {
	case "show":
		return runPolicyShow(ctx, env, args)
	case "check":
		return runPolicyCheck(ctx, env, args)
	case "default":
		return runPolicyDefault(ctx, env, args)
	case "ensure":
		return runPolicyEnsure(ctx, env, args)
	case "capital-event":
		return runPolicyCapitalEvent(ctx, env, args)
	case "override":
		return runPolicyOverride(ctx, env, args)
	case "reset-drawdown":
		return runPolicyResetDrawdown(ctx, env, args)
	case "correct-peak":
		return runPolicyCorrectPeak(ctx, env, args)
	default:
		return fail(env, "policy: unknown subcommand %q (try `canary policy show --explain`)", sub)
	}
}

func printPolicyUsage(env *Env) {
	fmt.Fprintln(env.Stdout, "canary policy — inspect and operate the risk constitution")
	fmt.Fprintln(env.Stdout)
	fmt.Fprintln(env.Stdout, "Start here:")
	fmt.Fprintln(env.Stdout, "  canary policy show             Show the current capital, drawdown, latch and policy state.")
	fmt.Fprintln(env.Stdout, "  canary policy show --explain   Also print every policy and setting in force, with source and meaning.")
	fmt.Fprintln(env.Stdout, "  canary policy show cash_sweep  Print one file, table or settings group (e.g. rulebook, trading).")
	fmt.Fprintln(env.Stdout, "  canary policy check            Read the limits against each other and the live book; say what is implausible.")
	fmt.Fprintln(env.Stdout)
	fmt.Fprintln(env.Stdout, "Human-only policy actions (run these yourself in an interactive terminal):")
	fmt.Fprintln(env.Stdout, "  capital-event    Record a provisional deposit/withdrawal, or exceptionally sign off a recon report.")
	fmt.Fprintln(env.Stdout, "  reset-drawdown   Release a latched drawdown brake and start a new high-water mark.")
	fmt.Fprintln(env.Stdout, "  correct-peak     Repair a high-water mark that the retained statement history proves is wrong.")
	fmt.Fprintln(env.Stdout, "  override         Grant one named policy control a temporary, journaled exception.")
	fmt.Fprintln(env.Stdout)
	fmt.Fprintln(env.Stdout, "Local actions (no daemon needed):")
	fmt.Fprintln(env.Stdout, "  default          Print Canary's default file for rulebook, protection, opportunity or constitution (personal numbers as placeholders).")
	fmt.Fprintln(env.Stdout, "  ensure           Write missing files; --dry-run previews what the daemon migrates at its next start.")
	fmt.Fprintln(env.Stdout)
	fmt.Fprintln(env.Stdout, "Usually let retained broker statements account for deposits and withdrawals. A qualifying clean")
	fmt.Fprintln(env.Stdout, "reconciliation report extends the policy clock automatically. Use a manual action only for the")
	fmt.Fprintln(env.Stdout, "specific exceptional case described in its help.")
	fmt.Fprintln(env.Stdout)
	fmt.Fprintln(env.Stdout, "Run `canary policy help <action>` or `canary policy <action> --help` for effects, limits and examples.")
}

func printPolicyActionUsage(env *Env, action string) int {
	switch action {
	case "show":
		fmt.Fprintln(env.Stdout, "canary policy show — inspect the effective risk constitution and current state")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "Usage: canary policy show [SECTION] [--explain] [--json]")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "This is read-only. --explain prints everything that governs behaviour: the risk")
		fmt.Fprintln(env.Stdout, "constitution with its [order_limits] and the order cap in force, the Rulebook")
		fmt.Fprintln(env.Stdout, "(one value per regime set), the protection policy (every bucket and cash-sweep")
		fmt.Fprintln(env.Stdout, "currency), the opportunity policy, config.toml's [trading] (order-entry mode,")
		fmt.Fprintln(env.Stdout, "freeze and any retired order gate) and the runtime settings. Each key shows its")
		fmt.Fprintln(env.Stdout, "value in force, where it comes from (file, default, machine, needs your number,")
		fmt.Fprintln(env.Stdout, "not written, unapproved, retired, in force, runtime) and its meaning, plus")
		fmt.Fprintln(env.Stdout, "every policy file's notes: keys it lacks, retired keys, pending migrations, and")
		fmt.Fprintln(env.Stdout, "what Canary now recommends.")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "SECTION prints one part in full: constitution, rulebook, protection,")
		fmt.Fprintln(env.Stdout, "opportunity, trading or runtime, or a table such as order_limits, cash_sweep,")
		fmt.Fprintln(env.Stdout, "trailing_stop, budget_reduction, authority or regime. --json carries the same")
		fmt.Fprintln(env.Stdout, "rows under \"effective\" (with SECTION, only the matching part).")
	case "check":
		fmt.Fprintln(env.Stdout, "canary policy check — a plausibility read of config.toml and every policy file")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "Usage: canary policy check [--offline] [--config PATH] [--json]")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "Read-only. Checks values against each other, across files and, when the daemon")
		fmt.Fprintln(env.Stdout, "answers, against the live account: a bucket cap the trading gate always refuses,")
		fmt.Fprintln(env.Stdout, "watch above act, a limit that loosens under stress, caps and reserves tiny or huge")
		fmt.Fprintln(env.Stdout, "against NLV, a sweep minimum whose interest does not cover the commission, expired")
		fmt.Fprintln(env.Stdout, "dates and unreviewed defaults. Each finding names its keys, says what is wrong and")
		fmt.Fprintln(env.Stdout, "suggests a value. --offline checks the files only (no daemon is started). Exits 1")
		fmt.Fprintln(env.Stdout, "only when a finding is an error; warnings and notes exit 0.")
	case "ensure":
		fmt.Fprintln(env.Stdout, "canary policy ensure — write missing policy files and preview their migration")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "Usage: canary policy ensure [--dry-run | --apply-plan FILE [--socket PATH]] [--json] [--config PATH]")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "Writes rulebook-policy.toml, protection-policy.toml, opportunity-policy.toml and")
		fmt.Fprintln(env.Stdout, "risk-policy.toml from Canary's defaults when missing, headed \"Canary defaults, not")
		fmt.Fprintln(env.Stdout, "yet reviewed\". Personal numbers and automation switches are placeholders only.")
		fmt.Fprintln(env.Stdout, "The daemon migrates existing files at each start, after a backup: missing")
		fmt.Fprintln(env.Stdout, "[order_limits] keys are written from config.toml [trading], else Canary's")
		fmt.Fprintln(env.Stdout, "defaults, a written cash sweep's missing sizing numbers at Canary's defaults,")
		fmt.Fprintln(env.Stdout, "and, beside a written [mandate], [mandate.iv_fallback] and [mandate.index_hedge]")
		fmt.Fprintln(env.Stdout, "once (a table you delete stays deleted), each with a higher policy_version;")
		fmt.Fprintln(env.Stdout, "retired keys are commented out and every")
		fmt.Fprintln(env.Stdout, "setting you wrote stays. --dry-run [--json] previews that migration;")
		fmt.Fprintln(env.Stdout, "--apply-plan FILE applies the files of a reviewed plan now, while their hashes")
		fmt.Fprintln(env.Stdout, "still match, and refuses while a daemon runs: it takes the daemon's instance lock")
		fmt.Fprintln(env.Stdout, "(--socket names the daemon's socket, as canary daemon does). No daemon is needed.")
	case "default":
		fmt.Fprintln(env.Stdout, "canary policy default — print Canary's default file for one policy")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "Usage: canary policy default rulebook|protection|opportunity|constitution")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "Prints the same commented template Canary writes when the file is missing.")
		fmt.Fprintln(env.Stdout, "The constitution template carries placeholders only, apart from its")
		fmt.Fprintln(env.Stdout, "[order_limits] values. No daemon is needed.")
	case "capital-event":
		fmt.Fprintln(env.Stdout, "canary policy capital-event — record exceptional capital or reconciliation evidence")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "Usage: canary policy capital-event deposit|withdrawal --amount F [--effective-at TIME] [--note TEXT] [--json]")
		fmt.Fprintln(env.Stdout, "       canary policy capital-event reconcile [--report ID] [--note TEXT] [--json]")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "Deposits and withdrawals adjust the cash-flow-aware high-water mark. They do not")
		fmt.Fprintln(env.Stdout, "clear a drawdown latch. Retained broker statements are authoritative, so a manual")
		fmt.Fprintln(env.Stdout, "deposit or withdrawal is normally only a provisional bridge before the statement arrives.")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "A qualifying clean recon report extends the clock automatically. Use reconcile only")
		fmt.Fprintln(env.Stdout, "for exceptional human sign-off after reviewing `canary recon show`.")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "Examples:")
		fmt.Fprintln(env.Stdout, "  canary policy capital-event withdrawal --amount 1000 --effective-at 2026-08-08 --note \"cash withdrawal; statement pending\"")
		fmt.Fprintln(env.Stdout, "  canary policy capital-event reconcile")
	case "reset-drawdown":
		fmt.Fprintln(env.Stdout, "canary policy reset-drawdown — release the latched drawdown brake")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "Usage: canary policy reset-drawdown --reason TEXT [--json]")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "This is a human-only action: run it yourself in an interactive terminal after deciding")
		fmt.Fprintln(env.Stdout, "that risk may resume. It clears the latch, re-bases the high-water mark to current")
		fmt.Fprintln(env.Stdout, "equity, and journals your reason. Re-basing has a cost: the ladder forgets the loss")
		fmt.Fprintln(env.Stdout, "you just accepted and measures future drawdown from today's lower equity. It does not")
		fmt.Fprintln(env.Stdout, "change policy thresholds, declared risk capital, trading.freeze, or any broker-write guardrail.")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "By default a deposit, market recovery or tomorrow's reconciliation does not clear a confirmed")
		fmt.Fprintln(env.Stdout, "latch. With release = \"automatic\" under [drawdown], fresh verified drawdown below the block")
		fmt.Fprintln(env.Stdout, "threshold also clears it, without rebasing. A provisional latch can clear when the broker")
		fmt.Fprintln(env.Stdout, "statement confirms a withdrawal explains the drop. Check the state first with `canary policy show`.")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "Example:")
		fmt.Fprintln(env.Stdout, "  canary policy reset-drawdown --reason \"Reviewed the breach and approved risk resumption\"")
	case "correct-peak":
		fmt.Fprintln(env.Stdout, "canary policy correct-peak — repair an incorrect high-water mark")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "Usage: canary policy correct-peak --from-statements --reason TEXT [--json]")
		fmt.Fprintln(env.Stdout, "       canary policy correct-peak --peak F --reason TEXT [--json]")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "Prefer --from-statements: it anchors the correction to retained broker evidence.")
		fmt.Fprintln(env.Stdout, "A correction may only lower the peak and does not clear a drawdown latch.")
	case "override":
		fmt.Fprintln(env.Stdout, "canary policy override — grant one temporary policy exception")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "Usage: canary policy override --control KEY --reason TEXT --hours N [--json]")
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "Find the exact control key with `canary policy show --explain`. The exception is")
		fmt.Fprintln(env.Stdout, "journaled, expires automatically, and is capped by the policy's maximum duration.")
		fmt.Fprintln(env.Stdout, "It cannot change account pins, preview requirements, trading.freeze or broker-write guardrails.")
		fmt.Fprintln(env.Stdout, "Of the order limits only order_limits.max_order_floor_base takes an override: it lifts the")
		fmt.Fprintln(env.Stdout, "floor to max_order_ceiling_base, so the cap in force is the ceiling until the override expires.")
		fmt.Fprintln(env.Stdout, "Of the mandate keys only mandate.vol_target_pct takes an override: it lifts the volatility")
		fmt.Fprintln(env.Stdout, "budget's additions gate and the premium limits on option buys for your own orders until it")
		fmt.Fprintln(env.Stdout, "expires; the maximum loss, the owner sleeve's stop, the order caps and the device confirmation")
		fmt.Fprintln(env.Stdout, "still bind. Desk shows the override, its reason and its expiry on Risk › Mandate.")
	default:
		return fail(env, "policy help: unknown action %q (choose show, check, capital-event, reset-drawdown, correct-peak, override, default or ensure)", action)
	}
	return 0
}

// firstPositionalIndex finds the first non-flag token, skipping the values
// of cmdName's value flags. Needed because Run() hoists flags before
// positionals, so a subcommand can arrive after its own flags
// (settingsSubcommandIndex precedent).
func firstPositionalIndex(cmdName string, args []string) int {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if strings.HasPrefix(arg, "-") {
			if isValueFlag(cmdName, arg) && !strings.Contains(arg, "=") {
				i++
			}
			continue
		}
		return i
	}
	return -1
}

func runPolicyShow(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "policy show")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	explain := fs.Bool("explain", false, "print every policy and setting in force: value, source and plain-English meaning")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() > 1 {
		return fail(env, "policy show: name at most one section (try `canary policy show cash_sweep`)")
	}
	var res rpc.RiskPolicyResult
	if err := rpc.Call(ctx, env.Conn, api.RiskPolicySnapshot, rpc.NoParams{}, &res); err != nil {
		return fail(env, "policy: %v", err)
	}
	res.Effective = policyEffectiveFor(ctx, env, &res)
	if section := fs.Arg(0); section != "" {
		view, ok := filterPolicyEffective(res.Effective, section)
		if !ok {
			return fail(env, "policy show: no section or table %q (try one of: %s)", section, policySectionNames(res.Effective))
		}
		if *jsonOut {
			return printJSON(env, view)
		}
		renderPolicyEffective(env, view, activePolicyOverrides(res.Overrides))
		return 0
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	renderPolicyShow(env, res, *explain)
	return 0
}

// renderPolicyShow prints the constitution as a reader needs it: what is
// loaded, where the capital stands, the order cap, what waits on a decision,
// the policy files, exceptions and version pins. explain adds every key in
// force with its meaning.
func renderPolicyShow(env *Env, res rpc.RiskPolicyResult, explain bool) {
	renderPolicyIdentity(env, res)
	renderPolicyCapital(env, res.Capital, res.Limits)
	if l := res.OrderLimits; l != nil {
		if l.Complete {
			fmt.Fprintf(env.Stdout, "\nOrder cap in force: %s\n", l.Summary)
		} else {
			fmt.Fprintf(env.Stdout, "\nOrder limits: %s\n", l.Summary)
		}
	}
	if len(res.Unapproved) > 0 {
		fmt.Fprintf(env.Stdout, "\nWaiting on your decisions — these keys are absent from the policy file, so the controls that need them stay off:\n")
		for _, k := range res.Unapproved {
			fmt.Fprintf(env.Stdout, "  • %s\n", k)
		}
	}
	renderPolicyFiles(env, res.Files, explain)

	if explain {
		renderPolicyEffective(env, res.Effective, activePolicyOverrides(res.Overrides))
	}

	if len(res.Overrides) > 0 {
		fmt.Fprintln(env.Stdout, "\nTemporary exceptions you granted:")
		for _, o := range res.Overrides {
			state := "expired"
			if o.Active {
				state = "active until " + o.ExpiresAt.Local().Format("2006-01-02 15:04")
			}
			fmt.Fprintf(env.Stdout, "  %s  %s (%s) — %s\n", o.ID, o.Control, state, o.Reason)
		}
	}
	renderPolicyPins(env, res.Inventory, res.SignoffRequired)
	if !explain {
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, env.dim("Everything in force, with meanings: canary policy show --explain"))
	}
}

// renderPolicyIdentity prints which constitution is loaded, from where, and
// every input that is not ok.
func renderPolicyIdentity(env *Env, res rpc.RiskPolicyResult) {
	fmt.Fprintf(env.Stdout, "Risk constitution — %s  status %s\n", res.AsOf.Local().Format("2006-01-02 15:04 MST"), res.Status)
	if res.PolicyID != "" {
		fp := ""
		if res.PolicyFingerprint != nil {
			fp = "  " + shortFingerprint(res.PolicyFingerprint.Key)
		}
		fmt.Fprintf(env.Stdout, "  policy %s v%d%s  (%s)\n", res.PolicyID, res.PolicyVersion, fp, res.Path)
	} else {
		fmt.Fprintf(env.Stdout, "  no policy file at %s\n", res.Path)
	}
	if res.Message != "" {
		fmt.Fprintf(env.Stdout, "  note: %s\n", res.Message)
	}
	for _, h := range res.InputHealth {
		if h.Status != "ok" {
			fmt.Fprintf(env.Stdout, "  input %-11s %s %s\n", h.Source, h.Status, strings.Join(h.Notes, "; "))
		}
	}
}

// renderPolicyCapital prints the capital tier with the figures behind it,
// each only when known, the brake when engaged, and when the ledger was last
// verified against broker statements.
func renderPolicyCapital(env *Env, c rpc.CapitalStateReport, limits []risk.ConstitutionLimit) {
	fmt.Fprintf(env.Stdout, "\nCapital: %s\n", capitalHeadline(c, limits))
	cur := c.BaseCurrency
	if cur == "" {
		cur = "base"
	}
	if c.EquityBase != nil {
		fmt.Fprintf(env.Stdout, "  account equity      %14.2f %s  last seen %s%s\n", *c.EquityBase, cur, c.EquityAsOf.Local().Format("2006-01-02 15:04"), staleTag(c.EquityStale))
	}
	if c.EffectiveRiskCapitalBase != nil {
		fmt.Fprintf(env.Stdout, "  money at risk (max) %14.2f %s  the lower of your declared risk capital and what sits above the protected floor\n", *c.EffectiveRiskCapitalBase, cur)
	}
	if c.AdjustedPeakBase != nil {
		fmt.Fprintf(env.Stdout, "  high-water mark     %14.2f %s  best equity so far, corrected for deposits and withdrawals\n", *c.AdjustedPeakBase, cur)
	}
	if c.StatementCumFlowsBase != nil && c.DeclaredCumFlowsBase != nil {
		fmt.Fprintln(env.Stdout, capitalFlowComparison(c, cur))
	}
	if c.ConsumedPct != nil {
		fmt.Fprintf(env.Stdout, "  loss from the mark  %14.2f %s  = %.1f%% of your declared risk capital%s\n", deref(c.DrawdownBase), cur, *c.ConsumedPct, drawdownLadderHint(limits))
	}
	if c.BlockLatched {
		automatic := limitValue(limits, "drawdown.release") == risk.DrawdownReleaseAutomatic
		switch {
		case c.LatchProvisional && automatic:
			fmt.Fprintf(env.Stdout, "  RISK BRAKE ENGAGED (provisional) since %s — waiting for the broker statement that covers the latch day: a confirmed withdrawal releases it automatically; verified current recovery below the block threshold also releases it without resetting the peak\n", c.LatchedAt.Local().Format("2006-01-02 15:04"))
		case c.LatchProvisional:
			fmt.Fprintf(env.Stdout, "  RISK BRAKE ENGAGED (provisional) since %s — waiting for the broker statement that covers the latch day: a confirmed withdrawal releases it automatically; a trading loss makes it permanent until you release it\n", c.LatchedAt.Local().Format("2006-01-02 15:04"))
		case automatic:
			fmt.Fprintf(env.Stdout, "  RISK BRAKE ENGAGED since %s — fresh verified drawdown below the block threshold releases it automatically; the peak is preserved\n", c.LatchedAt.Local().Format("2006-01-02 15:04"))
		default:
			fmt.Fprintf(env.Stdout, "  RISK BRAKE ENGAGED since %s — it stays on until you release it: `canary policy reset-drawdown --reason \"...\"`\n", c.LatchedAt.Local().Format("2006-01-02 15:04"))
		}
	}
	if c.LastReconciledAt.IsZero() {
		fmt.Fprintln(env.Stdout, ledgerNeverVerifiedMessage(c))
	} else {
		evidence := reconcileEvidenceDetail(c)
		fmt.Fprintf(env.Stdout, "  ledger check        verified against broker statements %s%s%s\n", c.LastReconciledAt.Local().Format("2006-01-02 15:04"), evidence, staleTag(c.ReconcileStale))
	}
	for _, r := range c.Reasons {
		fmt.Fprintf(env.Stdout, "  (%s)\n", r)
	}
}

// renderPolicyPins compares the sibling policies with the versions pinned in
// the constitution. Without required sign-off the pins are bookkeeping, not
// operator material: the section renders only when a live identity is
// unreadable (a real data gap). The typed JSON keeps the rows in every mode.
func renderPolicyPins(env *Env, inventory []rpc.PolicyPinStatus, signoffRequired bool) {
	unavailable := slices.ContainsFunc(inventory, func(p rpc.PolicyPinStatus) bool { return p.Status == "unavailable" })
	if len(inventory) == 0 || !signoffRequired && !unavailable {
		return
	}
	if signoffRequired {
		fmt.Fprintln(env.Stdout, "\nOther policies on this system, compared with the versions you approved this constitution against:")
	} else {
		fmt.Fprintln(env.Stdout, "\nOther policies on this system (informational — sign-off is not required):")
	}
	for _, p := range inventory {
		switch {
		case p.Status == "match" && signoffRequired:
			fmt.Fprintf(env.Stdout, "  %-10s unchanged since approval (%s)\n", p.Policy, policyIdentity(p.LiveID, p.LiveVersion))
		case p.Status == "match":
			fmt.Fprintf(env.Stdout, "  %-10s unchanged since pinning (%s)\n", p.Policy, policyIdentity(p.LiveID, p.LiveVersion))
		case p.Status == "drift" && signoffRequired:
			fmt.Fprintf(env.Stdout, "  %-10s CHANGED since approval: was %s, now %s — review it, then update [inventory] in the policy file\n", p.Policy, policyIdentity(p.PinnedID, p.PinnedVersion), policyIdentity(p.LiveID, p.LiveVersion))
		case p.Status == "drift":
			fmt.Fprintf(env.Stdout, "  %-10s changed since pinning: was %s, now %s\n", p.Policy, policyIdentity(p.PinnedID, p.PinnedVersion), policyIdentity(p.LiveID, p.LiveVersion))
		case p.Status == "unpinned" && signoffRequired:
			fmt.Fprintf(env.Stdout, "  %-10s not recorded at approval time (currently %s) — add it under [inventory] to be told when it changes\n", p.Policy, policyIdentity(p.LiveID, p.LiveVersion))
		case p.Status == "unpinned":
			fmt.Fprintf(env.Stdout, "  %-10s not pinned (currently %s)\n", p.Policy, policyIdentity(p.LiveID, p.LiveVersion))
		default:
			fmt.Fprintf(env.Stdout, "  %-10s %s\n", p.Policy, p.Status)
		}
	}
}

// activePolicyOverrides indexes the temporary exceptions still in force by
// the constitution key they except.
func activePolicyOverrides(overrides []rpc.OverrideRecord) map[string]rpc.OverrideRecord {
	out := map[string]rpc.OverrideRecord{}
	for _, o := range overrides {
		if o.Active {
			out[o.Control] = o
		}
	}
	return out
}

// renderPolicyFiles lists every policy file Canary reads with its status. A
// file still carrying Canary's defaults reads "default, unreviewed"; what
// stays off for want of your number is listed beneath it. --explain adds the
// notes: keys the file lacks, retired keys, pending migrations and the
// recommendations Canary reports but never applies.
func renderPolicyFiles(env *Env, files []rpc.PolicyFileStatus, explain bool) {
	if len(files) == 0 {
		return
	}
	fmt.Fprintln(env.Stdout, "\nPolicy files:")
	for _, f := range files {
		identity := ""
		if f.PolicyID != "" {
			identity = "  " + policyIdentity(f.PolicyID, f.PolicyVersion)
		}
		fmt.Fprintf(env.Stdout, "  %-12s %-22s%s  (%s)\n", f.Policy, policyFileStatusText(f), identity, f.Path)
		for _, n := range f.NeedsYourNumber {
			fmt.Fprintf(env.Stdout, "      needs your number: %s\n", n)
		}
		if explain {
			for _, n := range f.Notes {
				fmt.Fprintf(env.Stdout, "      %s\n", n)
			}
		}
	}
}

// policyFileStatusText renders a policy file's status: "default, unreviewed"
// for Canary's untouched template, with a drift or error kept in front.
func policyFileStatusText(f rpc.PolicyFileStatus) string {
	if f.Review != rpc.PolicyReviewUnreviewed {
		return f.Status
	}
	switch f.Status {
	case "error", "drift":
		return f.Status + " (default, unreviewed)"
	default:
		return "default, unreviewed"
	}
}

func capitalFlowComparison(c rpc.CapitalStateReport, currency string) string {
	if c.StatementCumFlowsBase == nil || c.DeclaredCumFlowsBase == nil {
		return ""
	}
	return fmt.Sprintf("  cumulative flows    declared %14.2f %s  statement-authoritative %14.2f %s  (using %s)",
		*c.DeclaredCumFlowsBase, currency, *c.StatementCumFlowsBase, currency, c.FlowSource)
}

func reconcileEvidenceDetail(c rpc.CapitalStateReport) string {
	if c.StatementCumFlowsBase == nil || (c.LastReconcileReportID == "" && c.LastReconcileSource == "") {
		return ""
	}
	source := "human sign-off"
	if c.LastReconcileSource == rpc.ReconcileSourceAutomatic {
		source = "automatic"
	}
	return fmt.Sprintf(" (report %s, %s)", nonEmpty(c.LastReconcileReportID, "legacy"), source)
}

func ledgerNeverVerifiedMessage(c rpc.CapitalStateReport) string {
	if c.StatementCumFlowsBase != nil {
		return "  ledger check        never verified against broker statements — run `canary recon`; a qualifying clean report extends automatically, otherwise use human sign-off"
	}
	return "  ledger check        never verified against broker statements — run `canary recon`, then sign off the report it prints"
}

// capitalHeadline renders the tier as a sentence a human can act on, with
// the ladder thresholds pulled from the explain rows so the numbers always
// come from the same source every other surface uses.
func capitalHeadline(c rpc.CapitalStateReport, limits []risk.ConstitutionLimit) string {
	switch c.Tier {
	case risk.CapitalTierOK:
		return "OK — losses from the high-water mark are within your limits"
	case risk.CapitalTierWarn:
		return "WARNING — losses have crossed your early-warning line" + drawdownLadderHint(limits)
	case risk.CapitalTierBlock:
		return "BLOCK LINE CROSSED — risk-adding orders are refused; reducing, closing, cancelling and hedging stay open"
	case risk.CapitalTierUnapproved:
		return "NOT ARMED — the policy file is missing decisions (listed below)"
	default:
		return "UNKNOWN — a required input is missing or stale (details below); this never counts as OK"
	}
}

// policyIdentity joins a policy id with its version without mangling
// string versions ("rulebook-v2 v2" but "active-v1 risk-policy-v1").
func policyIdentity(id, version string) string {
	if version == "" {
		return id
	}
	for _, r := range version {
		if r < '0' || r > '9' {
			return id + " " + version
		}
	}
	return id + " v" + version
}

// drawdownLadderHint appends the warn/block thresholds when both exist.
// limitValue returns one constitution limit's rendered value, or "" when the
// policy does not list it.
func limitValue(limits []risk.ConstitutionLimit, key string) string {
	for _, l := range limits {
		if l.Key == key {
			return l.Value
		}
	}
	return ""
}

func drawdownLadderHint(limits []risk.ConstitutionLimit) string {
	var warn, block string
	for _, l := range limits {
		switch l.Key {
		case "drawdown.warn_consumed_pct":
			warn = l.Value
		case "drawdown.block_consumed_pct":
			block = l.Value
		}
	}
	if warn == "" || warn == "unapproved" || block == "" || block == "unapproved" {
		return ""
	}
	return fmt.Sprintf("  (warn at %s, block at %s)", warn, block)
}

func runPolicyCapitalEvent(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "policy capital-event")
	amount := fs.Float64("amount", 0, "amount in the policy base currency (deposit/withdrawal)")
	effectiveAt := fs.String("effective-at", "", "when the flow hit the account (YYYY-MM-DD or RFC3339; default now)")
	note := fs.String("note", "", "free-text note for the journal")
	report := fs.String("report", "", "recon report id being signed off (default: current report)")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 {
		return fail(env, "policy capital-event: exactly one of deposit|withdrawal|reconcile is required")
	}
	params := rpc.CapitalEventParams{Type: fs.Arg(0), AmountBase: *amount, Note: *note, Report: *report, Origin: env.Origin}
	if *effectiveAt != "" {
		t, err := parseFlexibleTime(*effectiveAt)
		if err != nil {
			return fail(env, "policy capital-event: %v", err)
		}
		params.EffectiveAt = t
	}
	return callPolicyWrite(ctx, env, api.RiskPolicyCapitalEvent, params, *jsonOut)
}

func runPolicyOverride(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "policy override")
	control := fs.String("control", "", "constitution key being excepted (see `canary policy show --explain`)")
	reason := fs.String("reason", "", "why this exception is justified (journaled verbatim)")
	hours := fs.Int("hours", 0, "override lifetime; capped by override.max_duration_hours")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	params := rpc.OverrideParams{Control: *control, Reason: *reason, Hours: *hours, Origin: env.Origin}
	return callPolicyWrite(ctx, env, api.RiskPolicyOverride, params, *jsonOut)
}

func runPolicyResetDrawdown(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "policy reset-drawdown")
	reason := fs.String("reason", "", "why risk resumes (journaled verbatim; the reset re-bases the peak)")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	params := rpc.ResetDrawdownParams{Reason: *reason, Origin: env.Origin}
	return callPolicyWrite(ctx, env, api.RiskPolicyResetDrawdown, params, *jsonOut)
}

func runPolicyCorrectPeak(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "policy correct-peak")
	fromStatements := fs.Bool("from-statements", false, "anchor the corrected peak to the retained-statement replay (evidence-based)")
	peak := fs.Float64("peak", 0, "explicit corrected peak in base currency (corrections may only lower the peak)")
	reason := fs.String("reason", "", "why the recorded peak is wrong (journaled verbatim; the latch is untouched)")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	params := rpc.CorrectPeakParams{FromStatements: *fromStatements, PeakBase: *peak, Reason: *reason, Origin: env.Origin}
	return callPolicyWrite(ctx, env, api.RiskPolicyCorrectPeak, params, *jsonOut)
}

func callPolicyWrite[P any](ctx context.Context, env *Env, method rpc.Method[P, rpc.RiskPolicyWriteResult], params P, jsonOut bool) int {
	var res rpc.RiskPolicyWriteResult
	if err := rpc.Call(ctx, env.Conn, method, params, &res); err != nil {
		return fail(env, "policy: %v", err)
	}
	if jsonOut {
		return printJSON(env, res)
	}
	fmt.Fprintln(env.Stdout, res.Message)
	if res.Override != nil {
		fmt.Fprintf(env.Stdout, "  %s  %s expires %s\n", res.Override.ID, res.Override.Control, res.Override.ExpiresAt.Local().Format("2006-01-02 15:04"))
	}
	return 0
}

func parseFlexibleTime(v string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("cannot parse time %q (use YYYY-MM-DD or RFC3339)", v)
}

func staleTag(stale bool) string {
	if stale {
		return "  [STALE]"
	}
	return ""
}

func deref(v *float64) float64 {
	if v == nil {
		return 0
	}
	return *v
}

func shortFingerprint(key string) string {
	if len(key) > 19 {
		return key[:19] + "…"
	}
	return key
}
