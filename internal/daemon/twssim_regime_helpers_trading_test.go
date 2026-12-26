// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// The regime's inputs a scenario moves, by the simulator's contract ids.
const (
	regimeVIX = 13455763
	regimeHYG = 43652089
)

// VIX against the book's VIX3M of 19.4: in healthy contango, and inverted past
// the 1.05 ratio at which the term row confirms on its first session. The
// quote's previous close follows the price, so neither is a move on the day.
const (
	regimeVIXCalm     = 15.0
	regimeVIXInverted = 21.0
)

// regimeBook is twssim.IndexProtectedBook (rule 12 passes in the calm band and
// fails in the confirmed one) with HYG falling into its price: its last
// settled close is about 2% under its 50-day average while SPY stands near its
// high. That red is a co-sign: context while no witness stands, and the second
// confirmation once VIX inverts.
func regimeBook(t *testing.T) *twssim.Book {
	t.Helper()
	book := twssim.IndexProtectedBook(simNow(t))
	hyg, ok := book.Contract(regimeHYG)
	if !ok {
		t.Fatal("the book lists no HYG")
	}
	hyg.Drift = -0.0008
	book.AddInstrument(hyg)
	return book
}

// startRegimeDesk starts a desk whose Rulebook stage comes only from the real
// regime projection: the calm latches are off, the market-data inputs are the
// simulator's quotes and bars, the snapshot refreshes every few seconds
// (CANARY_SIM_REGIME_FRESH_FOR), and the breadth engine measures the book's
// own listed stocks over the wire instead of the S&P 500's members, whose
// history takes over an hour to pace. Dealer gamma stays unread: the simulator
// lists no index option chains. It is one broken input, below the two that
// blank a stage. It returns once the projection has read the calm stage.
func startRegimeDesk(t *testing.T, edit func(dir string)) *simDesk {
	t.Helper()
	requireSimTier(t)
	clearSimulationAtEnd(t)
	t.Setenv(envSimRegimeFreshFor, "3s")
	// VIX3M is published from 09:31 on the session's own clock. The session's
	// zone is chosen so that it is noon there now, whatever the hour here.
	now := time.Now()
	utc := now.UTC()
	zone := time.FixedZone("SIM", int((12*time.Hour - utc.Sub(utc.Truncate(24*time.Hour))).Seconds()))
	open := marketcal.Window{Open: now.Add(-time.Hour).In(zone), Close: now.Add(6 * time.Hour).In(zone)}
	marketcal.SimulateSession(marketcal.MarketUSEquity, open)
	marketcal.SimulateSession(marketcal.MarketUSOptions, open)
	// The broker answers no handshake until breadth has its members: the engine
	// takes its list when the first session is ready, and a pass begun on the
	// S&P 500's would not end within the scenario.
	members := make(chan struct{})
	answer := sync.OnceFunc(func() { close(members) })
	t.Cleanup(answer)
	clock := func() time.Time { <-members; return time.Now() }
	d := startSimDeskPolicies(t, twssim.Options{Book: regimeBook(t), Now: clock}, false, edit)
	d.srv.sim.regimeDriven.Store(true)
	d.srv.breadthLane.breadth.SetMembers([]string{"SPY", "SYNA", "SYNB", "SYNX"})
	answer()
	d.waitFor("a ready session against the simulator", 30*time.Second, func() bool {
		c := d.srv.gatewayConnectorForTest()
		return c != nil && c.IsReady() && d.srv.gateway.postConnectSetupDone.Load()
	})
	d.waitFor("breadth pass over the four listed stocks (its members must be set before the broker answers the handshake)", 30*time.Second, func() bool {
		covered, members := d.srv.breadthLane.breadth.LastRefreshCoverage()
		return covered == 4 && members == 4
	})
	d.regimeReads(risk.RegimeBucketCalm)
	if r := dispatchedRegime(t, d.srv); r.HYGSPYDivergence.Band != "red" || r.Breadth.Band != "green" {
		t.Fatalf("the calm start: HYG/SPY %s (%s), breadth %s", r.HYGSPYDivergence.Band, r.HYGSPYDivergence.BandReason, r.Breadth.Band)
	}
	return d
}

// regimeReads waits until the projection has latched bucket from a stage it
// read: such a latch is dated by the snapshot that read it.
func (d *simDesk) regimeReads(bucket string) rulesRegimeStageState {
	d.t.Helper()
	var latch rulesRegimeStageState
	defer func() {
		if d.t.Failed() {
			d.t.Logf("stage latch %+v", latch)
		}
	}()
	d.waitFor("current "+bucket+" stage from the projection", 60*time.Second, func() bool {
		latch = d.srv.rulesRegimeStageSnapshot()
		return latch.Bucket == bucket && latch.publication.Revision > 0 && latch.AsOf.Equal(latch.publication.PublishedAt)
	})
	return latch
}

// regimeBlanks waits for a snapshot whose stage is data_quality, published
// after the input was taken away, and returns it.
func (d *simDesk) regimeBlanks() rpc.RegimeSnapshotResult {
	d.t.Helper()
	var r rpc.RegimeSnapshotResult
	d.waitFor("a stage blanked by the outage", 60*time.Second, func() bool {
		r = dispatchedRegime(d.t, d.srv)
		return r.Lifecycle.Stage == rpc.LifecycleDataQuality
	})
	return r
}

// hidesConfirmation reports the record of an outage that hid a confirmed
// stress behind an early warning.
func hidesConfirmation(r rpc.RegimeSnapshotResult) bool {
	return slices.ContainsFunc(r.Lifecycle.Governors, func(g rpc.GovernorAction) bool {
		return g.Action == rpc.RegimeGovernorStageBlanked && g.Reason == rpc.RegimeGovernorOutageHidesConfirmation && g.From == rpc.LifecycleEarlyWarning
	})
}

// feed takes one of the regime's inputs away (twssim.FeedNone) or returns it.
func (d *simDesk) feed(conID int, mode string) {
	d.t.Helper()
	if err := d.sim.SetFeed(conID, mode); err != nil {
		d.t.Fatal(err)
	}
}

// hedgeRow is rule 12's row of the Rulebook as rules.snapshot serves it, once
// ok holds.
func (d *simDesk) hedgeRow(what string, ok func(risk.RuleRow) bool) risk.RuleRow {
	d.t.Helper()
	var row risk.RuleRow
	d.waitFor(what, 30*time.Second, func() bool {
		res, rerr := dispatchJSON[rpc.RulesResult](d.t, d.srv, rpc.MethodRulesSnapshot, struct{}{})
		if rerr != nil {
			return false
		}
		i := slices.IndexFunc(res.Rules, func(r risk.RuleRow) bool { return r.ID == risk.RuleHedgeIntegrity })
		if i < 0 {
			return false
		}
		row = res.Rules[i]
		return ok(row)
	})
	return row
}

// planTarget is the decision portfolio.plan makes on the SYNA target of
// withSYNATarget.
func (d *simDesk) planTarget() risk.PortfolioIntent {
	d.t.Helper()
	res, rerr := dispatchJSON[rpc.PortfolioPlanResult](d.t, d.srv, rpc.MethodPortfolioPlan, struct{}{})
	if rerr != nil {
		d.t.Fatalf("portfolio.plan: %+v", rerr)
	}
	if len(res.Targets) != 1 {
		d.t.Fatalf("portfolio.plan targets %+v, blockers %+v", res.Targets, res.Blockers)
	}
	return res.Targets[0]
}

// withSYNATarget gives the synthetic owner a portfolio plan that would add to
// SYNA, held under its band, in every regime stage.
func withSYNATarget(t *testing.T, dir string) {
	t.Helper()
	editPolicy(t, filepath.Join(dir, "risk-policy.toml"), func(body string) string {
		return body + fmt.Sprintf(`
[portfolio_plan]
contract = %q
valid_until = %s

[[portfolio_plan.targets]]
symbol = "SYNA"
con_id = 900001
currency = "USD"
priority = 1
lower_pct_nlv = 24.0
target_pct_nlv = 26.0
upper_pct_nlv = 28.0
limit_price = 50.10
entry_regimes = ["calm", "early_warning", "confirmed"]
reason = "synthetic target"
`, risk.PortfolioPlanContract, time.Now().Add(24*time.Hour).UTC().Format(time.RFC3339))
	})
}

func editPolicy(t *testing.T, path string, edit func(string) string) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(edit(string(body))), 0o600); err != nil {
		t.Fatal(err)
	}
}

// withShortStageAge shortens how long the synthetic Rulebook trusts a latched
// stage to its minimum, one minute, so a scenario can outlive it.
func withShortStageAge(t *testing.T, dir string) {
	t.Helper()
	editPolicy(t, filepath.Join(dir, "rulebook-policy.toml"), func(body string) string {
		was := fmt.Sprintf("regime_stage_max_age_minutes = %d", risk.DefaultRulebookPolicy().RegimeStageMaxAgeMinutes)
		if strings.Count(body, was) != 1 {
			t.Fatalf("the Rulebook policy does not hold %q once", was)
		}
		return strings.Replace(body, was, "regime_stage_max_age_minutes = 1", 1)
	})
}
