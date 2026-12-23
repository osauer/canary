// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/gammastore"
	"github.com/osauer/canary/v4/internal/logepisode"
	"github.com/osauer/canary/v4/internal/rpc"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

// gammaLogger is the minimal logging surface computeGammaZeroFor uses to
// emit kickoff / progress / abort lines. Defined as an interface so tests
// can drive the compute with a no-op recorder; production passes the
// daemon's *Logger. Nil is accepted and treated as no-op.
type gammaLogger interface {
	Infof(format string, args ...any)
	Warnf(format string, args ...any)
}

// gammaLogfWrap returns a struct that turns nil-safe Infof/Warnf into
// no-ops. Lets every log call site stay free of nil checks without
// repeating boilerplate.
type gammaLogf struct{ inner gammaLogger }

func (g gammaLogf) Infof(format string, args ...any) {
	if g.inner != nil {
		g.inner.Infof(format, args...)
	}
}
func (g gammaLogf) Warnf(format string, args ...any) {
	if g.inner != nil {
		g.inner.Warnf(format, args...)
	}
}

// Debugf reaches the inner logger's debug level when it has one.
func (g gammaLogf) Debugf(format string, args ...any) {
	if d, ok := g.inner.(interface{ Debugf(string, ...any) }); ok {
		d.Debugf(format, args...)
	}
}

// gammaStreakSink is the optional failure-streak surface of a gammaLogger.
// The daemon's gammaServerLog implements it; a plain logger warns on every
// failure, as before.
type gammaStreakSink interface {
	gammaFailuref(key, format string, args ...any)
	gammaRecovered(key string)
}

// failuref reports one failure of the streak named by key.
func (g gammaLogf) failuref(key, format string, args ...any) {
	if sink, ok := g.inner.(gammaStreakSink); ok {
		sink.gammaFailuref(key, format, args...)
		return
	}
	g.Warnf(format, args...)
}

// recovered ends the streak named by key, if one is open.
func (g gammaLogf) recovered(key string) {
	if sink, ok := g.inner.(gammaStreakSink); ok {
		sink.gammaRecovered(key)
	}
}

// gammaServerLog is the daemon's gamma logger. The gamma refresh retries a
// failed compute every gammaErrorRetryTTL (escalating), and each attempt
// repeated its whole block of prewarm, combine and abort warnings (42
// prewarm lines in one day were 7 runs of 6 expiries). A failure streak
// warns once, on its first failure (one prewarm line per class, the
// expiry count folded in, with the error that names the cause); repeats log
// at debug, and the first success writes one WARN that pairs the opening
// line. A failure during an incident the gateway outage owner holds is that
// outage's symptom: it logs at debug through logGatewayDependency and opens
// no streak. Dependents of an owned outage log through the owner.
type gammaServerLog struct{ s *Server }

func (g gammaServerLog) Infof(format string, args ...any) {
	if g.s.logger != nil {
		g.s.logger.Infof(format, args...)
	}
}

func (g gammaServerLog) Warnf(format string, args ...any) {
	if g.s.logger != nil {
		g.s.logger.Warnf(format, args...)
	}
}

func (g gammaServerLog) Debugf(format string, args ...any) {
	if g.s.logger != nil {
		g.s.logger.Debugf(format, args...)
	}
}

func (g gammaServerLog) gammaFailuref(key, format string, args ...any) {
	s := g.s
	if s.logGatewayDependency(fmt.Sprintf(format, args...)) {
		return
	}
	v, _ := s.gamma.gammaStreaks.LoadOrStore(key, &logepisode.State{})
	// Observe's fifteen-minute reminder is not used: a streak warns once.
	_, count, _ := v.(*logepisode.State).Observe(s.gatewayLogClock())
	if s.logger == nil {
		return
	}
	if count == 1 {
		s.logger.Warnf(format+" (repeats stay in debug logs until %s recovers)", append(args, key)...)
		return
	}
	s.logger.Debugf(format+" (failure %d of this streak)", append(args, count)...)
}

func (g gammaServerLog) gammaRecovered(key string) {
	s := g.s
	v, ok := s.gamma.gammaStreaks.Load(key)
	if !ok {
		return
	}
	count, age := v.(*logepisode.State).Recover(s.gatewayLogClock())
	if count == 0 || s.logger == nil {
		return
	}
	s.logger.Warnf("%s recovered after %d failed attempts over %s", key, count, age.Round(time.Second))
}

type gammaCollectionDiagnostics struct {
	mu         sync.Mutex
	underlying string
	order      []string
	byKey      map[string]*rpc.GammaCollectionDiagnostic
}

func newGammaCollectionDiagnostics(underlying string, picked []pickedExpiration) *gammaCollectionDiagnostics {
	out := &gammaCollectionDiagnostics{
		underlying: strings.ToUpper(strings.TrimSpace(underlying)),
		byKey:      make(map[string]*rpc.GammaCollectionDiagnostic, len(picked)),
	}
	for _, p := range picked {
		key := gammaPrewarmKey(p.tradingClass, p.expiryYMD)
		if _, ok := out.byKey[key]; ok {
			continue
		}
		out.order = append(out.order, key)
		out.byKey[key] = &rpc.GammaCollectionDiagnostic{
			Underlying:             out.underlying,
			TradingClass:           strings.ToUpper(strings.TrimSpace(p.tradingClass)),
			Expiry:                 p.date,
			MarketDataGenericTicks: ibkrlib.OptionSubscriptionGenericTicks,
			OIGenericTickRequested: gammaOIGenericTickRequested(ibkrlib.OptionSubscriptionGenericTicks),
			StrikeCap:              maxGammaStrikesPerExpiry,
			ExpiryCapTruncated:     p.capTruncated,
		}
	}
	return out
}

func (d *gammaCollectionDiagnostics) noteStrikeSelection(p pickedExpiration, strikeCandidates, strikeSelected int, capped bool, cap int) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	row := d.rowLocked(p.tradingClass, p.expiryYMD)
	if row == nil {
		return
	}
	row.StrikeCandidates = strikeCandidates
	row.StrikeSelected = strikeSelected
	row.StrikeCap = cap
	row.StrikeCapTruncated = capped
}

func (d *gammaCollectionDiagnostics) notePrewarm(tradingClass, expiryYMD string, listed, dropped int, err error) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	row := d.rowLocked(tradingClass, expiryYMD)
	if row == nil {
		return
	}
	row.QualifiedContracts = listed
	if dropped > 0 {
		row.ContractMissingLegs += dropped
	}
	if err == nil {
		return
	}
	switch classifyGammaLegFailure(err) {
	case gammaLegFailureTimeout:
		row.Timeouts++
	case gammaLegFailurePacing:
		row.PacingErrors++
	case gammaLegFailureFarm:
		row.FarmErrors++
	case gammaLegFailureEntitlement:
		row.EntitlementErrors++
	case gammaLegFailureContractMissing:
		if gammaPrewarmFailureBlocksFallback(err) {
			return
		}
		row.ContractMissingLegs++
	default:
		row.SubscriptionRejects++
	}
}

func (d *gammaCollectionDiagnostics) noteRequested(j gammaLegSpec) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if row := d.rowLocked(j.tradingClass, j.expiryYMD); row != nil {
		row.RequestedLegs++
	}
}

func (d *gammaCollectionDiagnostics) notePriced(j gammaLegSpec, ivSource string, oi int64, oiObserved, oiLive, oiCarried bool, observedAt time.Time) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	row := d.rowLocked(j.tradingClass, j.expiryYMD)
	if row == nil {
		return
	}
	row.PricedLegs++
	switch ivSource {
	case gammaIVSourceLiveMid:
		row.DerivedLiveMidLegs++
	case gammaIVSourcePrevClose:
		row.DerivedPrevCloseLegs++
	default:
		row.ModelTickLegs++
	}
	switch {
	case oiLive:
		row.OILiveObservedLegs++
	case oiCarried:
		row.OICarriedForwardLegs++
		if row.CarriedForwardSource == "" {
			row.CarriedForwardSource = gammastore.OIStateFilename
		}
		if row.CarriedForwardObservedAt == "" && !observedAt.IsZero() {
			row.CarriedForwardObservedAt = observedAt.Format(time.RFC3339)
		}
	case !oiObserved:
		row.OIMissingLegs++
	}
	if oiObserved && !oiLive && !oiCarried {
		row.OILiveObservedLegs++
	}
	if oi > 0 {
		row.OIPositiveLegs++
	}
}

func (d *gammaCollectionDiagnostics) noteFailure(j gammaLegSpec, failure string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	row := d.rowLocked(j.tradingClass, j.expiryYMD)
	if row == nil {
		return
	}
	switch failure {
	case gammaLegFailureContractMissing:
		row.ContractMissingLegs++
	case gammaLegFailureTimeout, "":
		row.Timeouts++
	case gammaLegFailurePacing:
		row.PacingErrors++
	case gammaLegFailureFarm:
		row.FarmErrors++
	case gammaLegFailureEntitlement:
		row.EntitlementErrors++
	default:
		row.SubscriptionRejects++
	}
}

func (d *gammaCollectionDiagnostics) rowLocked(tradingClass, expiryYMD string) *rpc.GammaCollectionDiagnostic {
	key := gammaPrewarmKey(tradingClass, expiryYMD)
	row := d.byKey[key]
	if row != nil {
		return row
	}
	row = &rpc.GammaCollectionDiagnostic{
		Underlying:             d.underlying,
		TradingClass:           strings.ToUpper(strings.TrimSpace(tradingClass)),
		Expiry:                 gammastore.DisplayExpiry(expiryYMD),
		MarketDataGenericTicks: ibkrlib.OptionSubscriptionGenericTicks,
		OIGenericTickRequested: gammaOIGenericTickRequested(ibkrlib.OptionSubscriptionGenericTicks),
		StrikeCap:              maxGammaStrikesPerExpiry,
	}
	d.byKey[key] = row
	d.order = append(d.order, key)
	return row
}

func (d *gammaCollectionDiagnostics) finish(elapsed time.Duration) []rpc.GammaCollectionDiagnostic {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.byKey) == 0 {
		return nil
	}
	out := make([]rpc.GammaCollectionDiagnostic, 0, len(d.order))
	for _, key := range d.order {
		row := d.byKey[key]
		if row == nil {
			continue
		}
		row.CollectionDurationMS = elapsed.Milliseconds()
		row.OISourceStatus = gammaOISourceStatus(*row)
		out = append(out, *row)
	}
	return out
}

func gammaOISourceStatus(row rpc.GammaCollectionDiagnostic) string {
	live := row.OILiveObservedLegs
	carried := row.OICarriedForwardLegs
	missing := row.OIMissingLegs
	switch {
	case live > 0 && carried == 0 && missing == 0:
		return gammaOISourceLiveObserved
	case live == 0 && carried > 0 && missing == 0:
		return gammaOISourceCarriedForward
	case live > 0 || carried > 0:
		return gammaOISourceMixed
	default:
		return gammaOISourceMissing
	}
}

func gammaOIGenericTickRequested(genericTicks string) bool {
	for tick := range strings.SplitSeq(genericTicks, ",") {
		if strings.TrimSpace(tick) == ibkrlib.OptionOpenInterestGenericTick {
			return true
		}
	}
	return false
}
