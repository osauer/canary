// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	brokerIBKR "github.com/osauer/canary/v5/internal/broker/ibkr"
	"github.com/osauer/canary/v5/internal/daemon/charthistory"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	"github.com/osauer/canary/v5/internal/setups"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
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
	ev := setupCoverageEvent{at: now, contract: p.Contract}
	r, err := s.evaluateSetup(ctx, p, now, &ev)
	if err == nil && ev.live {
		ev.state = setupCoverageState(r)
		s.recordSetupCoverage(ev)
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
func (s *Server) evaluateSetup(ctx context.Context, p rpc.SetupEvaluateParams, now time.Time, ev *setupCoverageEvent) (*rpc.SetupResult, error) {
	at := p.At
	historical := !at.IsZero()
	if at.IsZero() {
		at = now
	}
	current, prior, err := setupSessionWindows(at, p.Spec.BaselineSessions)
	// Outside the regular session a live read answers with the last session
	// that closed, read at its close; a replay (--at) keeps its own clock.
	// When that session is known but cannot be read (an early close has no
	// comparable baseline), its own reason and date stand: outside_regular_session
	// would hide the cause.
	closed := false
	if !historical && errors.Is(err, errOutsideRegularSession) {
		if last, window, e := setupLastSession(at, p.Spec.BaselineSessions); e == nil || !last.Open.IsZero() {
			current, prior, err, closed, at = last, window, e, true, last.Close
		}
	}
	// Coverage counts live evaluations inside a regular session only.
	ev.session = current
	ev.live = !historical && !current.Open.IsZero() && !at.Before(current.Open) && at.Before(current.Close)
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
	c = countingSetupSource{setupBarSource: c, reads: &ev.requests}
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
	ev.contract = base.Contract
	rawKey, _ := json.Marshal(base.Contract)
	contractKey := string(rawKey)
	key := s.setups.setupProfiles.rowKey(contractKey, current.Date, historical)
	// A cached profile is read without the gate. Cold collection is serialized
	// so one watchlist cannot fan out into hundreds of HMDS reads; the
	// underlying client retains its own pacing.
	profile, observed, missing := s.setups.setupProfiles.assemble(key, current.Date, prior)
	if len(missing) > 0 {
		// A remembered miss answers without a read until it expires.
		if reason, ok := s.setups.setupProfiles.miss(contractKey, current.Date, now); ok {
			return unavailable("baseline_history_unavailable: " + reason), nil
		}
		if err := s.setups.setupProfiles.lock(ctx); err != nil {
			return unavailable("profile_acquisition_cancelled"), nil
		}
		// Another request may have filled the profile, or failed to, while
		// this one waited.
		profile, observed, missing = s.setups.setupProfiles.assemble(key, current.Date, prior)
		var reason string
		if len(missing) > 0 {
			reason, _ = s.setups.setupProfiles.miss(contractKey, current.Date, s.setupClock())
		}
		if len(missing) > 0 && reason == "" {
			var e error
			profile, observed, e = s.acquireSetupProfile(ctx, c, contract, key, current.Date, prior, missing)
			switch {
			case e == nil:
				s.setups.setupProfiles.clearMiss(contractKey, current.Date)
			case ctx.Err() != nil || !c.Current(binding):
				// The caller's cancellation or a broker reconnect says nothing
				// about the history; the next evaluation reads again.
				reason = e.Error()
			default:
				reason = s.setups.setupProfiles.rememberMiss(contractKey, current.Date, e.Error(), s.setupClock())
			}
		}
		s.setups.setupProfiles.unlock()
		if reason != "" {
			return unavailable("baseline_history_unavailable: " + reason), nil
		}
	}
	if !c.Current(binding) {
		return unavailable("broker_session_changed"), nil
	}
	if historical {
		bars, err := c.SessionBars(ctx, contract, current.Open, at, 20*time.Second)
		if err != nil {
			return unavailable("current_history_unavailable: " + err.Error()), nil
		}
		base.Current = attachSetupBars([]setups.Session{current}, bars)[0]
		base.ObservedAt = s.setupClock()
	} else {
		// A live evaluation reads the current session at most once per
		// completed bar. Reused bars reproduce the evaluation at their own
		// decision and acquisition clocks.
		bars, _, err := s.liveCurrentBars(ctx, c, binding, contract, contractKey, current, at, observed)
		if err != nil {
			return unavailable("current_history_unavailable: " + err.Error()), nil
		}
		base.At, base.ObservedAt, base.Current = bars.at, bars.acquired, bars.session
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

// setupReadSpan is the longest stretch one baseline request covers: five
// weeks hold a 20-session window, so a stock never read before costs one
// request. Every history request queues for a pacing token behind the
// daemon's other reads; one request has waited 27 to 80
// seconds, and the five weekly requests a new stock then needed outran the
// evaluation's 150 seconds.
const setupReadSpan = ibkrlib.SetupBarsMaxSpan

// setupBaselineReadTimeout is the broker's time to answer one baseline
// request, which may carry a whole window.
const setupBaselineReadTimeout = time.Minute

// acquireSetupProfile reads only the window sessions the cache lacks, keeps
// every complete session it received, and reports an incomplete window.
func (s *Server) acquireSetupProfile(ctx context.Context, c setupBarSource, contract broker.Instrument, key, session string, window, missing []setups.Session) ([]setups.Session, time.Time, error) {
	var bars []broker.Bar
	var readErr error
	for _, r := range setupFetchRanges(missing) {
		got, err := collectSetupHistory(ctx, r[0], r[1], func(ctx context.Context, start, end time.Time) ([]broker.Bar, error) {
			return c.SessionBars(ctx, contract, start, end, setupBaselineReadTimeout)
		})
		if err == nil && len(bars)+len(got) > 2000 {
			err = fmt.Errorf("setup_history_exceeds_2000_bars")
		}
		if err != nil {
			readErr = err
			break
		}
		bars = append(bars, got...)
	}
	acquired := s.setupClock()
	var complete []setupProfileSession
	for _, session := range attachSetupBars(missing, bars) {
		if setups.ValidateSession(session, true) == nil {
			complete = append(complete, setupProfileSession{session: session, acquired: acquired})
		}
	}
	prior, observed, still := s.setups.setupProfiles.fill(key, session, window, complete)
	if readErr != nil {
		return nil, time.Time{}, readErr
	}
	if len(still) > 0 {
		return nil, time.Time{}, fmt.Errorf("baseline_bars_incomplete")
	}
	return prior, observed, nil
}

var errOutsideRegularSession = errors.New("outside_regular_session")

// setupLastSession is the latest regular session that closed by at, with its
// baseline window: the session a live read outside trading hours shows.
func setupLastSession(at time.Time, count int) (setups.Session, []setups.Session, error) {
	cal := marketcal.New()
	for offset := range 15 {
		session, err := cal.SessionAt(marketcal.MarketUSEquity, at.AddDate(0, 0, -offset))
		if err != nil || session.State == marketcal.StateUnknown {
			return setups.Session{}, nil, fmt.Errorf("calendar_unavailable")
		}
		if session.Open.IsZero() || session.Close.After(at) {
			continue
		}
		// The window is the one the session's last bar was decided in.
		return setupSessionWindows(session.Close.Add(-time.Nanosecond), count)
	}
	return setups.Session{}, nil, fmt.Errorf("calendar_unavailable")
}

func setupSessionWindows(at time.Time, count int) (setups.Session, []setups.Session, error) {
	cal := marketcal.New()
	session, err := cal.SessionAt(marketcal.MarketUSEquity, at)
	if err != nil || session.State == marketcal.StateUnknown {
		return setups.Session{}, nil, fmt.Errorf("calendar_unavailable")
	}
	current := setups.Session{Date: session.Date, Open: session.Open, Close: session.Close}
	if !session.IsOpen {
		return current, nil, errOutsideRegularSession
	}
	var prior []setups.Session
	for offset := 1; offset <= 120 && len(prior) < count; offset++ {
		day := at.AddDate(0, 0, -offset)
		candidate, e := cal.SessionAt(marketcal.MarketUSEquity, day)
		if e != nil || candidate.State == marketcal.StateUnknown {
			return current, nil, fmt.Errorf("baseline_calendar_unavailable")
		}
		if !candidate.Open.IsZero() && candidate.Close.Sub(candidate.Open) == session.Close.Sub(session.Open) {
			prior = append(prior, setups.Session{Date: candidate.Date, Open: candidate.Open, Close: candidate.Close})
		}
	}
	if len(prior) != count {
		return current, nil, fmt.Errorf("comparable_baseline_sessions_unavailable")
	}
	sort.Slice(prior, func(i, j int) bool { return prior[i].Open.Before(prior[j].Open) })
	return current, prior, nil
}

func collectSetupHistory(ctx context.Context, start, end time.Time, fetch func(context.Context, time.Time, time.Time) ([]broker.Bar, error)) ([]broker.Bar, error) {
	if !end.After(start) || end.Sub(start) > 120*24*time.Hour {
		return nil, fmt.Errorf("invalid_history_window")
	}
	var out []broker.Bar
	for cursor := start; cursor.Before(end); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		next := cursor.Add(setupReadSpan)
		if next.After(end) {
			next = end
		}
		bars, err := fetch(ctx, cursor, next)
		if err != nil {
			return nil, err
		}
		for _, bar := range bars {
			if !bar.Time.Before(cursor) && bar.Time.Before(next) {
				out = append(out, bar)
			}
		}
		if len(out) > 2000 {
			return nil, fmt.Errorf("setup_history_exceeds_2000_bars")
		}
		cursor = next
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out, nil
}

func attachSetupBars(sessions []setups.Session, bars []broker.Bar) []setups.Session {
	out := append([]setups.Session(nil), sessions...)
	for i := range out {
		out[i].Bars = nil
		for _, b := range bars {
			end := b.Time.Add(5 * time.Minute)
			if !b.Time.Before(out[i].Open) && !end.After(out[i].Close) {
				out[i].Bars = append(out[i].Bars, rpc.SetupBar{Start: b.Time, End: end, Open: b.Open, High: b.High, Low: b.Low, Close: b.Close, Volume: b.Volume, Trades: setupBarTrades(b)})
			}
		}
	}
	return out
}

// setupBarTrades is IBKR's trade count for a bar. The decoder reads an absent
// count as zero, so zero with volume is unknown; IBKR sends -1 for none.
func setupBarTrades(b broker.Bar) *int64 {
	if b.BarCount < 0 || b.BarCount == 0 && b.Volume > 0 {
		return nil
	}
	return new(int64(b.BarCount))
}
