// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/daemon/settingsdoc"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// reconcileRegimeSnapshotProjections repairs the narrow crash window between
// the authoritative snapshot CAS and its derived projector commits. It runs
// before the RPC socket is published. Replays are idempotent and the receipt is
// advanced only after every projector succeeds.
func (s *Server) reconcileRegimeSnapshotProjections(ctx context.Context, cache *regimecore.SnapshotCache) error {
	publication, snapshot, err := cache.Publication()
	if err != nil {
		return err
	}
	if snapshot == nil {
		receipt, ok, err := regimecore.LoadProjectionReceipt(ctx, s.coreStore)
		if err != nil {
			return err
		}
		if ok {
			return fmt.Errorf("regime projection receipt revision %d exists without an authoritative snapshot", receipt.SnapshotRevision)
		}
		return nil
	}
	plan, err := regimecore.PrepareProjectionPlan(ctx, s.coreStore, publication)
	if err != nil {
		return err
	}
	streaks, err := s.regimeProjectionStreakStore()
	if err != nil {
		return err
	}
	if err := streaks.ReconcileRegimeProjection(ctx, snapshot, plan.StreakPlan()); err != nil {
		return err
	}
	return s.settleRegimeProjections(ctx, snapshot, plan, publication)
}

// commitRegimeSnapshotProjections is the normal after-publish barrier. The
// rule-stage candidate is durable before the decision disposition and receipt,
// but cannot become the in-memory rulebook latch until both have committed.
func (s *Server) commitRegimeSnapshotProjections(ctx context.Context, snapshot *rpc.RegimeSnapshotResult, evaluated *regimecore.StreakStore, publication regimecore.SnapshotPublication) error {
	plan, err := regimecore.PrepareProjectionPlan(ctx, s.coreStore, publication)
	if err != nil {
		return err
	}
	streaks, err := s.regimeProjectionStreakStore()
	if err != nil {
		return err
	}
	if evaluated != nil {
		if err := streaks.CommitRegimeEvaluation(ctx, evaluated, plan.StreakPlan()); err != nil {
			return err
		}
	} else if err := streaks.ReconcileRegimeProjection(ctx, snapshot, plan.StreakPlan()); err != nil {
		return err
	}
	return s.settleRegimeProjections(ctx, snapshot, plan, publication)
}

// settleRegimeProjections makes the rule stage durable, then the decision and
// the receipt, and only then lets rules read the stage. A failure stops before
// the next step, so the receipt never claims a projection that is missing.
func (s *Server) settleRegimeProjections(ctx context.Context, snapshot *rpc.RegimeSnapshotResult, plan regimecore.ProjectionPlan, publication regimecore.SnapshotPublication) error {
	if err := s.reconcileRulesRegimeStageProjection(ctx, snapshot, plan); err != nil {
		return err
	}
	decisionEvent, err := s.reconcileRegimeDecisionProjection(ctx, snapshot, plan)
	if err != nil {
		return err
	}
	if err := regimecore.RecordProjectionReceipt(ctx, s.coreStore, publication, decisionEvent); err != nil {
		return err
	}
	return s.publishRulesRegimeStageProjection(ctx, publication)
}

func (s *Server) regimeProjectionStreakStore() (*regimecore.StreakStore, error) {
	if s == nil || s.coreStore == nil {
		return nil, errors.New("regime streak SQLite authority is unavailable")
	}
	if s.regime.streaks == nil {
		streaks := regimecore.NewStreakStore()
		if err := streaks.UseCoreStore(s.coreStore); err != nil {
			return nil, err
		}
		s.regime.streaks = streaks
	}
	return s.regime.streaks, nil
}

func (s *Server) reconcileRulesRegimeStageProjection(ctx context.Context, snapshot *rpc.RegimeSnapshotResult, plan regimecore.ProjectionPlan) error {
	return s.projectRulesRegimeStageExact(ctx, snapshot, plan.Publication, plan)
}

func (s *Server) projectRulesRegimeStageExact(ctx context.Context, snapshot *rpc.RegimeSnapshotResult, publication regimecore.SnapshotPublication, plan regimecore.ProjectionPlan) error {
	if s == nil || s.coreStore == nil {
		return errors.New("rules regime stage SQLite authority is unavailable")
	}
	if snapshot == nil {
		return errors.New("rules regime stage snapshot is unavailable")
	}
	if !regimecore.ExactSnapshotPublication(publication, plan.Publication) {
		return errors.New("rules regime stage projection plan does not match publication")
	}
	doc, ok, err := s.coreStore.GetStateDocument(ctx, stateio.DaemonStateScope, stateKindRulesRegimeStage)
	if err != nil {
		return fmt.Errorf("read rules regime stage projection: %w", err)
	}
	state := rulesRegimeStageState{Version: rulesRegimeStageStateVer}
	if ok {
		state, err = decodeRulesRegimeStageState(doc.JSON)
		if err != nil {
			return fmt.Errorf("decode rules regime stage projection: %w", err)
		}
	}
	position, err := rulesRegimeProjectionPosition(state, ok, plan)
	if err != nil {
		return err
	}
	if position == regimecore.ProjectionCurrent {
		if !state.previousPresent {
			return fmt.Errorf("rules regime stage projection revision %d is missing its publication barrier predecessor", publication.Revision)
		}
		base := state.previousState()
		if plan.Previous != nil && !regimecore.ExactSnapshotPublication(base.publication, *plan.Previous) {
			return fmt.Errorf("rules regime stage projection predecessor diverges from receipted revision %d", plan.Previous.Revision)
		}
		if !equalRulesRegimeStageState(state, latchedRulesRegimeStageState(base, snapshot, publication)) {
			return fmt.Errorf("rules regime stage projection content mismatch at snapshot revision %d", publication.Revision)
		}
		// A build without the outage floor left its latch below it. Raise it
		// now, on a receipted publication too: it only tightens, and a next
		// publication that merely holds would never apply it.
		expected := projectedRulesRegimeStageState(base, snapshot, publication)
		if equalRulesRegimeStageState(state, expected) {
			return nil
		}
		return s.writeRulesRegimeStageProjection(ctx, expected, doc.Revision)
	}

	// Without a document, doc.Revision is zero: the write creates it.
	expected := projectedRulesRegimeStageState(state.withoutProjectionHistory(), snapshot, publication)
	return s.writeRulesRegimeStageProjection(ctx, expected, doc.Revision)
}

func (s *Server) writeRulesRegimeStageProjection(ctx context.Context, state rulesRegimeStageState, expectedRevision int64) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("encode rules regime stage projection: %w", err)
	}
	if _, err := s.coreStore.SaveStateDocument(ctx, time.Time{}, corestore.StateDocumentCAS{
		ScopeKey: stateio.DaemonStateScope, Kind: stateKindRulesRegimeStage,
		ExpectedRevision: expectedRevision, JSON: raw,
	}); err != nil {
		return fmt.Errorf("write rules regime stage projection: %w", err)
	}
	return nil
}

func rulesRegimeProjectionPosition(state rulesRegimeStageState, exists bool, plan regimecore.ProjectionPlan) (regimecore.ProjectionPosition, error) {
	publication := plan.Publication
	if exists && regimecore.HasAnySnapshotPublicationIdentity(state.publication) {
		switch {
		case regimecore.ExactSnapshotPublication(state.publication, publication):
			return regimecore.ProjectionCurrent, nil
		case state.publication.Revision > publication.Revision:
			return 0, fmt.Errorf("rules regime stage projection revision %d is ahead of snapshot revision %d", state.publication.Revision, publication.Revision)
		case state.publication.Revision == publication.Revision:
			return 0, fmt.Errorf("rules regime stage projection diverges at snapshot revision %d", publication.Revision)
		case plan.Previous != nil && regimecore.ExactSnapshotPublication(state.publication, *plan.Previous):
			return regimecore.ProjectionPrevious, nil
		case plan.Previous != nil && state.publication.Revision == plan.Previous.Revision:
			return 0, fmt.Errorf("rules regime stage projection diverges from receipted revision %d", plan.Previous.Revision)
		default:
			return 0, fmt.Errorf("rules regime stage projection revision %d cannot safely advance to snapshot revision %d", state.publication.Revision, publication.Revision)
		}
	}
	if plan.ValidateOnly {
		return 0, fmt.Errorf("rules regime stage projection metadata is missing at receipted snapshot revision %d", publication.Revision)
	}
	if !plan.Initial || plan.Previous != nil {
		return 0, fmt.Errorf("legacy rules regime stage projection metadata cannot safely advance to snapshot revision %d", publication.Revision)
	}
	return regimecore.ProjectionInitial, nil
}

// projectedRulesRegimeStageState is the latch a publication leaves. The
// outage floor raises the latch the publication starts from, so the stored
// predecessor carries the raise too. Builds without the floor recompute the
// latch from that predecessor at every start and refuse to start on any
// difference; stored this way they accept it and keep the raise.
func projectedRulesRegimeStageState(base rulesRegimeStageState, snapshot *rpc.RegimeSnapshotResult, publication regimecore.SnapshotPublication) rulesRegimeStageState {
	return latchedRulesRegimeStageState(raisedByOutageFloor(base, snapshot), snapshot, publication)
}

// latchedRulesRegimeStageState latches the stage a snapshot read, or holds
// base when it read none. A closed date always holds: with the tape terms
// gated its stage rests on clusters alone and must neither refresh nor relax
// the latch, so the last trading date's stage ages into the carried path
// until the next open reads one.
func latchedRulesRegimeStageState(base rulesRegimeStageState, snapshot *rpc.RegimeSnapshotResult, publication regimecore.SnapshotPublication) rulesRegimeStageState {
	base = base.withoutProjectionHistory()
	next := base
	next.Version = rulesRegimeStageStateVer
	if snapshot.TapeSessionState != rpc.TapeSessionClosedDate {
		if bucket := bucketRegimeStage(snapshot.Lifecycle.Stage); bucket != "" {
			next.Bucket = bucket
			next.Stage = snapshot.Lifecycle.Stage
			next.AsOf = publication.PublishedAt.UTC()
		}
	}
	next.publication = publication
	next.previousPresent = true
	next.previousBucket = base.Bucket
	next.previousStage = base.Stage
	next.previousAsOf = base.AsOf
	next.previous = base.publication
	return next
}

func (s *Server) publishRulesRegimeStageProjection(ctx context.Context, publication regimecore.SnapshotPublication) error {
	if s == nil || s.coreStore == nil {
		return errors.New("rules regime stage SQLite authority is unavailable")
	}
	receipt, ok, err := regimecore.LoadProjectionReceipt(ctx, s.coreStore)
	if err != nil {
		return fmt.Errorf("load rule-stage publication receipt: %w", err)
	}
	if !ok || receipt.Version != regimecore.ProjectionReceiptVersion ||
		!regimecore.ExactSnapshotPublication(regimecore.PublicationOfReceipt(receipt), publication) {
		return fmt.Errorf("refuse to publish unreceipted rules regime stage revision %d", publication.Revision)
	}
	doc, ok, err := s.coreStore.GetStateDocument(ctx, stateio.DaemonStateScope, stateKindRulesRegimeStage)
	if err != nil || !ok {
		if err != nil {
			return fmt.Errorf("load receipted rules regime stage projection: %w", err)
		}
		return errors.New("load receipted rules regime stage projection: state is missing")
	}
	state, err := decodeRulesRegimeStageState(doc.JSON)
	if err != nil {
		return fmt.Errorf("decode receipted rules regime stage projection: %w", err)
	}
	if !regimecore.ExactSnapshotPublication(state.publication, publication) {
		return fmt.Errorf("rules regime stage projection does not match receipted snapshot revision %d", publication.Revision)
	}
	state = state.withoutProjectionHistory()
	s.publishRulesRegimeStageState(state, publication)
	return nil
}

func (s *Server) regimeJournalEnabled() bool {
	return settingsdoc.RegimeJournalEnabled(s.policies.platformSettings.snapshot())
}

func (s *Server) reconcileRegimeDecisionProjection(ctx context.Context, snapshot *rpc.RegimeSnapshotResult, plan regimecore.ProjectionPlan) (string, error) {
	if s == nil || s.coreStore == nil || snapshot == nil {
		return "", errors.New("regime decision projection authority is unavailable")
	}
	if s.regime.regimeDecisions == nil {
		s.regime.regimeDecisions = &regimecore.DecisionJournal{}
	}
	s.regime.regimeDecisions.AttachIfDetached(s.coreStore)
	return regimecore.ReconcileDecisions(ctx, s.coreStore, s.regime.regimeDecisions, snapshot, plan, s.regimeJournalEnabled())
}
