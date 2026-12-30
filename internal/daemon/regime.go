// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/daemon/regimequality"
	"github.com/osauer/canary/v5/internal/regime"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
)

// handleRegimeSnapshot fans out fetches for all risk-regime
// dashboard indicators in parallel and assembles one consolidated
// envelope. Per-indicator failures are localised — a stale VIX feed
// doesn't fail the whole call; the affected row carries
// Status="error" or "unavailable" with a notes string the consumer
// can render.
//
// This is the surface the dashboard generator and the MCP
// natural-language interface call. The daemon attaches compact
// spec-default band metadata so JSON/MCP clients can read one stable
// agent surface, while the raw measurements remain present for
// renderers that want to apply their own thresholds.
//
// Dealer gamma is daemon-prewarmed after gateway startup. During option RTH,
// a successful last-good refreshes behind the served value on the cache's
// 15-minute soft TTL; outside RTH automatic refresh is not due. A cold cache
// still returns Status="computing" plus an ETA once work is in flight.
//
// USD/JPY and breadth may surface
// Status="unavailable" depending on classifySymbol coverage at
// snapshot time — see the per-indicator notes for the disposition.
func (s *Server) handleRegimeSnapshot(ctx context.Context, _ *rpc.Request) (*rpc.RegimeSnapshotResult, error) {
	brokerScope := s.currentBrokerStateScope()
	if s.regime.regimeSnapshots == nil {
		return nil, regimecore.NewSnapshotCacheUnavailableError(errors.New("regime snapshot authority is not attached"))
	}
	if err := s.repairRegimeSnapshotProjections(ctx); err != nil {
		return nil, regimecore.NewSnapshotCacheUnavailableError(err)
	}
	view, err := s.regime.regimeSnapshots.Serve(ctx, s.acquireRegimeSnapshot)
	if err != nil {
		return nil, err
	}
	if view.Snapshot == nil {
		return nil, regimecore.NewSnapshotCacheUnavailableError(regimecore.ErrSnapshotRefreshIncomplete)
	}
	s.observeRegimeAlertShadow(ctx, view.Snapshot, brokerScope)
	return view.Snapshot, nil
}

func (s *Server) repairRegimeSnapshotProjections(ctx context.Context) error {
	pending, _ := s.regime.regimeSnapshots.ProjectionFailure()
	if !pending {
		return nil
	}
	s.regime.regimeProjectionRepairMu.Lock()
	defer s.regime.regimeProjectionRepairMu.Unlock()
	pending, revision := s.regime.regimeSnapshots.ProjectionFailure()
	if !pending {
		return nil
	}
	// A blocked store may hold a commit that nothing has vouched for yet.
	if !s.coreStore.Health().Ready {
		return fmt.Errorf("repair regime snapshot projection revision %d: %w", revision, corestore.ErrBlocked)
	}
	if err := s.reconcileRegimeSnapshotProjections(ctx, s.regime.regimeSnapshots); err != nil {
		return fmt.Errorf("repair regime snapshot projection revision %d: %w", revision, err)
	}
	return s.regime.regimeSnapshots.MarkProjectionRepaired(revision)
}

// acquireRegimeSnapshot performs one market-data fan-out and finalizes its
// classified semantics. It is the only path allowed to tick streaks, latch
// rulebook state, journal a decision, or update status quality, and it does so
// only after all eight workers returned before the acquisition deadline.
func (s *Server) acquireRegimeSnapshot(ctx context.Context) (*rpc.RegimeSnapshotResult, bool, regimecore.SnapshotPrepareFunc, error) {
	reads := s.brokerReads()
	if reads == nil {
		return nil, false, nil, s.sessionUnavailableError()
	}

	sources := regimecore.PublicSources()
	if s.testSeams.regimeSourcesForTest != nil {
		sources = *s.testSeams.regimeSourcesForTest
	}
	deps := regimecore.NewReader(reads, sources, s.regimeDependencyWarnf, s.regime.regimeSeries, s.regime.regimeHistory, time.Now)
	outcome := deps.Read(
		ctx,
		func(c context.Context) rpc.RegimeGammaZero {
			if s.notServedHere(api.GammaZeroSPX.Name) {
				// The gamma read needs option chains this broker does not serve.
				deps.Gaps.Add(regimecore.GammaInput, broker.ErrNotSupplied)
			}
			return fetchRegimeGamma(c, s)
		},
		func(c context.Context) rpc.RegimeBreadth {
			envelope, err := s.handleBreadthSPX(c, &rpc.Request{
				Method: rpc.MethodBreadthSPX,
				Params: json.RawMessage(`{}`),
			})
			return regimecore.BreadthRow(envelope, err, time.Now)
		},
		s.regimeContentionMessage,
	)
	res := outcome.Snapshot
	if !outcome.Complete {
		return res, false, nil, nil
	}
	if s.regime.regimeSnapshots != nil {
		if view, err := s.regime.regimeSnapshots.Current(); err == nil {
			regimecore.CarryVIXTerm(res, view.Snapshot, res.AsOf)
		}
	}
	// Official-calendar tape session, stamped once from the snapshot clock so
	// lifecycle gating, the decisions journal, and every serve surface read
	// the same classification. Closed dates bar frozen SPY/VIX prints from
	// entering or holding tape-driven lifecycle stages (fail-open when empty).
	res.TapeSessionState, res.TapeSessionReason, res.TapeNextOpen = rpc.TapeSessionFor(res.AsOf)
	// Classification + confirmation policy run once, here: band (with
	// red-exit hysteresis), streak tick, cadence freshness, and
	// eligibility per row. Every downstream consumer — composite,
	// lifecycle, CLI, Stress, SPA — reads the served results
	// (internal-docs/design/regime-calibration.md).
	evaluatedStreaks := s.regime.streaks
	if s.regime.streaks != nil {
		evaluatedStreaks = s.regime.streaks.CloneForRegimeEvaluation()
	}
	policies := regimecore.ApplyStreaks(res, evaluatedStreaks)
	regimecore.AnnotateMetadata(res, policies)
	// Cluster tallies via the shared rpc combination. The verdict needs
	// the lifecycle stage (single wording table), so it is assigned after
	// the lifecycle below.
	res.Composite = regimecore.BuildComposite(res)
	res.Summary = regimecore.BuildSummary(res)
	res.WarningDetails = append(regimecore.BuildWarnings(res), regimecore.GapWarnings(reads.Kind(), deps.Gaps)...)
	res.DataQuality = regimequality.Of(res)
	res.SourceHealth = regime.BuildSourceHealth(res, res.AsOf)
	res.Lifecycle = regime.BuildLifecycle(res)
	res.Composite.Verdict = regime.Headline(res.Composite, res.Lifecycle.Stage)
	res.Summary.Label = res.Composite.Verdict
	res.Posture = regime.BuildPosture(res)
	res.Fingerprint = rpc.BuildRegimeFingerprint(res)
	prepare := func(publishContext context.Context) (regimecore.SnapshotProjections, error) {
		return s.prepareRegimeProjections(publishContext, res, evaluatedStreaks)
	}
	return res, true, prepare, nil
}

// regimeContentionMessage produces the partial-envelope ErrorMessage
// for the regime fan-out's deadline-fired branch. Reads
// s.backgroundTasks() so the message names the daemon-internal task
// that was running when the deadline fired, rather than the generic
// v0.27.6 hedge "concurrent breadth/gamma work".
//
// Called fresh at deadline-fired time so the names reflect the state
// at that moment, not a stale snapshot from handler entry. The
// empty-list case falls through to a gateway-side hedge — the
// daemon couldn't identify an internal cause, so the contention is
// somewhere else (rate-limit headroom, market-data farm).
func (s *Server) regimeContentionMessage() string {
	tasks := s.backgroundTasks()
	names := make([]string, 0, len(tasks))
	for _, task := range tasks {
		// The current acquisition is itself advertised so the idle watcher
		// keeps the daemon alive. It is not contention with itself and must not
		// appear in its own timeout diagnosis.
		if task.Name != "regime-refresh" {
			names = append(names, task.Name)
		}
	}
	if len(names) == 0 {
		return "regime fan-out exceeded handler deadline (gateway-side timeout; no daemon-internal contention detected)"
	}
	return fmt.Sprintf("regime fan-out exceeded handler deadline (contended with daemon-internal task(s): %s)", strings.Join(names, ", "))
}
