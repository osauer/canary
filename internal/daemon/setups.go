// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	brokerIBKR "github.com/osauer/canary/v5/internal/broker/ibkr"
	"github.com/osauer/canary/v5/internal/daemon/charthistory"
	"github.com/osauer/canary/v5/internal/daemon/setuprecord"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	"github.com/osauer/canary/v5/internal/setups"
)

// Setup evaluations share IBKR's historical-request budget, 60 per ten
// minutes across the daemon (pkg/ibkr/ratelimiter.go). The current session is
// read at most once per contract per completed bar; a baseline costs one
// request per contract each morning; a failed baseline read is remembered
// for 15 minutes. Twenty watched names polled once per bar use 40 of the 60.
// Baselines live in memory: a restart discards them, and a correction that
// arrives after a session's read is not discovered while that session stays
// in the window. canary setups coverage shows the cost per contract and
// session; it is operational evidence, not a signal.

// setupBarSource is the broker surface a setup evaluation reads: the seam's
// session, instrument resolution and session bars. The broker adapter
// implements it; daemon tests replace it.
type setupBarSource interface {
	Capture() (broker.SessionBinding, bool)
	Current(broker.SessionBinding) bool
	Resolve(context.Context, broker.SessionBinding, broker.Instrument, time.Duration) (broker.Instrument, error)
	SessionBars(context.Context, broker.Instrument, time.Time, time.Time, time.Duration) ([]broker.Bar, error)
}

// setupSource returns the test override, else the live broker, else nil.
func (s *Server) setupSource() setupBarSource {
	if s.testSeams.setupSourceForTest != nil {
		return s.testSeams.setupSourceForTest
	}
	if a := s.brokerReads(); a != nil {
		return a
	}
	return nil
}

// setupClock is the daemon clock for setup decisions and acquisition stamps.
func (s *Server) setupClock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *Server) handleSetupsEvaluate(ctx context.Context, req *rpc.Request) (*rpc.SetupResult, error) {
	var p rpc.SetupEvaluateParams
	if err := decodeFor(api.SetupsEvaluate, req.Params, &p); err != nil {
		return nil, err
	}
	now := s.setupClock()
	var err error
	p, err = rpc.NormalizeSetupEvaluateParams(p, now)
	if err != nil {
		return nil, errBadRequest(err.Error())
	}
	ev := setuprecord.Evaluation{At: now, Contract: p.Contract}
	r, err := s.evaluateSetup(ctx, p, now, &ev)
	if err == nil && ev.Live {
		ev.State = setuprecord.EvaluationState(r)
		s.setups.setupCoverage.Count(ev, s.setupCoverageStore(), s.setupCoverageLog())
	}
	return r, err
}

// countingSetupSource counts the historical requests one evaluation issues.
type countingSetupSource struct {
	setupBarSource
	reads *int
}

func (c countingSetupSource) SessionBars(ctx context.Context, in broker.Instrument, start, end time.Time, timeout time.Duration) ([]broker.Bar, error) {
	*c.reads++
	return c.setupBarSource.SessionBars(ctx, in, start, end, timeout)
}

// evaluateSetup serves one evaluation and describes it in ev for coverage.
func (s *Server) evaluateSetup(ctx context.Context, p rpc.SetupEvaluateParams, now time.Time, ev *setuprecord.Evaluation) (*rpc.SetupResult, error) {
	at := p.At
	historical := !at.IsZero()
	if at.IsZero() {
		at = now
	}
	current, prior, err := setuprecord.SessionWindows(at, p.Spec.BaselineSessions)
	// Outside the regular session a live read answers with the last session
	// that closed, read at its close; a replay (--at) keeps its own clock.
	// When that session is known but cannot be read (an early close has no
	// comparable baseline), its own reason and date stand: outside_regular_session
	// would hide the cause.
	closed := false
	if !historical && errors.Is(err, setuprecord.ErrOutsideRegularSession) {
		if last, window, e := setuprecord.LastSession(at, p.Spec.BaselineSessions); e == nil || !last.Open.IsZero() {
			current, prior, err, closed, at = last, window, e, true, last.Close
		}
	}
	// Coverage counts live evaluations inside a regular session only.
	ev.Session = current
	ev.Live = !historical && !current.Open.IsZero() && !at.Before(current.Open) && at.Before(current.Close)
	base := setups.Input{Contract: p.Contract, At: at, ObservedAt: now, Historical: historical, Closed: closed, Current: current}
	unavailable := func(reason string) *rpc.SetupResult {
		r := setups.Evaluate(p.Spec, base)
		r.Reasons = []string{reason}
		return &r
	}
	if err != nil {
		return unavailable(err.Error()), nil
	}
	var c setupBarSource = s.setupSource()
	if c == nil {
		return unavailable("gateway_unavailable"), nil
	}
	c = countingSetupSource{setupBarSource: c, reads: &ev.Requests}
	binding, ok := c.Capture()
	if !ok {
		return unavailable("gateway_unavailable"), nil
	}
	requested, _, _, err := normaliseStockQuoteContract(p.Contract)
	if err != nil {
		return nil, err
	}
	contract, err := s.resolveSetupContract(ctx, c, binding, brokerIBKR.Instrument(requested))
	if err != nil {
		return unavailable("contract_resolution_unavailable"), nil
	}
	conID, _ := contract.IDInt()
	if conID <= 0 || contract.SecType != "STK" || contract.Currency != "USD" || !charthistory.USCalendar(rpc.ContractParams{SecType: "STK", Currency: "USD", PrimaryExch: contract.Primary, Exchange: contract.Venue}) {
		return unavailable("unsupported_underlying_calendar"), nil
	}
	base.Contract = rpc.ContractParams{ConID: conID, Symbol: contract.Symbol, SecType: contract.SecType, Exchange: contract.Venue, PrimaryExch: contract.Primary, Currency: contract.Currency, LocalSymbol: contract.LocalSymbol, TradingClass: contract.TradingClass}
	ev.Contract = base.Contract
	rawKey, _ := json.Marshal(base.Contract)
	contractKey := string(rawKey)
	profile, observed, reason := s.setups.setupProfiles.Baseline(ctx, c, s.setupClock, binding, contract, contractKey, current.Date, prior, now, historical)
	if reason != "" {
		return unavailable(reason), nil
	}
	if !c.Current(binding) {
		return unavailable("broker_session_changed"), nil
	}
	if historical {
		bars, err := c.SessionBars(ctx, contract, current.Open, at, 20*time.Second)
		if err != nil {
			return unavailable("current_history_unavailable: " + err.Error()), nil
		}
		base.Current = setuprecord.AttachBars([]setups.Session{current}, bars)[0]
		base.ObservedAt = s.setupClock()
	} else {
		// A live evaluation reads the current session at most once per
		// completed bar. Reused bars reproduce the evaluation at their own
		// decision and acquisition clocks.
		bars, _, err := s.setups.setupProfiles.Current(ctx, c, s.setupClock, binding, contract, contractKey, current, at, observed)
		if err != nil {
			return unavailable("current_history_unavailable: " + err.Error()), nil
		}
		base.At, base.ObservedAt, base.Current = bars.At, bars.Acquired, bars.Session
	}
	if !c.Current(binding) {
		return unavailable("broker_session_changed"), nil
	}
	base.Prior = profile
	base.BaselineObservedAt = observed
	// An explicit historical clock is reconstructed now, never evidence that
	// these corrected bars were available then. Current reads expire on age.
	r := setups.Evaluate(p.Spec, base)
	return &r, nil
}
