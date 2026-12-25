// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	"github.com/osauer/canary/v5/pkg/futu/futusim"
)

// Under OpenD the regime reads its listed inputs (HYG, SPY) from OpenD and
// asks nothing for the kinds OpenD does not quote: the volatility indices and
// the yen pair come back as not supplied, without a request that could read
// another security under the same letters.
func TestOpenDRegimeReadsListedInputsAndRefusesIndicesAndFX(t *testing.T) {
	sim := futusim.Start(t, futusim.Options{})
	sim.Book().ListInstrument(futusim.Instrument{
		Code: "US.HYG", Name: "SYNTH HIGH YIELD ETF", Type: "etf", LotSize: 1, Currency: "USD",
		Exchange: "AMEX", Listed: "2007-04-04", Start: 79.4, Tick: 0.01, Volatility: 0.0002,
	})
	srv, stop := startOpenDServer(t, sim, opendTestAccount)
	defer stop()
	waitOpenDReady(t, srv)

	reads := srv.brokerReads()
	if reads == nil || reads.Kind() != broker.KindOpenD {
		t.Fatalf("broker reads under OpenD: %v", reads)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	// What the regime cannot have from OpenD is refused as not supplied, by
	// the broker's own answer: indices and currency pairs, quote and bars.
	for _, in := range []broker.Instrument{{Symbol: "VIX", SecType: "IND"}, {Symbol: "VIX3M", SecType: "IND"}, {Symbol: "USD.JPY", SecType: "CASH"}} {
		q, err := reads.BriefQuote(ctx, in, nil, 5*time.Second, func(broker.BriefQuote) bool { return true })
		if !errors.Is(err, broker.ErrNotSupplied) || q.Last != 0 {
			t.Errorf("%s snapshot on OpenD is not refused as not supplied: %+v, %v", in.Symbol, q, err)
		}
		if _, err := reads.DailyBars(ctx, in, 60); !errors.Is(err, broker.ErrNotSupplied) {
			t.Errorf("%s daily bars on OpenD: %v, want not supplied", in.Symbol, err)
		}
	}

	// HYG and SPY are read: a quote and settled bars of each.
	deps := regimecore.NewReader(reads, offlineRegimeSources(), t.Logf, nil, nil, time.Now)
	credit := deps.Read(ctx,
		func(context.Context) rpc.RegimeGammaZero { return rpc.RegimeGammaZero{} },
		func(context.Context) rpc.RegimeBreadth { return rpc.RegimeBreadth{} },
		func() string { return "deadline" }).Snapshot.HYGSPYDivergence
	if credit.SPYPrice == nil || *credit.SPYPrice <= 0 || credit.HYGPrice == nil || slices.Contains(credit.FieldsMissing, "hyg_spot_tick") {
		t.Errorf("HYG and SPY quotes on OpenD: %+v", credit)
	}
	if credit.HYGClose == nil || credit.SPYClose == nil {
		t.Errorf("HYG and SPY daily bars on OpenD: %+v", credit)
	}

	// The refused inputs are named for the publication. VIX3M is not asked for
	// once VIX is refused; TestRegimeReaderNamesWhatABrokerDoesNotSupply asks.
	if got := deps.Gaps.List(); !slices.Equal(got, []string{"USD.JPY", "VIX"}) {
		t.Errorf("refused inputs %v", got)
	}
	// Gamma needs option chains, which OpenD does not serve; the fan-out names
	// it from the coverage table, as acquireRegimeSnapshot does.
	if srv.notServedHere(api.GammaZeroSPX.Name) {
		deps.Gaps.Add(regimecore.GammaInput, broker.ErrNotSupplied)
	}
	warnings := regimecore.GapWarnings(reads.Kind(), deps.Gaps)
	var scopes []string
	for _, w := range warnings {
		scopes = append(scopes, w.Scope)
		if w.Code != "broker_input_not_supplied" || !strings.Contains(w.Message, "OpenD") {
			t.Errorf("gap warning %+v", w)
		}
	}
	if !slices.Equal(scopes, []string{"gamma_zero", "usd_jpy", "vix_term_structure"}) {
		t.Errorf("gap warnings for %v", scopes)
	}

	// Only the listed inputs drew history: no request named an index or a pair.
	_, _, drawn := sim.Book().HistoryUsage()
	codes := make([]string, 0, len(drawn))
	for code := range drawn {
		codes = append(codes, code)
	}
	slices.Sort(codes)
	if !slices.Equal(codes, []string{"US.HYG", "US.SPY"}) {
		t.Errorf("history drawn for %v, want US.HYG and US.SPY only", codes)
	}
}

// offlineRegimeSources stand in for the regime's public sites in a test
// daemon, as for a simulated one.
func offlineRegimeSources() regimecore.Sources { return simulatedRegimeSources() }

// regimeSimWithHYG is the simulator's book with HYG listed beside SPY.
func regimeSimWithHYG(t *testing.T) *futusim.Server {
	t.Helper()
	sim := futusim.Start(t, futusim.Options{})
	sim.Book().ListInstrument(futusim.Instrument{
		Code: "US.HYG", Name: "SYNTH HIGH YIELD ETF", Type: "etf", LotSize: 1, Currency: "USD",
		Exchange: "AMEX", Listed: "2007-04-04", Start: 79.4, Tick: 0.01, Volatility: 0.0002,
	})
	return sim
}

// dispatchedRegime asks an OpenD daemon for regime.snapshot as a client does.
func dispatchedRegime(t *testing.T, srv *Server) rpc.RegimeSnapshotResult {
	t.Helper()
	// The first refresh runs behind the first ask, as for any client.
	var res rpc.Response
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(250 * time.Millisecond) {
		res = dispatchRaw(t, srv, rpc.MethodRegimeSnapshot, `{}`)
		if res.Ok || time.Now().After(deadline) {
			break
		}
	}
	if !res.Ok || res.Error != nil {
		t.Fatalf("regime.snapshot under OpenD: %+v", res.Error)
	}
	var regime rpc.RegimeSnapshotResult
	if err := json.Unmarshal(res.Result, &regime); err != nil {
		t.Fatal(err)
	}
	return regime
}

func regimeWarning(r rpc.RegimeSnapshotResult, code, scope string) (rpc.RegimeWarning, bool) {
	for _, w := range r.WarningDetails {
		if w.Code == code && w.Scope == scope {
			return w, true
		}
	}
	return rpc.RegimeWarning{}, false
}

// Dispatched under an OpenD daemon, regime.snapshot and stress.snapshot answer
// with figures: HYG and SPY from OpenD, the official series and Cboe closes
// from their sources, and the inputs OpenD does not carry named in the
// reader's words.
func TestOpenDRegimeAndStressAnswerEndToEnd(t *testing.T) {
	sim := regimeSimWithHYG(t)
	srv, stop := startOpenDServer(t, sim, opendTestAccount)
	defer stop()
	waitOpenDReady(t, srv)

	regime := dispatchedRegime(t, srv)
	hs := regime.HYGSPYDivergence
	if hs.HYGPrice == nil || *hs.HYGPrice <= 0 || hs.SPYPrice == nil || *hs.SPYPrice <= 0 {
		t.Errorf("HYG/SPY on OpenD: %+v", hs)
	}
	if v := regime.VolOfVol.Last; v == nil || *v <= 0 {
		t.Errorf("VVIX row: %+v", regime.VolOfVol)
	}
	if regime.Composite.Verdict == "" {
		t.Error("regime published without a verdict line")
	}
	for _, scope := range []string{"gamma_zero", "usd_jpy", "vix_term_structure"} {
		w, ok := regimeWarning(regime, "broker_input_not_supplied", scope)
		if !ok || !strings.Contains(w.Message, "OpenD has no") || !strings.Contains(w.Message, "missing from this regime") {
			t.Errorf("%s: no named gap in %+v", scope, regime.WarningDetails)
		}
	}
	t.Logf("OpenD regime: %s; %d of %d clusters ranked", regime.Composite.Verdict, regime.Composite.ClusterRankedCount, regime.Composite.ClusterRankedCount+regime.Composite.ClusterUnrankedCount)

	res := dispatchRaw(t, srv, rpc.MethodStressSnapshot, `{}`)
	if !res.Ok || res.Error != nil {
		t.Fatalf("stress.snapshot under OpenD: %+v", res.Error)
	}
	var stress rpc.StressSnapshotResult
	if err := json.Unmarshal(res.Result, &stress); err != nil {
		t.Fatal(err)
	}
	if stress.Stress.Summary == "" || len(stress.Stress.Rows) == 0 {
		t.Errorf("stress under OpenD answered without figures: %+v", stress.Stress)
	}
	t.Logf("OpenD stress: %s (%d rows, input health %q)", stress.Stress.Summary, len(stress.Stress.Rows), stress.Stress.InputHealth)
}

// A login without the US quote right gets no live HYG or SPY quote; the
// regime still publishes, names that the login lacks the right and says what
// to do.
func TestOpenDRegimeNamesAMissingQuoteRight(t *testing.T) {
	sim := regimeSimWithHYG(t)
	sim.SetQuoteRight("US", 5) // QotRight_No
	srv, stop := startOpenDServer(t, sim, opendTestAccount)
	defer stop()
	waitOpenDReady(t, srv)

	regime := dispatchedRegime(t, srv)
	w, ok := regimeWarning(regime, "broker_quote_right_missing", "hyg_spy_divergence")
	if !ok {
		t.Fatalf("no missing quote right named: %+v", regime.WarningDetails)
	}
	for _, want := range []string{"no US quote right", "HYG and SPY are missing from this regime"} {
		if !strings.Contains(w.Message, want) {
			t.Errorf("message %q lacks %q", w.Message, want)
		}
	}
	if !strings.Contains(w.Action, "Add the US quote right") {
		t.Errorf("action %q", w.Action)
	}
	// No live quote came back. The row's own fallback may still show HYG's
	// latest official close from daily bars, which the simulator serves
	// without a quote right; the row is in error and does not rank.
	hs := regime.HYGSPYDivergence
	if hs.SPYPrice != nil || hs.Status != rpc.RegimeStatusError || !slices.Contains(hs.FieldsMissing, "hyg_spot_tick") {
		t.Errorf("HYG/SPY without the quote right: status %q, SPY %v, missing %v", hs.Status, hs.SPYPrice, hs.FieldsMissing)
	}
}
