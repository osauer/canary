// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Canaryvet is Canary's incremental go vet plugin (-vettool): the shared
// analyzers of github.com/osauer/vetrules bound to Canary's architecture and
// shape-debt ratchets, plus Canary's typed RPC dispatch check and optional SQL
// transaction rollback listing.
package main

import (
	"maps"
	"slices"

	"github.com/osauer/vetrules"
	"golang.org/x/tools/go/analysis/unitchecker"
)

var canaryConfig = vetrules.Config{
	Modules:  []string{"github.com/osauer/canary/v5", "canary.test"},
	SkipDirs: []string{"pkg/futu/internal/pb"},
}

var pureCorePackages = []string{
	"internal/core",
	"internal/earningsdates",
	"internal/edge",
	"internal/financing",
	"internal/mandate",
	"internal/regime",
	"internal/regimerows",
	"internal/register",
	"internal/risk",
	"internal/rpc",
	"internal/rpc/api",
	"internal/scorecard",
	"internal/setups",
	"internal/strategy",
	"internal/stress",
	"internal/wording",
	"pkg/canaryrpc",
}

var inputPackages = []string{
	"internal/breadth/spx",
	"internal/chainrec",
	"internal/flexstmt",
	"internal/ibkrledger",
	"internal/macrosource",
	"internal/marketcal",
}

var supportPackages = []string{
	"internal/config",
	"internal/dial",
	"internal/discover",
	"internal/feedback",
	"internal/logepisode",
	"internal/loglevel",
	"internal/logrotate",
	"internal/procinfo",
	"internal/productidentity",
	"internal/publichttp",
	"internal/redact",
	"internal/update",
	"internal/xdgcache",
}

var adapterPackages = []string{
	"internal/agentconfig",
	"internal/agentguard",
	"internal/app/...",
	"internal/cli",
	"internal/mcp",
	"internal/reportingsetup",
	"pkg/canary",
}

// legacyPureCoreClockCaps caps the 5 pre-existing zero-time fallbacks in pure
// packages; no pure file may exceed its cap and no other pure file may call
// time.Now, time.Since or time.Until.
var legacyPureCoreClockCaps = map[string]int{
	"internal/rpc/compact.go":      1,
	"internal/stress/fetch.go":     1,
	"internal/stress/market.go":    1,
	"internal/stress/portfolio.go": 1,
	"internal/stress/stress.go":    1,
}

// legacyDaemonPartClockFiles are the existing daemon-part files whose exact
// per-file call counts are ratcheted down in tools/daemonshape ([clock] in
// shape-debt.txt). TestAllowlistsMatchCurrentDebt locks this map to [clock].
var legacyDaemonPartClockFiles = map[string]bool{
	"alertshadow/composer.go":        true,
	"bondline/directory.go":          true,
	"bondsource/german_bills.go":     true,
	"bondsource/german_cache.go":     true,
	"bondsource/us_bills.go":         true,
	"cashplan/ledger.go":             true,
	"corestore/chart_cache.go":       true,
	"corestore/earnings_events.go":   true,
	"corestore/event_receipt.go":     true,
	"corestore/events.go":            true,
	"corestore/observations.go":      true,
	"corestore/orders.go":            true,
	"corestore/retention.go":         true,
	"corestore/salvage.go":           true,
	"corestore/setup_coverage.go":    true,
	"corestore/state.go":             true,
	"corestore/statements.go":        true,
	"corestore/store.go":             true,
	"corestore/upgrade.go":           true,
	"earnings/cache.go":              true,
	"earnings/releases.go":           true,
	"flexfetch/lane.go":              true,
	"flexstatements/check.go":        true,
	"flexstatements/retain.go":       true,
	"fxrates/store.go":               true,
	"gammastore/gamma_oi_store.go":   true,
	"gammazero/cache.go":             true,
	"gammazero/combine.go":           true,
	"gammazero/compute.go":           true,
	"gammazero/fetch.go":             true,
	"gammazero/option_inputs.go":     true,
	"gammazero/quality.go":           true,
	"gammazero/read.go":              true,
	"gammazero/service.go":           true,
	"holdings/sector_tables.go":      true,
	"ibkrpoll/ibkrpoll.go":           true,
	"marketevents/borrow_fee_ftp.go": true,
	"marketevents/inventory.go":      true,
	"marketevents/options.go":        true,
	"marketlines/marketlines.go":     true,
	"optionchain/expiries.go":        true,
	"optionchain/legs.go":            true,
	"optionchain/lines.go":           true,
	"orderbook/journal.go":           true,
	"policyfiles/check.go":           true,
	"policyfiles/dir_adopt.go":       true,
	"policyfiles/files.go":           true,
	"policyfiles/rulebook_edit.go":   true,
	"quotes/bars.go":                 true,
	"quotes/brief.go":                true,
	"quotes/price.go":                true,
	"quotes/session.go":              true,
	"quotes/settled.go":              true,
	"regimecore/history_cache.go":    true,
	"regimecore/metadata.go":         true,
	"regimecore/series_cache.go":     true,
	"regimecore/snapshot_cache.go":   true,
	"regimecore/sources.go":          true,
	"regimecore/streaks.go":          true,
	"regimecore/testseams.go":        true,
	"regimequality/gamma.go":         true,
	"rulefacts/names.go":             true,
}

// legacyRawSaveFiles are the files that still write a stored document by a raw
// store call. tools/daemonshape ratchets the calls in each down ([save] in
// shape-debt.txt); TestAllowlistsMatchCurrentDebt locks this map to that
// section and to its accepted entries.
var legacyRawSaveFiles = map[string]bool{
	"internal/breadth/spx/members.go":                      true,
	"internal/breadth/spx/store.go":                        true,
	"internal/daemon/accountday/close.go":                  true,
	"internal/daemon/accountday/feed.go":                   true,
	"internal/daemon/accountday/samples.go":                true,
	"internal/daemon/alertshadow/episode_registry.go":      true,
	"internal/daemon/broker_permissions.go":                true,
	"internal/daemon/cash_sweep_preferences.go":            true,
	"internal/daemon/cash_sweep_trace.go":                  true,
	"internal/daemon/cashplan/fees.go":                     true,
	"internal/daemon/charthistory/store.go":                true,
	"internal/daemon/closeseries/store.go":                 true,
	"internal/daemon/core_resolve.go":                      true,
	"internal/daemon/core_store_cutover.go":                true,
	"internal/daemon/desk_authority.go":                    true,
	"internal/daemon/earnings/store.go":                    true,
	"internal/daemon/earnings/terminal.go":                 true,
	"internal/daemon/edge_authority.go":                    true,
	"internal/daemon/edge_forward_tests.go":                true,
	"internal/daemon/edge_levels.go":                       true,
	"internal/daemon/edge_session_stamps.go":               true,
	"internal/daemon/exercise_reconcile.go":                true,
	"internal/daemon/exercise_release.go":                  true,
	"internal/daemon/flexstatements/check.go":              true,
	"internal/daemon/holding_locks.go":                     true,
	"internal/daemon/mandate_episode.go":                   true,
	"internal/daemon/mandate_status.go":                    true,
	"internal/daemon/marketevents/fee_rate_store.go":       true,
	"internal/daemon/marketevents/store.go":                true,
	"internal/daemon/markettape/archive.go":                true,
	"internal/daemon/order_staging_store.go":               true,
	"internal/daemon/platform_settings.go":                 true,
	"internal/daemon/policy_files_start.go":                true,
	"internal/daemon/proposal_automatic.go":                true,
	"internal/daemon/proposal_currency_leveling_bundle.go": true,
	"internal/daemon/proposal_prepared.go":                 true,
	"internal/daemon/proposal_queue.go":                    true,
	"internal/daemon/proposallog/store.go":                 true,
	"internal/daemon/push_delivery_proof.go":               true,
	"internal/daemon/regime_projection_recovery.go":        true,
	"internal/daemon/regimecore/decision_projection.go":    true,
	"internal/daemon/regimecore/snapshot_cache.go":         true,
	"internal/daemon/replay_history.go":                    true,
	"internal/daemon/riskcapital/nudge_store.go":           true,
	"internal/daemon/riskcapital/risk_capital_state.go":    true,
	"internal/daemon/setuprecord/coverage.go":              true,
	"internal/daemon/setuprecord/markouts.go":              true,
	"internal/daemon/stateio/stateio.go":                   true,
	"internal/daemon/strategy_target.go":                   true,
	"internal/daemon/watchlist.go":                         true,
}

func canaryClockRules() vetrules.ClockRules {
	pkgs := make([]string, 0, len(pureCorePackages)+1)
	pkgs = append(pkgs, pureCorePackages...)
	pkgs = append(pkgs, "internal/daemon/")
	skip := make([]string, 0, len(legacyDaemonPartClockFiles))
	for rel := range legacyDaemonPartClockFiles {
		skip = append(skip, "internal/daemon/"+rel)
	}
	return vetrules.ClockRules{
		Packages:  pkgs,
		Keep:      legacyPureCoreClockCaps,
		SkipFiles: skip,
	}
}

func canaryLayers() vetrules.LayerRules {
	verdictCallers := make([]string, 0, len(pureCorePackages)+2)
	verdictCallers = append(verdictCallers, "internal/daemon/...", "regimelab/...")
	verdictCallers = append(verdictCallers, pureCorePackages...)
	rawSavers := append([]string{"internal/daemon/corestore"}, slices.Sorted(maps.Keys(legacyRawSaveFiles))...)
	const verdictMsg = "readers must fetch the daemon's computed verdict over RPC instead of evaluating locally"

	return vetrules.LayerRules{
		RequireClassified: []string{"internal/"},
		UnclassifiedHint:  "tools/canaryvet/main.go (architecture.md)",
		ClassifiedOnly:    []string{"internal/daemon/...", "internal/cmd/..."},
		Layers: []vetrules.Layer{
			{
				Name:     "pure package",
				Packages: pureCorePackages,
				Pure:     true,
				ForbidImports: []string{
					"internal/app/...", "internal/broker/...", "internal/cli",
					"internal/daemon/...", "internal/dial", "internal/mcp",
					"pkg/futu/...", "pkg/ibkr/...",
				},
				ForbidReason: "keep pure domain cores independent of runtime, broker and adapter packages (architecture.md)",
			},
			{
				Name:          "broker read seam",
				Packages:      []string{"internal/broker"},
				Pure:          true,
				ForbidImports: []string{"internal/daemon/...", "internal/rpc/...", "pkg/futu/...", "pkg/ibkr/..."},
				ForbidReason:  "keep internal/broker transport-neutral (architecture.md)",
			},
			{
				Name:          "broker adapter",
				Packages:      []string{"internal/broker/"},
				ForbidImports: []string{"internal/daemon/...", "internal/rpc/..."},
				ForbidReason:  "broker adapters must not depend on RPC or daemon packages (architecture.md)",
			},
			{
				Name:     "wire client",
				Packages: []string{"pkg/ibkr", "pkg/futu"},
				ForbidImports: []string{
					"internal/app/...", "internal/cli", "internal/daemon/...",
					"internal/mcp", "internal/risk/...", "internal/rpc/...",
				},
				ForbidReason: "wire clients must not import policy, RPC, daemon or adapter packages (architecture.md)",
			},
			{
				Name:             "adapter",
				Packages:         adapterPackages,
				ForbidStdImports: []string{"database/sql"},
				ForbidStdReason:  "state belongs to the daemon",
				ForbidImports:    []string{"internal/broker/...", "internal/daemon/...", "pkg/futu/...", "pkg/ibkr/..."},
				ForbidReason:     "communicate through RPC contracts instead of importing runtime or broker packages directly (architecture.md)",
				AllowEdges:       []string{"internal/cli -> internal/daemon/policyfiles"},
			},
			{
				Name:     "input package",
				Packages: inputPackages,
				ForbidImports: []string{
					"internal/app/...", "internal/broker/...", "internal/cli",
					"internal/daemon/...", "internal/mcp", "internal/risk/...",
					"pkg/futu/...", "pkg/ibkr/...",
				},
				ForbidReason: "input packages must not decide policy or import runtime/adapter packages (architecture.md)",
				AllowEdges:   []string{"internal/breadth/spx -> internal/daemon/corestore"},
			},
			{
				Name:          "support package",
				Packages:      supportPackages,
				ForbidImports: []string{"internal/broker/...", "internal/daemon/...", "internal/risk/...", "pkg/futu/...", "pkg/ibkr/..."},
				ForbidReason:  "support packages hold no broker, risk or daemon state (architecture.md)",
			},
		},
		Symbols: []vetrules.SymbolRule{
			{Package: "internal/stress", Symbols: []string{"Compose", "ComputeStress"}, AllowIn: verdictCallers, Message: verdictMsg},
			{Package: "internal/regime", Symbols: []string{"BuildClusterBands", "BuildPosture", "BuildLifecycle", "BuildSourceHealth", "Headline"}, AllowIn: verdictCallers, Message: verdictMsg},
			{Package: "internal/rpc", Symbols: []string{"CompactPositionsRisk"}, AllowIn: verdictCallers, Message: verdictMsg},
			{Package: "internal/scorecard", Symbols: []string{"Evaluate", "BuildLedger", "PosteriorAbove", "EValue", "ImpliedVol"}, AllowIn: verdictCallers, Message: verdictMsg},
			{Package: "internal/edge", Symbols: []string{"PositionChanges"}, AllowIn: verdictCallers, Message: verdictMsg},
			{Package: "internal/mandate", Symbols: []string{"Evaluate", "EvaluateCapital", "WithLeg"}, AllowIn: verdictCallers, Message: verdictMsg},
			{Package: "internal/core", Symbols: []string{"Measure", "MeasureWith", "SizeTarget", "Guard", "GuardWith", "Headroom", "Decide", "DigestFor", "Replay"}, AllowIn: verdictCallers, Message: verdictMsg},
			{Package: "internal/register", Symbols: []string{"Resolve"}, AllowIn: verdictCallers, Message: verdictMsg},
			{
				MethodPattern:   `^(Submit(Paper)?Order|Cancel(Paper)?Order|StageOrder|PlaceOrder|PreviewOrderWhatIf)`,
				ForbidIn:        []string{"internal/broker/...", "pkg/futu"},
				ForbidDeclareIn: []string{"pkg/futu"},
				Message:         "read-only broker surface must not declare or reference broker write methods",
			},
			{
				MethodPattern: `^(CompareAndSwapStateDocument|SaveChartCache|SaveSetupCoverage)$`,
				AllowIn:       rawSavers,
				Message:       "it writes whether or not anything changed; call corestore.Store.SaveStateDocument and declare the kind's rule in internal/daemon/corestore/save_rules.go",
			},
			{
				MethodPattern: `^(CompareAndSwapStateDocumentWith(Events|Observations|BoundObservations)|AppendEventsAtStateRevision)$`,
				AllowIn:       rawSavers,
				Message:       "it writes whether or not anything changed; call corestore.Store.SaveStateDocument, or, for an event or observation that must land with the document, list the file with that reason (internal-docs/guides/daemon-shape.md)",
			},
		},
	}
}

func main() {
	unitchecker.Main(
		vetrules.NoContextTODO(canaryConfig),
		vetrules.NoJunkDrawer(canaryConfig),
		vetrules.NoAmbientClock(canaryConfig, canaryClockRules()),
		vetrules.Layers(canaryConfig, canaryLayers()),
		vetrules.CheckLocks(canaryConfig, "internal/daemon/"),
		TypedRPCSendsAnalyzer,
		DomainSafetyAnalyzer,
	)
}
