// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Cli-ref emits docs/docs/reference/cli.md from the CLI command
// registry. Source of truth is the Go code: cli.Catalog() carries the name,
// summary, usage line, flags, subcommands, guard class, and terminal-app
// support of every subcommand, mcp.ExcludedCLI carries the recorded
// reason a command has no MCP tool counterpart, and mcp.PartialCLI the split
// for a command MCP serves only in part.
//
// Invoked by the Make targets docs-regen (writes the file) and docs-check
// (writes to a tempfile, diffs against the checked-in copy, fails CI if they
// drift). The convention is: change the registry, regenerate, commit both in
// the same patch.
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/osauer/canary/v5/internal/cli"
	"github.com/osauer/canary/v5/internal/mcp"
)

const defaultOutput = "docs/docs/reference/cli.md"

// commandNotes carries the framing the registry cannot express. A command
// that can reach the broker must not read like an ordinary lookup on a public
// page, and a guard class on its own does not say that.
var commandNotes = map[string]string{
	"add": "`plan` checks a stock addition or opening; `preview` creates an exact order review for separate owner confirmation through the existing order path. Neither places an order. Choose exactly one of `--quantity` or `--max`. An optional `--stop-price` applies only to added shares, uses GTC regular-session instructions, and stays held until the entry fills completely. Existing protection requires a separate review.\n" +
		"\n" +
		"```sh\n" +
		"canary add plan SYNA --currency USD --limit 100 --quantity 3\n" +
		"canary add preview SYNA --currency USD --limit 100 --quantity 3 --stop-price 90 --json\n" +
		"```\n" +
		"\n" +
		"`market` and `call-plan` read exactly one JSON object from standard input and always return JSON, even without `--json`. Unknown fields, extra objects, positional arguments and stock-only flags are rejected. These are read-only broker requests. The examples below use synthetic identities: replace the stock symbol and use the exact returned call contract, including its broker identity.\n" +
		"\n" +
		"#### Stock quotes and call discovery\n" +
		"\n" +
		"```sh\n" +
		"canary add market --json <<'JSON'\n" +
		"{\n" +
		"  \"underlying\": {\n" +
		"    \"symbol\": \"SYNA\",\n" +
		"    \"sec_type\": \"STK\",\n" +
		"    \"currency\": \"USD\",\n" +
		"    \"exchange\": \"SMART\"\n" +
		"  },\n" +
		"  \"discover\": true\n" +
		"}\n" +
		"JSON\n" +
		"```\n" +
		"\n" +
		"| Request field | Meaning |\n" +
		"| --- | --- |\n" +
		"| `underlying` | Required stock contract: `symbol`, `sec_type: \"STK\"`, uppercase three-letter `currency`, `exchange: \"SMART\"`; optional known `con_id`. |\n" +
		"| `discover` | Optional boolean, default false. Discover call candidates for a USD stock. Omit for stock quotes alone. |\n" +
		"| `selected` | Optional exact call contract returned by discovery; refresh that selection. |\n" +
		"| `refresh` | Optional array of up to four `{\"horizon_days\": 30, \"contract\": {...}}` objects. Horizons must be unique and one of 14, 30, 60 or 120. Cannot be combined with `discover: true`. |\n" +
		"\n" +
		"Calls require USD. Each selected or refreshed contract must match the underlying symbol and carry its resolved `con_id`, `sec_type: \"OPT\"`, `currency: \"USD\"`, `exchange: \"SMART\"`, `expiry`, positive `strike`, `right: \"C\"`, `multiplier: 100` and `trading_class`. Copy the returned contract rather than assembling a broker identity.\n" +
		"\n" +
		"The response includes the resolved `underlying`, stock `quote`, `price_increments`, and optional `calls` or `selected` rows. Read `option_mode` (`live`, `planning`, or `unavailable`), `options_session`, and each row's `planning` or `unavailable` evidence. Closed-session planning prices are not executable quotes. Discovery grants no order authority or risk capacity.\n" +
		"\n" +
		"#### Size a selected call\n" +
		"\n" +
		"```sh\n" +
		"canary add call-plan --json <<'JSON'\n" +
		"{\n" +
		"  \"contract\": {\n" +
		"    \"symbol\": \"SYNA\",\n" +
		"    \"con_id\": 10001,\n" +
		"    \"sec_type\": \"OPT\",\n" +
		"    \"currency\": \"USD\",\n" +
		"    \"exchange\": \"SMART\",\n" +
		"    \"expiry\": \"20300118\",\n" +
		"    \"strike\": 100,\n" +
		"    \"right\": \"C\",\n" +
		"    \"multiplier\": 100,\n" +
		"    \"trading_class\": \"SYNA\"\n" +
		"  },\n" +
		"  \"limit_price\": 5.5,\n" +
		"  \"budget\": 5000,\n" +
		"  \"round_size\": false\n" +
		"}\n" +
		"JSON\n" +
		"```\n" +
		"\n" +
		"| Request field | Meaning |\n" +
		"| --- | --- |\n" +
		"| `contract` | Required exact USD SMART call returned by `market`; same contract fields as above, with expiry `YYYYMMDD` more than seven days away. |\n" +
		"| `limit_price` | Required positive premium per underlying share in USD; each standard contract represents 100 shares. |\n" +
		"| `budget` | Required positive total USD debit including the broker fee bound, at most 1000000000. |\n" +
		"| `round_size` | Optional boolean, default false. Round to the nearest five contracts while retaining quantities of one or two. Rounding can exceed the budget. |\n" +
		"\n" +
		"The options session must be open. Read `quantity`, `debit`, `fee_bound`, and `over_budget` before using a result; `debit` includes the fee bound. Sizing returns no submission token and reserves no money. An exact order preview and separate owner confirmation are still required.\n" +
		"\n" +
		"MCP exposes stock planning through `canary_add` and listing search through `canary_add_search`; `market`, `call-plan` and preview are CLI surfaces, not MCP tools.",
	"brief":  "The default view prioritizes assessment completeness, findings, dated context, and coverage gaps. `--details` retains the full Review/Ready evidence and input diagnostics; JSON retains all typed rows and the daemon-authored overview.",
	"regime": "Recorded readings from stale authority are explicit. `--explain` includes observation times, thresholds, calibration, and source diagnostics. JSON preserves detailed measurements; `--profiles` opts into large gamma arrays.",
	"stress": "The default view separates findings from coverage gaps. `--details` includes quiet evidence and diagnostics. Required-input failures remain nonzero exits, with full error detail available explicitly.",
	"order": "`status` reads one journaled order and `preview` mints a tokenized draft: it runs the broker WhatIf and never transmits, and a minted token is not submit eligibility. " +
		"`place`, `modify`, and `cancel` are broker writes: each requires an explicit human instruction for that exact order, and place/modify additionally consume a submit-eligible preview token through the daemon's ordinary admission gates (mode and account pins, caps, freeze, origin, journal). " +
		"The constrained proposal and opportunity surfaces remain the daemon-authored candidate paths; this family is the operator's direct gated path. " +
		"Every build serves `preview`; the standard build refuses `place`, `modify`, `cancel`, `tws-cancel` and `tws-modify` with `trading_disabled` before anything is sent.",
	"purge": "`canary purge SYMBOL`, `canary purge --all`, and `purge execute` close live positions through the broker. " +
		"They carry the same gate as `canary order`: an explicit human instruction for that exact action, in that moment. " +
		"`dry-run`, `status`, and `monitor` only read.",
	"proposals": "Proposals are advisory. Only `submit`, `submit-bundle` and `reduce` reach the broker; " +
		"each needs an explicit human instruction for that exact order, and the standard build refuses them.",
	"opportunities": "Opportunity detection is advisory. Only `exercise` reaches the broker; it needs an explicit human instruction for that exact action, and the standard build refuses it. `exercises` reads pending requests, revisions and available IBKR evidence. `reconcile-exercise REQUEST_REF REVISION --evidence EVIDENCE_ID --confirm-complete` records a human confirmation backed by matching broker records and sends no broker instruction; `--confirm-refused` in their place releases a request that IBKR refused. Both require an interactive human terminal; agents and MCP cannot run them. Uncertain or partial requests stay blocked. See [Exercise reconciliation](../operate/orders.md#exercise-reconciliation).",
	"trading":       "`status` reads the local trading gate and its blockers.",
	"stop": "Stopping is local process management: it signals the daemon and the app on this machine and reaches no broker. Orders already working stay at the broker, but nothing local watches them until the daemon runs again — no fills or cancels in the journal, no protection proposals, no phone alerts. " +
		"So `stop` asks before it stops a daemon that still has work in flight, the same work its own idle shutdown defers on, and `--yes` is how a script answers. " +
		"`--force` only escalates a stuck process from SIGTERM to SIGKILL after `--timeout`; it never widens what is stopped. " +
		"Stopping the daemon records a persistent stop intent for its socket. Ordinary CLI, MCP and app requests cannot start it again until `canary restart` clears that intent. MCP servers belong to the AI client that started them and are reported, never signalled.",
	"settings": "`show` reads. `set` writes a runtime preference, and the write path has its own gate: `trading.freeze` is accepted only from an interactive human terminal (the order limits live in `risk-policy.toml` `[order_limits]`, not in settings), and agent and paired-device origins are rejected. " +
		"The keys are listed in the [configuration reference](config.md).",
	"setups": "`options` reads in three steps: listed expiries; with `--expiry`, up to 21 listed call strikes around the underlying price, which carry no prices (`status: not_requested`); with `--strike`, the exact call. " +
		"Only that exact call carries a `quote`, read once within 5 seconds on a market-data line opened for this request: `status: quoted` with `bid`, `ask`, `as_of` and `data_type` when both sides are finite and positive, the bid is at most the ask, `as_of` is no more than 60 seconds old, and the broker labelled the data `live`, `delayed`, `frozen` or `delayed-frozen`. " +
		"Anything else is `status: missing` with no prices. A missing quote never fails the selection, and the order preview still prices any order.",
}

func main() {
	output := flag.String("o", defaultOutput, "output path (- for stdout)")
	flag.Parse()

	body := render(cli.Catalog())

	if *output == "-" {
		os.Stdout.WriteString(body)
		return
	}
	if err := os.WriteFile(*output, []byte(body), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "write:", err)
		os.Exit(1)
	}
}

// render produces the full markdown body for the command registry. Registry
// order is preserved throughout: it is the order of the help table, and it
// keeps `status` first.
func render(specs []cli.CommandSpec) string {
	out := &strings.Builder{}
	out.WriteString("# CLI reference\n\n")
	out.WriteString("*Generated by `internal/cmd/docgen/cli-ref`. Do not edit by hand. Run `make docs-regen` after changing `internal/cli/cli.go` or `internal/cli/catalog.go`.*\n\n")

	fmt.Fprintf(out, "`canary` is one binary with %d subcommands, listed here in registry order. ", len(specs))
	out.WriteString("`canary status` comes first on purpose: when anything else fails, it is the command that says whether the daemon is running and the gateway is reachable. ")
	out.WriteString("Running `canary` with no arguments prints the grouped command summary.\n\n")

	out.WriteString("Add `--json` to a data command for machine-readable output instead of a table. ")
	out.WriteString("Commands that accept `--watch` redraw on an interval set by `--rate`, as in `canary account --watch --rate 1s`. ")
	out.WriteString("Color is on for terminals and off for pipes; `NO_COLOR=1` turns it off, and `CANARY_COLOR=always` or `CANARY_COLOR=never` forces it either way.\n\n")

	out.WriteString("The flag tables below come from the shared command catalog. ")
	out.WriteString("Run `canary <command> --help` for the flags a command parses today, with their help text. That output is the authority if the two ever disagree.\n\n")

	out.WriteString("The guard column says what a command does: `read-only` reads and prints, `local` writes local setup or configuration state, and `confirm` reaches something a human has to decide first. ")
	out.WriteString("Where subcommands carry different guards, the summary shows the strictest one and the command's own section lists the split. ")
	out.WriteString("The guard is documentation of behavior, not the mechanism that enforces it. The real gates live in the CLI. ")
	out.WriteString("Standard builds have no broker-write path compiled in at all; they still preview orders, which creates no order. The separate trading build adds that path, and it still requires a verified gateway session, a submit-eligible preview token where one applies, a local journal entry, daemon authorization, and `trading.freeze` set to false. ")
	out.WriteString("Nothing on this page grants any of that.\n\n")

	out.WriteString("The group column is the heading a command appears under in `canary --help`: Desk is the account, its positions, orders and risk; Markets is broad-market regime and named-symbol technical evidence; System is running Canary itself. ")
	out.WriteString("It is a reading aid for a long command list and says nothing about what a command may do — that is the guard.\n\n")

	out.WriteString("## Failures with `--json`\n\n")
	out.WriteString("With `--json`, standard error holds JSON objects only, one per line, and a command that could not run leaves standard output empty. The line that carries `error` is the failure:\n\n")
	out.WriteString("```json\n{\"error\":\"account: timeout: the gateway did not answer\",\"code\":\"timeout\"}\n```\n\n")
	out.WriteString("| Field | Meaning |\n")
	out.WriteString("|-------|---------|\n")
	out.WriteString("| `error` | The message a person would read, without the program's name. Its wording can change; decide on `code`. |\n")
	fmt.Fprintf(out, "| `code` | A stable code: `%s` for a command line that could not be read, `%s` for a daemon that could not be reached or started, otherwise the code the daemon gave its refusal, such as `gateway_unavailable`, `timeout` or `trading_disabled`. Absent when the failure has none. |\n", cli.CodeUsage, cli.CodeDaemonUnavailable)
	out.WriteString("| `reason` | Why, within `code`: for a refused order the code of the first gate that refused it, or a reason of its own such as `preview_token_expired`, `broker_session_changed` or `order_refused`. Absent when `code` says it all. |\n")
	out.WriteString("| `blockers` | The gates that refused an order, each with a `code`, a `message` and sometimes an `action`. |\n")
	out.WriteString("| `hint` | What to run next, when there is something to run. |\n\n")
	out.WriteString("A line that carries `warning` instead is not a failure: for example a CLI and a daemon of different versions. ")
	out.WriteString("The exit status is 0 for success, 1 for a failure at run time and 2 for a command line that could not be read. ")
	out.WriteString("`canary restart` and `canary stop` can also print, on standard output, the result of the stages that ran before a later one failed. A command whose result is itself bad news prints that result and exits 1 without an `error` line, as `canary status` does while the gateway is not connected. A refused order is an answer too, but it exits 0 with `--json`: read `accepted` in the reply.`canary app` and its subcommands still report failures as text.\n\n")

	out.WriteString("## Command summary\n\n")
	out.WriteString("| Command | Group | Summary | Guard | MCP tool |\n")
	out.WriteString("|---------|-------|---------|-------|----------|\n")
	for _, spec := range specs {
		counterpart := "yes"
		if _, cliOnly := mcp.ExcludedCLI[spec.Name]; cliOnly {
			counterpart = "CLI only"
		} else if _, partly := mcp.PartialCLI[spec.Name]; partly {
			counterpart = "partly"
		}
		fmt.Fprintf(out, "| [`canary %s`](#canary-%s) | %s | %s | `%s` | %s |\n",
			spec.Name, spec.Name, groupTitle(spec.Group), escapeTable(spec.Summary), strictestGuard(spec), counterpart)
	}
	out.WriteString("\n")

	for _, spec := range specs {
		renderCommand(out, spec)
	}
	return strings.TrimRight(out.String(), "\n") + "\n"
}

// renderCommand emits one command section: summary, safety framing where the
// command can reach the broker, guard and MCP status, usage, subcommands,
// and flags.
func renderCommand(out *strings.Builder, spec cli.CommandSpec) {
	fmt.Fprintf(out, "## `canary %s`\n\n", spec.Name)
	fmt.Fprintf(out, "%s.\n\n", strings.TrimRight(spec.Summary, "."))

	if note := commandNotes[spec.Name]; note != "" {
		fmt.Fprintf(out, "%s\n\n", note)
	}

	fmt.Fprintf(out, "Guard `%s`", spec.Guard)
	if strict := strictestGuard(spec); strict != spec.Guard {
		fmt.Fprintf(out, ", with `%s` subcommands", strict)
	}
	out.WriteString(". ")
	if reason, cliOnly := mcp.ExcludedCLI[spec.Name]; cliOnly {
		fmt.Fprintf(out, "CLI only, with no MCP tool: %s.\n\n", strings.TrimRight(reason, "."))
	} else if split, partly := mcp.PartialCLI[spec.Name]; partly {
		fmt.Fprintf(out, "%s.\n\n", strings.TrimRight(split, "."))
	} else if spec.Name == "opportunities" {
		out.WriteString("MCP exposes advisory opportunity snapshots and discovery refresh only; exercise reconciliation is CLI only.\n\n")
	} else {
		out.WriteString("Also available as an MCP tool.\n\n")
	}

	if spec.Usage != "" {
		// Usage strings separate alternative invocations with " | ". One
		// alternative per line keeps the long ones readable; enum values such
		// as `us|de` carry no spaces and are left alone.
		fmt.Fprintf(out, "```text\n%s\n```\n\n", strings.ReplaceAll(spec.Usage, " | ", "\n"))
	}

	renderSubcommands(out, spec)

	if len(spec.Flags) == 0 {
		fmt.Fprintf(out, "*The catalog records no flags. Run `canary %s --help` for what the command parses.*\n\n", spec.Name)
		return
	}
	out.WriteString("**Flags**\n\n")
	out.WriteString("| Flag | Takes a value | Allowed values |\n")
	out.WriteString("|------|---------------|----------------|\n")
	for _, f := range spec.Flags {
		takes := "no"
		if f.TakesValue {
			takes = "yes"
		}
		values := "-"
		if len(f.Values) > 0 {
			quoted := make([]string, len(f.Values))
			for i, v := range f.Values {
				quoted[i] = "`" + v + "`"
			}
			values = strings.Join(quoted, ", ")
		}
		fmt.Fprintf(out, "| `--%s` | %s | %s |\n", f.Name, takes, values)
	}
	out.WriteString("\n")
}

// renderSubcommands lists the nested command words. The per-subcommand guard
// column only appears when the subcommands disagree with each other; a uniform
// set is already covered by the command's own guard line.
func renderSubcommands(out *strings.Builder, spec cli.CommandSpec) {
	if len(spec.Subcommands) == 0 {
		return
	}
	uniform := true
	for _, sub := range spec.Subcommands[1:] {
		if sub.Guard != spec.Subcommands[0].Guard {
			uniform = false
			break
		}
	}
	if uniform {
		names := make([]string, len(spec.Subcommands))
		for i, sub := range spec.Subcommands {
			names[i] = "`" + sub.Name + "`"
		}
		fmt.Fprintf(out, "Subcommands: %s.\n\n", strings.Join(names, ", "))
		return
	}
	out.WriteString("**Subcommands**\n\n")
	out.WriteString("| Subcommand | Guard |\n")
	out.WriteString("|------------|-------|\n")
	for _, sub := range spec.Subcommands {
		fmt.Fprintf(out, "| `%s` | `%s` |\n", sub.Name, sub.Guard)
	}
	out.WriteString("\n")
}

// guardRank orders the guard classes from least to most restrictive. A
// command whose own guard is read-only can still own a confirm subcommand,
// so the summary reports the strictest reachable class rather than the
// command's own.
var guardRank = map[cli.GuardClass]int{
	cli.GuardReadOnly: 0,
	cli.GuardLocal:    1,
	cli.GuardConfirm:  2,
}

// groupTitle renders a help group the way the terminal listing heads it.
func groupTitle(group cli.HelpGroup) string {
	for _, spec := range cli.HelpGroups() {
		if spec.Group == group {
			return spec.Title
		}
	}
	return string(group)
}

func strictestGuard(spec cli.CommandSpec) cli.GuardClass {
	strictest := spec.Guard
	for _, sub := range spec.Subcommands {
		if guardRank[sub.Guard] > guardRank[strictest] {
			strictest = sub.Guard
		}
	}
	return strictest
}

// escapeTable escapes characters that would break a markdown table row.
func escapeTable(s string) string {
	s = strings.ReplaceAll(s, "|", "\\|")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}
