// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package policyfiles

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// testOrderLimitsTOML is a complete [order_limits] table for a test policy
// file; the protective SELL stops of the trading rigs need allow_stock_short.
const testOrderLimitsTOML = `
[order_limits]
max_order_floor_base = 10000.0
max_order_pct_nlv = 5.0
max_order_ceiling_base = 100000.0
max_option_contracts = 5
allow_stock_short = true
allow_option_sell_to_open = false
max_bond_maturity_years = 30
reduce_allowance_pct = 1.0
reduce_option_allowance_pct = 5.0
max_staged_waiting = 5
max_staged_per_day = 20
`

const validRiskPolicyTOML = `
kind = "ibkr.risk_policy"
schema_version = 1
policy_id = "risk-constitution"
policy_version = 1

[capital]
base_currency = "EUR"
protected_floor = 200000.0
declared_risk_capital = 50000.0
max_equity_age_minutes = 240
max_unreconciled_days = 7

[drawdown]
warn_consumed_pct = 15.0
block_consumed_pct = 30.0
block_enforcement = "hard"

[override]
max_duration_hours = 24

[recon]
amount_tolerance_pct = 0.5
amount_tolerance_min = 5.0
date_window_business_days = 3
max_report_age_days = 4

[cadence.morning]
class = "advisory"
`

func validRiskPolicyV3TOML() string {
	v3 := strings.Replace(validRiskPolicyTOML, "policy_version = 1", "policy_version = 3", 1)
	return strings.Replace(v3, "max_report_age_days = 4", "max_report_age_days = 4\nmax_equity_divergence_pct = 1.0", 1)
}

const mandateTableTOML = `
[mandate]
max_loss_pct = 30.0
vol_target_pct = 15.0
tax_reserve_base = 70000.0
started_at = "2026-10-14"
gap_shock_pct = 25.0
gap_room_pct = 33.3

[mandate.sleeves]
owner_vol_pct = 7.0
core_vol_pct = 6.0
overlay_vol_pct = 4.0
`

// schema2ConstitutionTOML is a current-format constitution the mandate can
// be appended to.
func schema2ConstitutionTOML() string {
	s := strings.Replace(validRiskPolicyV3TOML(), "schema_version = 1", "schema_version = 2", 1)
	s = strings.Replace(s, `kind = "ibkr.risk_policy"`, `kind = "canary.risk_policy"`, 1)
	return strings.Replace(s, "policy_version = 3", "policy_version = 5", 1)
}

const orderLimitsMigrationConstitution = `kind = "canary.risk_policy"
schema_version = 2
policy_id = "risk-constitution"
policy_version = 5

[capital]
base_currency = "EUR"
protected_floor = 1000.0

[override]
max_duration_hours = 24
`

func decodeTestConstitution(t *testing.T, data []byte) risk.Constitution {
	t.Helper()
	if err := parseConstitutionPolicy(data); err != nil {
		t.Fatalf("migrated constitution does not load: %v\n%s", err, data)
	}
	var c risk.Constitution
	if _, err := toml.Decode(string(data), &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func writeRulebookTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

const cashPolicyTestFile = `kind = "canary.protection_policy"
schema_version = 1
policy_id = "protection-test"
policy_version = 14

[authority]
close_reduce_only = true
auto_submit = false
veto_window = "30m"

[buckets.trailing_stop]
enabled = true

# Cash management, as the owner keeps it.
[cash]
confirmation_window = "10m"

[cash.sweep]  # my sweep
enabled = true
mode = "shadow"
reserve_floor_base = 10000.0
reserve_pct_nlv = 10.0
min_order_notional = 20000.0
max_order_notional = 50000.0  # chosen after the review
max_order_pct_nlv = 10.0
order_step_base = 1000.0  # written by Canary v9.9.9; the sweep reads it from this file only
keep_cash = 5000.0
bills_exempt_from_trading_max_notional = true
no_buy_while_borrowed = true

[cash.sweep.currency.GBP]
keep_cash = 8000.0

# Currency leveling: repays a borrowed currency.
[cash.leveling]
enabled = false
trigger_base = 10000.0
cushion_base = 250.0
max_slippage_bp = 2.0
payback_days = 30
`

// Synthetic bill identifiers with valid check digits; none names a real
// security.
const (
	synthCUSIP35  = "912797ZZ3"
	synthCUSIP60  = "912797ZY6"
	synthCUSIP90  = "912797ZX8"
	synthCUSIPOld = "912797ZW0"
	synthDEBill   = "DE000BU0ZZ19"
	synthDEBill2  = "DE000BU0ZZ27"
	synthFRBill   = "FR0128ZZZZ13"
	synthGBBill   = "GB00ZZZZZZ11"
)

// levelingPolicy is the table at the values policy ensure writes, enabled.
func levelingPolicy() *CurrencyLeveling {
	p := defaultCurrencyLevelingPolicy()
	p.Enabled = true
	return p
}

// budgetTestPolicy enables the governor with the product manager's caps
// (40% total, 15% per line) unless a test overrides them. The option-exit
// bucket stays at the embedded default (disabled, no standing
// classification), which is the state a desk that never enabled option exits
// runs in — the governor must still find protection legs.
func budgetTestPolicy(mode string, totalPct, perLinePct float64) Protection {
	p := DefaultProtection()
	p.PolicyVersion = 9
	p.Buckets.ThetaHygiene.Enabled, p.Buckets.RiskReduction.Enabled, p.Buckets.TrailingStop.Enabled = false, false, false
	p.Buckets.BudgetReduction = &BudgetReduction{Enabled: true, Mode: mode, PremiumAtRiskPctOfRiskCapital: totalPct, PerLinePctOfRiskCapital: perLinePct, MaxOrderNotional: 1e9}
	return p
}

func optionExitTestTime() time.Time {
	// Wednesday 10:00 America/New_York during the listed-options session.
	return time.Date(2026, 8, 12, 14, 0, 0, 0, time.UTC)
}

func enabledOptionExitPolicy() Protection {
	pol := DefaultProtection()
	pol.PolicyVersion = 5
	pol.Buckets.TrailingStop.Options.Enabled = true
	pol.Buckets.TrailingStop.Options.limitOffsetExplicit = true
	pol.Buckets.TrailingStop.Options.DirectionalIntents = []DirectionalIntent{{
		ConID: 42, Reason: "standalone directional option",
		ApprovedAt: optionExitTestTime().Add(-time.Hour), ExpiresAt: optionExitTestTime().Add(24 * time.Hour),
	}}
	return pol
}

// mandateTestNow is a Wednesday during the US session, so the last completed
// session is the Tuesday before it.
var mandateTestNow = time.Date(2026, 10, 14, 15, 0, 0, 0, time.UTC)

var deltaTestScope = stateio.BrokerScope{Account: "DU1234567", Mode: rpc.AccountModePaper}

const (
	protectionTestCalls  = 9811
	protectionTestCallsB = 9812
	protectionTestPuts   = 9821
	protectionTestShort  = 9831
)

// protectionTestBook is a book of bought calls under index protection sized
// for more than it holds: SYNA calls carry +500,000 EUR of delta, SYNB calls
// +300,000 EUR, the hedge-listed puts −1,000,000 EUR, so the whole book
// leans short by 200,000 EUR. extra rows join it.
func protectionTestBook(extra ...rpc.PositionView) *rpc.PositionsResult {
	option := func(symbol string, conID int, right string, qty, delta, spot float64) rpc.PositionView {
		return rpc.PositionView{Symbol: symbol, SecType: rpc.SecTypeOption, ConID: conID, Currency: "EUR", Quantity: qty, Multiplier: 100,
			Mark: 3, MarketValue: 300 * qty, Expiry: "20270115", Strike: 100, Right: right, Delta: new(delta), Underlying: new(spot)}
	}
	hedge := risk.DefaultRulebookPolicy().HedgeSymbols[0]
	pos := &rpc.PositionsResult{
		AsOf: mandateTestNow,
		Authority: &rpc.AccountDataAuthority{Availability: rpc.AccountDataAvailable, Freshness: rpc.AccountDataFreshnessCurrent,
			Scope: rpc.AccountDataScope{AccountID: deltaTestScope.Account, AccountMode: deltaTestScope.Mode}},
		Portfolio: &rpc.PositionsPortfolio{BaseCurrency: "EUR"},
		Options: []rpc.PositionView{
			option("SYNA", protectionTestCalls, "C", 100, 0.5, 100),
			option("SYNB", protectionTestCallsB, "C", 60, 0.5, 100),
			option(hedge, protectionTestPuts, "P", 40, -0.5, 500),
		},
	}
	for _, row := range extra {
		if row.SecType == rpc.SecTypeOption {
			pos.Options = append(pos.Options, row)
		} else {
			pos.Stocks = append(pos.Stocks, row)
		}
	}
	return pos
}

// futureTestHedge is a held short of the index future worth short EUR of
// delta at a rate of 0.5: 5 USD a point at 5,000.
func futureTestHedge(contracts float64) rpc.PositionView {
	return rpc.PositionView{Symbol: bookdelta.IndexFutureSymbol, SecType: rpc.SecTypeFuture, ConID: 9851, Currency: "USD", FXRate: new(0.5),
		Quantity: -contracts, Multiplier: 5, Mark: 5000, MarketValue: -contracts * 25000, Expiry: "20261218"}
}
