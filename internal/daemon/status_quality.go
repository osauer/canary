// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/breadth/spx"
	"github.com/osauer/canary/v5/internal/daemon/datafarms"
	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/daemon/regimequality"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

const (
	regimeProjectionConsumerRepairTimeout = 2 * time.Second
	// A successful broker quote is direct evidence that the market-data path
	// works even when TWS did not replay its informational 2104 farm notice to
	// this daemon session. Keep that evidence short-lived: it supplements a
	// missing positive notice, but never overrides an explicit broken or
	// disconnected farm observation.
	marketDataWitnessTTL = 5 * time.Minute
)

func (s *Server) statusDataQuality() []rpc.DataQualityHealth {
	out := []rpc.DataQualityHealth{}
	if s.gamma != nil {
		if q, ok := regimequality.OfGamma(s.gamma.Snapshot(rpc.GammaZeroScopeCombined, time.Now)); ok {
			out = append(out, q)
		}
	}
	if q, ok := s.breadthStatusQuality(time.Now()); ok {
		out = append(out, q)
	}
	if s.regime.regimeSnapshots != nil {
		if snapshot, err := s.currentDecisionReadyRegimeSnapshot(s.regimeConsumerContext()); err == nil {
			out = append(out, regimequality.OfClusters(snapshot)...)
		} else {
			pending, _ := s.regime.regimeSnapshots.ProjectionFailure()
			quality := rpc.DataQualityHealth{
				Surface:         "regime",
				Status:          "unavailable",
				Summary:         "unavailable: no completed regime snapshot",
				PartialClusters: []string{"authority"},
			}
			if pending {
				quality.Status = "partial"
				quality.Summary = "partial: snapshot projection repair pending"
				quality.PartialClusters = []string{"projection"}
			}
			// The pending snapshot itself is not exposed as decision evidence,
			// but its observation timestamp still tells the operator which
			// publication is awaiting repair.
			if view, readErr := s.regime.regimeSnapshots.Current(); readErr == nil && view.Snapshot != nil {
				quality.AsOf = view.Snapshot.AsOf
			}
			out = append(out, quality)
		}
	}
	return out
}

// breadthStatusQuality reports the breadth surface on status.health when it
// is behind or serving a coverage-degraded snapshot. A converged
// current-session snapshot reports nothing — healthy surfaces stay silent
// here, matching the gamma row's convention. The summary carries what the
// operator would otherwise need the daemon log for: last-pass coverage and
// the scheduler's next attempt.
func (s *Server) breadthStatusQuality(now time.Time) (rpc.DataQualityHealth, bool) {
	if s.breadthLane.breadth == nil {
		return rpc.DataQualityHealth{}, false
	}
	snap, ok := s.breadthLane.breadth.Get()
	if !ok {
		return rpc.DataQualityHealth{}, false
	}
	target := spx.CompletedSessionKey(now)
	stale := snap.SessionKey != "" && snap.SessionKey != target
	short := s.breadthLane.breadth.CoverageShort()
	if !stale && !short {
		return rpc.DataQualityHealth{}, false
	}
	q := rpc.DataQualityHealth{
		Surface: "breadth",
		AsOf:    snap.AsOf,
	}
	var parts []string
	if stale {
		q.Status = "stale"
		q.StaleClusters = []string{"breadth"}
		parts = append(parts, fmt.Sprintf("stale: snapshot is for session %s, latest completed session is %s", snap.SessionKey, target))
	} else {
		q.Status = "degraded"
		q.DegradedClusters = []string{"breadth"}
	}
	if short {
		cov, mc := s.breadthLane.breadth.LastRefreshCoverage()
		parts = append(parts, fmt.Sprintf("last refresh pass covered %d/%d constituents, below the %.0f%% publication threshold", cov, mc, spx.MinCoverageFraction*100))
	}
	if next, exists := s.breadthLane.breadth.NextAttempt(); exists && next.After(now) {
		parts = append(parts, "next refresh attempt "+next.UTC().Format(time.RFC3339))
	}
	q.Summary = strings.Join(parts, "; ")
	return q, true
}

func (s *Server) regimeConsumerContext() context.Context {
	if s == nil {
		return context.Background()
	}
	s.mu.Lock()
	ctx := s.serverCtx
	s.mu.Unlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// currentDecisionReadyRegimeSnapshot is the non-triggering read boundary for
// daemon consumers whose output can affect a risk decision. A successful
// snapshot CAS can briefly be ahead of its streak, rule-stage, or decision
// journal projection. Such a revision is repaired under a small caller- or
// daemon-bounded context before it is returned; when repair cannot complete,
// callers must withhold the snapshot. This helper calls current, never serve,
// so a brief, Stress journal tick, or status poll cannot start market-data work.
func (s *Server) currentDecisionReadyRegimeSnapshot(ctx context.Context) (*rpc.RegimeSnapshotResult, error) {
	if s == nil || s.regime.regimeSnapshots == nil {
		return nil, fmt.Errorf("no daemon regime snapshot has completed yet")
	}
	cache := s.regime.regimeSnapshots
	view, err := cache.Current()
	if err != nil {
		return nil, err
	}
	if view.Snapshot == nil {
		return nil, fmt.Errorf("no daemon regime snapshot has completed yet")
	}

	pending, pendingRevision := cache.ProjectionFailure()
	if !pending || view.Revision < pendingRevision {
		// If a newer pending revision landed after current(), this detached
		// view is still the fully projected prior last-good and remains safe.
		return view.Snapshot, nil
	}
	if pendingRevision <= 0 || view.Revision != pendingRevision {
		return nil, rpc.Defect(fmt.Errorf("regime snapshot projection identity is inconsistent"))
	}

	parent := ctx
	if parent == nil {
		parent = s.regimeConsumerContext()
	}
	repairCtx, cancel := context.WithTimeout(parent, regimeProjectionConsumerRepairTimeout)
	defer cancel()
	if err := s.repairRegimeSnapshotProjections(repairCtx); err != nil {
		return nil, err
	}

	view, err = cache.Current()
	if err != nil {
		return nil, err
	}
	if view.Snapshot == nil {
		return nil, fmt.Errorf("no daemon regime snapshot has completed yet")
	}
	pending, pendingRevision = cache.ProjectionFailure()
	if pending && view.Revision >= pendingRevision {
		return nil, fmt.Errorf("regime snapshot projection revision %d remains pending", pendingRevision)
	}
	return view.Snapshot, nil
}

// historyReadiness is the history farm readiness plus the primary
// connector's stall verdict. It reads the connector without the reconnect
// that gatewayConnector triggers; a status read must not cause one.
func (s *Server) historyReadiness(connected bool, farms []ibkrlib.DataFarmStatus) datafarms.Readiness {
	readiness := datafarms.Historical(connected, farms)
	s.mu.Lock()
	c := s.connector
	s.mu.Unlock()
	since, stalled := c.HistoricalServiceStalled()
	return datafarms.WithHistoryStall(readiness, since, stalled)
}

func (s *Server) observeMarketDataWitness(at time.Time) {
	if s == nil {
		return
	}
	if at.IsZero() {
		at = time.Now()
	}
	s.marketCaches.marketDataWitnessAt.Store(at.UTC().UnixNano())
}

func (s *Server) marketDataWitnessCurrent(now time.Time) bool {
	if s == nil {
		return false
	}
	nanos := s.marketCaches.marketDataWitnessAt.Load()
	if nanos <= 0 {
		return false
	}
	at := time.Unix(0, nanos).UTC()
	return !at.After(now) && now.Sub(at) <= marketDataWitnessTTL
}

func quoteCarriesMarketDataWitness(q *rpc.Quote) bool {
	return q != nil && !q.Stale && (q.Bid != nil || q.Ask != nil || q.Last != nil)
}

// statusMarketDataAccess projects the connector's active market-data absence
// records onto the status.health wire shape. It is an observation surface: the
// records are in-memory, time-windowed, and route-keyed, so the projection
// reports what was refused and when the window lifts, and never derives an
// entitlement verdict or a gate from it.
//
// The absence Message is dropped rather than forwarded. It is broker free text,
// it does not survive as a typed field, and Reason is classified from the
// numeric code alone.
func statusMarketDataAccess(absences []ibkrlib.MarketDataAbsenceError) []rpc.MarketDataAccessHealth {
	out := make([]rpc.MarketDataAccessHealth, 0, len(absences))
	for _, absence := range absences {
		key := strings.TrimSpace(absence.Key)
		if key == "" {
			continue
		}
		out = append(out, rpc.MarketDataAccessHealth{
			FallbackDataType:   ibkrpoll.DataTypeName(absence.FallbackDataType),
			FallbackReceivedAt: absence.FallbackReceivedAt,
			RouteKey:           key,
			Symbol:             routeKeySymbol(key),
			Code:               absence.Code,
			Reason:             rpc.MarketDataAccessReason(absence.Code),
			ObservedAt:         absence.ObservedAt,
			RetryAt:            absence.RetryAt,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// routeKeySymbol extracts the leading symbol component of a connector route
// key. A bare symbol is its own key; an explicitly routed contract joins its
// components with "|" (see ibkr.MarketDataKeyForContract).
func routeKeySymbol(key string) string {
	symbol, _, _ := strings.Cut(key, "|")
	return strings.TrimSpace(symbol)
}
