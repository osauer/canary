// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/daemon/settingsdoc"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// reconcileRegimeSnapshotProjections settles the stored snapshot with the
// projections stored beside it. A publication commits them together, so a start
// finds them complete; a build that committed them one after the other can have
// stopped in between, and what is missing then is added in one commit. It runs
// before the RPC socket is published and judges only what is stored: what a
// commit without a certain outcome left in memory is read again.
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
	streaks, err := s.regimeProjectionStreakStore()
	if err != nil {
		return err
	}
	if err := streaks.UseCoreStore(s.coreStore); err != nil {
		return err
	}
	return s.settleRegimeProjections(ctx, snapshot, publication)
}

// settleRegimeProjections commits what the stored projections lack of a
// publication and lets the daemon read them.
func (s *Server) settleRegimeProjections(ctx context.Context, snapshot *rpc.RegimeSnapshotResult, publication regimecore.SnapshotPublication) error {
	projections, err := s.prepareRegimeProjections(ctx, snapshot, nil)
	if err != nil {
		return err
	}
	missing, err := projections.Project(publication)
	if err != nil {
		return err
	}
	if len(missing.Documents) > 0 || len(missing.Events) > 0 {
		if _, err := s.coreStore.SaveStateDocuments(ctx, missing, nil); err != nil {
			return fmt.Errorf("save regime projections: %w", err)
		}
	}
	return projections.Install(ctx, publication)
}

// regimeProjections derives the streaks, the rule stage, the decision and the
// receipt of one publication from what was stored before it. What it needs is
// read when it is prepared: the store cannot be read within the commit.
type regimeProjections struct {
	server   *Server
	snapshot *rpc.RegimeSnapshotResult
	streaks  *regimecore.StreakProjection
	stored   regimecore.StoredProjections
	// stage is the stored rule-stage latch at stageRevision, zero without one.
	stage          rulesRegimeStageState
	stageRevision  int64
	journalEnabled bool
}

// prepareRegimeProjections reads what the projections of a snapshot are judged
// on. evaluated carries the streaks its acquisition counted, nil when they are
// to be read back from the snapshot.
func (s *Server) prepareRegimeProjections(ctx context.Context, snapshot *rpc.RegimeSnapshotResult, evaluated *regimecore.StreakStore) (*regimeProjections, error) {
	streaks, err := s.regimeProjectionStreakStore()
	if err != nil {
		return nil, err
	}
	if snapshot == nil {
		return nil, errors.New("regime projection snapshot is unavailable")
	}
	p := &regimeProjections{server: s, snapshot: snapshot, journalEnabled: s.regimeJournalEnabled()}
	if p.streaks, err = streaks.PrepareProjection(ctx, evaluated); err != nil {
		return nil, err
	}
	if p.stored, err = regimecore.ReadProjections(ctx, s.coreStore); err != nil {
		return nil, err
	}
	if p.stage, p.stageRevision, err = s.storedRulesRegimeStage(ctx); err != nil {
		return nil, err
	}
	return p, nil
}

// Project derives every projection, the receipt last: it stands for all.
func (p *regimeProjections) Project(publication regimecore.SnapshotPublication) (corestore.StateCommit, error) {
	var commit corestore.StateCommit
	plan, err := p.stored.Plan(publication)
	if err != nil {
		return corestore.StateCommit{}, err
	}
	if err := p.streaks.Project(p.snapshot, plan.StreakPlan(), &commit); err != nil {
		return corestore.StateCommit{}, err
	}
	if err := p.projectRulesRegimeStage(plan, &commit); err != nil {
		return corestore.StateCommit{}, err
	}
	decision, err := p.stored.ProjectDecision(p.snapshot, plan, p.journalEnabled, &commit)
	if err != nil {
		return corestore.StateCommit{}, err
	}
	if err := p.stored.ProjectReceipt(publication, decision, &commit); err != nil {
		return corestore.StateCommit{}, err
	}
	return commit, nil
}

// Install lets the daemon read the committed streaks and the rules the
// committed stage.
func (p *regimeProjections) Install(ctx context.Context, publication regimecore.SnapshotPublication) error {
	p.streaks.Install()
	return p.server.publishRulesRegimeStageProjection(ctx, publication)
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

// storedRulesRegimeStage is the stored rule-stage latch and its revision, zero
// without one.
func (s *Server) storedRulesRegimeStage(ctx context.Context) (rulesRegimeStageState, int64, error) {
	doc, ok, err := s.coreStore.GetStateDocument(ctx, stateio.DaemonStateScope, stateKindRulesRegimeStage)
	if err != nil {
		return rulesRegimeStageState{}, 0, fmt.Errorf("read rules regime stage projection: %w", err)
	}
	if !ok {
		return rulesRegimeStageState{Version: rulesRegimeStageStateVer}, 0, nil
	}
	state, err := decodeRulesRegimeStageState(doc.JSON)
	if err != nil {
		return rulesRegimeStageState{}, 0, fmt.Errorf("decode rules regime stage projection: %w", err)
	}
	return state, doc.Revision, nil
}

func (p *regimeProjections) projectRulesRegimeStage(plan regimecore.ProjectionPlan, commit *corestore.StateCommit) error {
	state, publication := p.stage, plan.Publication
	position, err := rulesRegimeProjectionPosition(state, p.stageRevision > 0, plan)
	if err != nil {
		return err
	}
	base := state.withoutProjectionHistory()
	if position == regimecore.ProjectionCurrent {
		if !state.previousPresent {
			return fmt.Errorf("rules regime stage projection revision %d is missing its publication barrier predecessor", publication.Revision)
		}
		base = state.previousState()
		if plan.Previous != nil && !regimecore.ExactSnapshotPublication(base.publication, *plan.Previous) {
			return fmt.Errorf("rules regime stage projection predecessor diverges from receipted revision %d", plan.Previous.Revision)
		}
		if !equalRulesRegimeStageState(state, latchedRulesRegimeStageState(base, p.snapshot, publication)) {
			return fmt.Errorf("rules regime stage projection content mismatch at snapshot revision %d", publication.Revision)
		}
	}
	// A build without the outage floor left its latch below it. Raise it now,
	// on a receipted publication too: it only tightens, and a next publication
	// that merely holds would never apply it.
	expected := projectedRulesRegimeStageState(base, p.snapshot, publication)
	if position == regimecore.ProjectionCurrent && equalRulesRegimeStageState(state, expected) {
		return nil
	}
	raw, err := json.Marshal(expected)
	if err != nil {
		return fmt.Errorf("encode rules regime stage projection: %w", err)
	}
	commit.Documents = append(commit.Documents, corestore.StateDocumentCAS{
		ScopeKey: stateio.DaemonStateScope, Kind: stateKindRulesRegimeStage, ExpectedRevision: p.stageRevision, JSON: raw,
	})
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
	state, _, err := s.storedRulesRegimeStage(ctx)
	if err != nil {
		return err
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
