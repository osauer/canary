// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/discover"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A simulated daemon (Options.Simulator) runs the real daemon against the TWS
// simulator in pkg/ibkr/twssim: cmd/canary-sim and the hermetic end-to-end
// tests set it, the installed canary binary never does. It changes only the
// inputs that have no TWS source, and refuses to start unless the config
// points at a loopback simulator with the placeholder account U1234567 in
// live mode (checkSimulatorConfig):
//
//   - the regime's public series (FRED, the Federal Reserve, Treasury and
//     Cboe's VVIX and VIX3M closes) read steady synthetic levels instead of
//     the public sites;
//   - the Rulebook's regime stage is latched calm (quiet) whenever no current
//     latch exists: the simulator's quotes and bars publish a real regime,
//     but a cold breadth needs about 74 minutes of IBKR history pacing, dealer
//     gamma needs SPX option chains the simulator does not list, and a
//     closed-date (weekend) snapshot never latches, so the real projection
//     would leave every Add held on "current regime evidence is
//     unavailable". A scenario that drives the regime's inputs itself turns
//     both calm latches off (simulatorRuntime.regimeDriven), and the stage is then
//     the real projection's alone;
//   - once the first session is ready, the capital journal records one
//     reconcile event with origin "simulator", because a simulated book has
//     no Flex statements to reconcile against and the drawdown brake refuses
//     every risk-adding order while the reconcile clock has never started
//     (risk.EvaluateUnreconciledClock);
//   - no public site is asked: the regime sources above, the earnings
//     provider (simulatorOfflineURL), the bond issuer sources
//     (bondsource.ErrOffline), Nasdaq Trader's Reg SHO list and halts
//     and the borrow-fee FTP (marketevents.Options.Offline) and the S&P 500
//     members refresh (embedded list only); macro and Treasury bill readers
//     are off (a simulated daemon forces Options.DisableMacroSources), and
//     the config is refused with the Flex fetch on or a cash-ledger web
//     service off loopback.
//   - the proposal engine's executor reads the simulator's clock
//     (marketcal.SimulatedNow), which `canary-sim ctl clock` advances so a
//     scenario need not wait real minutes; an advance kicks the executor.
//     Every product timing stays as it is; the server's own clock, quotes
//     and sessions stay on the wall clock.
//
// Nothing else is seeded or bypassed: Desk's production place call (an
// agent-origin `canary order place --json --preview-token T
// --accept-add-warnings`) passes every live gate it passes in production.
const simulatorOrigin = "simulator"

// simulatorOfflineURL is the loopback discard port: a public client a
// simulated daemon points there is refused at once.
const simulatorOfflineURL = "http://127.0.0.1:9"

// SimulatorAccount is the only account a simulated daemon accepts: the
// placeholder live account the TWS simulator's book answers for, listed as
// synthetic for the account-data gate. A simulated daemon runs in live mode
// because Monday's orders run the live path, and paper mode cannot add at all
// (the capital store observes no paper equity, riskcapital/observe.go).
const SimulatorAccount = "U1234567"

// checkSimulatorConfig refuses a simulated daemon whose broker endpoint could
// be a real TWS or Gateway: the port must be pinned, on loopback and off
// IBKR's API ports (so discovery never probes them), the account must be
// [SimulatorAccount] and the trading mode live. The pinned account is the
// second wall: the daemon refuses a session whose broker names any other.
func checkSimulatorConfig(cfg *config.Resolved) error {
	if cfg == nil {
		return errors.New("simulator: no config")
	}
	g := cfg.Gateway
	var problems []string
	if cfg.Broker.Kind != "" && cfg.Broker.Kind != "ibkr" {
		problems = append(problems, fmt.Sprintf("broker kind %q is not ibkr", cfg.Broker.Kind))
	}
	if g.Port == nil {
		problems = append(problems, "the gateway port is not pinned, so discovery would probe IBKR's ports")
	} else if slices.Contains(discover.StandardPorts, *g.Port) {
		problems = append(problems, fmt.Sprintf("gateway port %d is an IBKR API port", *g.Port))
	}
	if ip := net.ParseIP(g.HostOrDefault()); ip == nil || !ip.IsLoopback() {
		problems = append(problems, fmt.Sprintf("gateway host %q is not a loopback address", g.Host))
	}
	if g.Account != SimulatorAccount {
		problems = append(problems, fmt.Sprintf("account %q is not the simulator's placeholder %s", g.Account, SimulatorAccount))
	}
	if cfg.Flex.Enabled {
		problems = append(problems, "the Flex statement fetch is enabled")
	}
	if u := strings.TrimSpace(cfg.CashLedger.URL); u != "" && !strings.HasPrefix(u, "http://127.0.0.1:") {
		problems = append(problems, fmt.Sprintf("the cash-ledger web service %q is not on loopback", u))
	}
	if cfg.Trading.Mode != "live" {
		problems = append(problems, fmt.Sprintf("trading mode %q is not live", cfg.Trading.Mode))
	}
	if len(problems) > 0 {
		return fmt.Errorf("simulator refused: %s", strings.Join(problems, "; "))
	}
	return nil
}

// seedSimulatedEvidence runs once, when the first session is ready: it starts
// the calm regime latch and the reconcile clock of the simulated book for the
// selected account, recording the reconcile in the capital journal like any
// other, with the simulator as its origin.
func (s *Server) seedSimulatedEvidence() {
	if !s.sim.simulator || s.policies.riskCapital == nil || s.policies.riskPolicies == nil {
		return
	}
	s.sim.simulatorReconcile.Do(func() {
		if s.serverCtx != nil {
			s.latchSimulatedRegimeStage(s.serverCtx)
		}
		scope := s.currentBrokerStateScope()
		if !brokerScopeConcrete(scope) {
			s.warnf("simulator: no selected account to reconcile")
			return
		}
		pol := s.policies.riskPolicies.snapshot().policy
		if _, err := s.policies.riskCapital.ApplyCapitalEventForPolicyScope(rpc.CapitalEventParams{Type: "reconcile", Note: "simulated book: no Flex statements exist to reconcile against"}, simulatorOrigin, pol, scope); err != nil {
			s.warnf("simulator: reconcile event not recorded: %v", err)
		}
	})
}

// The synthetic owner's numbers a simulated book runs on: the capital,
// drawdown, override and recon keys of the risk policy and the cash reserve,
// invented for the simulator's book and none the operator's. Each list is
// "section", then its key lines.
var (
	simulatorRiskKeys = [][]string{
		{"capital", `base_currency = "%s"`, "protected_floor = 20000.0", "declared_risk_capital = 50000.0", "max_equity_age_minutes = 240", "max_unreconciled_days = 30"},
		{"drawdown", "warn_consumed_pct = 40.0", "block_consumed_pct = 80.0", `block_enforcement = "hard"`},
		{"override", "max_duration_hours = 24"},
		{"recon", "amount_tolerance_pct = 0.5", "amount_tolerance_min = 5.0", "date_window_business_days = 3", "max_report_age_days = 7", "max_equity_divergence_pct = 2.0"},
	}
	simulatorCashKeys = [][]string{
		{"cash.sweep", "reserve_floor_base = 5000.0", "reserve_pct_nlv = 2.0", "no_buy_while_borrowed = true", "keep_cash = 500.0"},
	}
)

// WriteSimulatorPolicies writes the synthetic owner's reviewed policy files
// for a simulated book into dir (a stack's own policies directory, never the
// operator's): Canary's templates without the not-yet-reviewed marker, with
// the capital and cash-reserve numbers a template leaves for the owner
// written into their sections.
func WriteSimulatorPolicies(dir, base string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	risk := slices.Clone(simulatorRiskKeys)
	risk[0] = slices.Clone(risk[0])
	risk[0][1] = fmt.Sprintf(risk[0][1], base)
	files := map[string]string{
		"risk-policy.toml":       withPolicyKeys(string(policyfiles.ConstitutionTemplate("simulator")), risk),
		"rulebook-policy.toml":   withSimulatorHedgeSymbol(string(policyfiles.RulebookTemplate("simulator"))),
		"protection-policy.toml": withPolicyKeys(string(policyfiles.ProtectionTemplate("simulator")), simulatorCashKeys),
	}
	for name, body := range files {
		reviewed := strings.Replace(body, policyfiles.UnreviewedMarker+"\n", "", 1)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(reviewed), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// simulatorHedgeIndex is the simulator's synthetic index fund (twssim's
// SYNX): the synthetic Rulebook lists it beside Canary's hedge indices, so a
// long SYNX put counts as index protection without a caller naming a real
// index ticker.
const simulatorHedgeIndex = "SYNX"

// withSimulatorHedgeSymbol adds SYNX to the Rulebook template's
// hedge_symbols.
func withSimulatorHedgeSymbol(template string) string {
	return strings.Replace(template, "hedge_symbols = [", `hedge_symbols = ["`+simulatorHedgeIndex+`", `, 1)
}

// withPolicyKeys writes each section's key lines under its header in a
// template, or appends the section when the template has no such header.
func withPolicyKeys(template string, sections [][]string) string {
	lines := strings.Split(template, "\n")
	for _, sec := range sections {
		header := "[" + sec[0] + "]"
		at := slices.IndexFunc(lines, func(l string) bool { return strings.TrimSpace(l) == header })
		if at < 0 {
			lines = append(lines, "", header)
			at = len(lines) - 1
		}
		lines = slices.Insert(lines, at+1, sec[1:]...)
	}
	return strings.Join(lines, "\n")
}

// simulatorRegimeStageEvery is how often a simulated daemon renews its calm
// regime latch; well inside the Rulebook's 240-minute default maximum age.
const simulatorRegimeStageEvery = time.Hour

// after is time.After, except in a simulated daemon, where it ends once the
// simulator's clock has passed d: the order journal's post-connect sweep
// (orderReconcileConnectDelay) follows the clock as the executor does.
func (s *Server) after(d time.Duration) <-chan time.Time {
	if s.sim.simulator {
		return marketcal.SimulatedAfter(d)
	}
	return time.After(d)
}

// timedNow is the clock a reused receipt ages on (the protection producer's
// open-order receipt, protectionOrderSnapshotRefreshEvery): the server's,
// except in a simulated daemon, where it is the simulator's. Only the age
// moves; evidence stays judged on the server's clock.
func (s *Server) timedNow() time.Time {
	if s != nil && s.sim.simulator {
		return marketcal.SimulatedNow()
	}
	return s.orderNow()
}

// latchSimulatedRegimeStage latches the calm stage when the Rulebook has no
// current one, and keeps it current while the daemon runs. A latch the real
// projection wrote is left alone while it is current.
func (s *Server) latchSimulatedRegimeStage(ctx context.Context) {
	if s.sim.regimeDriven.Load() {
		return
	}
	latch := func() {
		now := s.orderNow()
		s.rules.rulesRegimeStageMu.Lock()
		defer s.rules.rulesRegimeStageMu.Unlock()
		if st := s.rules.rulesRegimeStage; st.Bucket != "" && now.Sub(st.AsOf) < simulatorRegimeStageEvery {
			return
		}
		s.rules.rulesRegimeStage = rulesRegimeStageState{Version: rulesRegimeStageStateVer, Bucket: risk.RegimeBucketCalm, Stage: rpc.LifecycleQuiet, AsOf: now}
	}
	latch()
	s.background.start(ctx, func(ctx context.Context) {
		t := time.NewTicker(simulatorRegimeStageEvery / 4)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				latch()
			}
		}
	})
}

// simulatedRegimeStageOr keeps a simulated daemon's calm latch when a
// regime publication would install an empty one; any other daemon, and any
// publication that latches a stage, passes through unchanged, as every
// publication does while a scenario drives the regime.
func (s *Server) simulatedRegimeStageOr(state rulesRegimeStageState) rulesRegimeStageState {
	if !s.sim.simulator || state.Bucket != "" || s.sim.regimeDriven.Load() {
		return state
	}
	state.Version, state.Bucket, state.Stage, state.AsOf = rulesRegimeStageStateVer, risk.RegimeBucketCalm, rpc.LifecycleQuiet, s.orderNow()
	return state
}

// simulatedRegimeSources are the regime's public inputs for a simulated or
// test daemon: a steady, current daily series for every official series and
// for Cboe's VVIX and VIX3M closes, so nothing reaches the network.
func simulatedRegimeSources() regimecore.Sources {
	series := func(level float64) []regimecore.SeriesPoint {
		var points []regimecore.SeriesPoint
		day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
		for len(points) < 400 {
			if wd := day.Weekday(); wd != time.Saturday && wd != time.Sunday {
				points = append(points, regimecore.SeriesPoint{Date: day, Value: level})
			}
			day = day.AddDate(0, 0, -1)
		}
		slices.Reverse(points)
		return points
	}
	levels := map[string]float64{
		regimecore.FREDSeriesHYOAS: 3.1, regimecore.FREDSeriesIGOAS: 0.95, regimecore.FREDSeriesCP3M: 4.32, regimecore.FREDSeriesTBill3M: 4.18,
	}
	return regimecore.Sources{
		Official: func(_ context.Context, id string) ([]regimecore.SeriesPoint, error) {
			level, ok := levels[id]
			if !ok {
				return nil, errors.New("simulated regime sources: no series " + id)
			}
			return series(level), nil
		},
		VVIX:  func(context.Context) ([]regimecore.SeriesPoint, error) { return series(88), nil },
		VIX3M: func(context.Context) ([]regimecore.SeriesPoint, error) { return series(19.4), nil },
	}
}

// simulatedShowcaseRegimeSources produces realistic non-flat synthetic daily
// curves (credit OAS, CP vs T-bill funding spread, VVIX, and VIX3M contango)
// for the turnkey demo mode so Regime readings show real slopes, percentiles,
// and spreads instead of constant numbers while keeping network calls disabled.
func simulatedShowcaseRegimeSources() regimecore.Sources {
	wave := func(latest, drift, amp float64) []regimecore.SeriesPoint {
		var points []regimecore.SeriesPoint
		day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
		for len(points) < 400 {
			if wd := day.Weekday(); wd != time.Saturday && wd != time.Sunday {
				k := float64(len(points))
				v := latest + drift*(k/400.0) + amp*math.Sin(k/14.0)
				v = math.Round(v*100) / 100
				points = append(points, regimecore.SeriesPoint{Date: day, Value: v})
			}
			day = day.AddDate(0, 0, -1)
		}
		slices.Reverse(points)
		return points
	}
	specs := map[string]struct{ latest, drift, amp float64 }{
		regimecore.FREDSeriesHYOAS:   {3.18, 0.25, 0.35},
		regimecore.FREDSeriesIGOAS:   {0.96, 0.08, 0.11},
		regimecore.FREDSeriesCP3M:    {4.44, -0.06, 0.08},
		regimecore.FREDSeriesTBill3M: {4.21, -0.04, 0.05},
	}
	return regimecore.Sources{
		Official: func(_ context.Context, id string) ([]regimecore.SeriesPoint, error) {
			spec, ok := specs[id]
			if !ok {
				return nil, errors.New("simulated showcase regime sources: no series " + id)
			}
			return wave(spec.latest, spec.drift, spec.amp), nil
		},
		VVIX:  func(context.Context) ([]regimecore.SeriesPoint, error) { return wave(91.4, -2.5, 7.5), nil },
		VIX3M: func(context.Context) ([]regimecore.SeriesPoint, error) { return wave(20.1, -0.6, 1.4), nil },
	}
}
