// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/daemon/regimecore"
	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/rpc"
)

const (
	regimeProjectionReceiptKind     = "regime_snapshot.projections.v1"
	regimeProjectionReceiptVersion  = 3
	regimeProjectionReceiptPrevious = 2
	regimeProjectionReceiptLegacy   = 1

	regimeDecisionProjectionStateKind     = "regime_snapshot.decision_projection.v1"
	regimeDecisionProjectionStateVersion  = 2
	regimeDecisionProjectionStatePrevious = 1
	regimeDecisionEventRecorded           = "recorded"
	regimeDecisionEventSkippedUnchanged   = "skipped_unchanged"
	regimeDecisionEventDisabled           = "disabled_by_setting"
)

// regimeProjectionReceipt is written only after streaks, the rule-stage
// latch, and the decision journal have all accepted one authoritative Regime
// publication. Its snapshot revision and SQLite commit timestamp form a stable
// recovery identity across restart; wall-clock snapshot as_of alone does not.
type regimeProjectionReceipt struct {
	Version             int             `json:"version"`
	SnapshotRevision    int64           `json:"snapshot_revision"`
	SnapshotPublishedAt time.Time       `json:"snapshot_published_at"`
	SnapshotFingerprint rpc.Fingerprint `json:"snapshot_fingerprint"`
	DecisionEvent       string          `json:"decision_event"`
}

// regimeProjectionPlan pins the one safe recovery relation. A projection may
// already match the current publication, or may advance exactly once from the
// prior receipted publication (missing/legacy metadata is accepted only for a
// first publication with no receipt). When the receipt already names current,
// validateOnly forbids every content or metadata repair but two: a streak's
// last value, and an outage floor the stored rule stage lacks.
type regimeProjectionPlan struct {
	publication      regimecore.SnapshotPublication
	receipt          regimeProjectionReceipt
	receiptOK        bool
	validateOnly     bool
	initial          bool
	legacyReceipt    bool
	previous         *regimecore.SnapshotPublication
	previousDecision string
}

type regimeProjectionPosition uint8

const (
	regimeProjectionInitial regimeProjectionPosition = iota
	regimeProjectionPrevious
	regimeProjectionCurrent
)

type regimeDecisionProjectionState struct {
	Version             int             `json:"version"`
	SnapshotRevision    int64           `json:"snapshot_revision"`
	SnapshotPublishedAt time.Time       `json:"snapshot_published_at"`
	SnapshotFingerprint rpc.Fingerprint `json:"snapshot_fingerprint"`
	DecisionEvent       string          `json:"decision_event"`
}

func (p regimeProjectionPlan) streakPlan() regimecore.StreakProjectionPlan {
	return regimecore.StreakProjectionPlan{
		Publication:  p.publication,
		ValidateOnly: p.validateOnly,
		Initial:      p.initial,
		Previous:     p.previous,
	}
}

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
		receipt, ok, err := s.loadRegimeProjectionReceipt(ctx)
		if err != nil {
			return err
		}
		if ok {
			return fmt.Errorf("regime projection receipt revision %d exists without an authoritative snapshot", receipt.SnapshotRevision)
		}
		return nil
	}
	plan, err := s.prepareRegimeProjectionPlan(ctx, publication)
	if err != nil {
		return err
	}
	streaks, err := s.regimeProjectionStreakStore()
	if err != nil {
		return err
	}
	if err := streaks.ReconcileRegimeProjection(ctx, snapshot, plan.streakPlan()); err != nil {
		return err
	}
	return s.settleRegimeProjections(ctx, snapshot, plan, publication)
}

// commitRegimeSnapshotProjections is the normal after-publish barrier. The
// rule-stage candidate is durable before the decision disposition and receipt,
// but cannot become the in-memory rulebook latch until both have committed.
func (s *Server) commitRegimeSnapshotProjections(ctx context.Context, snapshot *rpc.RegimeSnapshotResult, evaluated *regimecore.StreakStore, publication regimecore.SnapshotPublication) error {
	plan, err := s.prepareRegimeProjectionPlan(ctx, publication)
	if err != nil {
		return err
	}
	streaks, err := s.regimeProjectionStreakStore()
	if err != nil {
		return err
	}
	if evaluated != nil {
		if err := streaks.CommitRegimeEvaluation(ctx, evaluated, plan.streakPlan()); err != nil {
			return err
		}
	} else if err := streaks.ReconcileRegimeProjection(ctx, snapshot, plan.streakPlan()); err != nil {
		return err
	}
	return s.settleRegimeProjections(ctx, snapshot, plan, publication)
}

// settleRegimeProjections makes the rule stage durable, then the decision and
// the receipt, and only then lets rules read the stage. A failure stops before
// the next step, so the receipt never claims a projection that is missing.
func (s *Server) settleRegimeProjections(ctx context.Context, snapshot *rpc.RegimeSnapshotResult, plan regimeProjectionPlan, publication regimecore.SnapshotPublication) error {
	if err := s.reconcileRulesRegimeStageProjection(ctx, snapshot, plan); err != nil {
		return err
	}
	decisionEvent, err := s.reconcileRegimeDecisionProjection(ctx, snapshot, plan)
	if err != nil {
		return err
	}
	if err := s.recordRegimeProjectionReceiptWithDecision(ctx, publication, decisionEvent); err != nil {
		return err
	}
	return s.publishRulesRegimeStageProjection(ctx, publication)
}

func (s *Server) regimeProjectionStreakStore() (*regimecore.StreakStore, error) {
	if s == nil || s.coreStore == nil {
		return nil, errors.New("regime streak SQLite authority is unavailable")
	}
	if s.regime.streaks == nil {
		streaks := regimecore.NewStreakStore("")
		if err := streaks.UseCoreStore(s.coreStore); err != nil {
			return nil, err
		}
		s.regime.streaks = streaks
	}
	return s.regime.streaks, nil
}

func (s *Server) prepareRegimeProjectionPlan(ctx context.Context, publication regimecore.SnapshotPublication) (regimeProjectionPlan, error) {
	publication.PublishedAt = publication.PublishedAt.UTC()
	if err := regimecore.ValidateSnapshotPublication(publication); err != nil {
		return regimeProjectionPlan{}, err
	}
	plan := regimeProjectionPlan{publication: publication, initial: publication.Revision == 1}
	receipt, ok, err := s.loadRegimeProjectionReceipt(ctx)
	if err != nil {
		return regimeProjectionPlan{}, err
	}
	if !ok {
		if publication.Revision != 1 {
			return regimeProjectionPlan{}, fmt.Errorf("regime projection receipt is missing for snapshot revision %d", publication.Revision)
		}
		return plan, nil
	}
	plan.receipt, plan.receiptOK = receipt, true
	if receipt.Version == regimeProjectionReceiptLegacy {
		if receipt.SnapshotRevision != 1 {
			return regimeProjectionPlan{}, fmt.Errorf("legacy regime projection receipt revision %d cannot be repaired", receipt.SnapshotRevision)
		}
		plan.legacyReceipt = true
	}
	if receipt.SnapshotRevision > publication.Revision {
		return regimeProjectionPlan{}, fmt.Errorf("regime projection receipt revision %d is ahead of snapshot revision %d", receipt.SnapshotRevision, publication.Revision)
	}
	if regimecore.ExactSnapshotPublication(publicationFromRegimeProjectionReceipt(receipt), publication) {
		plan.validateOnly = true
		return plan, nil
	}
	if receipt.SnapshotRevision == publication.Revision {
		return regimeProjectionPlan{}, fmt.Errorf("regime projection receipt revision %d cannot safely recover divergent snapshot publication", receipt.SnapshotRevision)
	}
	if receipt.SnapshotRevision != publication.Revision-1 {
		return regimeProjectionPlan{}, fmt.Errorf("regime projection receipt revision %d cannot safely recover snapshot revision %d", receipt.SnapshotRevision, publication.Revision)
	}
	previous := publicationFromRegimeProjectionReceipt(receipt)
	plan.previous = &previous
	plan.previousDecision = receipt.DecisionEvent
	if plan.legacyReceipt {
		plan.previousDecision = regimeDecisionEventRecorded
	}
	return plan, nil
}

func (s *Server) loadRegimeProjectionReceipt(ctx context.Context) (regimeProjectionReceipt, bool, error) {
	if s == nil || s.coreStore == nil {
		return regimeProjectionReceipt{}, false, errors.New("regime projection SQLite authority is unavailable")
	}
	doc, ok, err := s.coreStore.GetStateDocument(ctx, stateio.DaemonStateScope, regimeProjectionReceiptKind)
	if err != nil || !ok {
		return regimeProjectionReceipt{}, ok, err
	}
	receipt, err := decodeRegimeProjectionReceipt(doc.JSON)
	if err != nil {
		return regimeProjectionReceipt{}, false, fmt.Errorf("decode regime projection receipt: %w", err)
	}
	return receipt, true, nil
}

func (s *Server) recordRegimeProjectionReceiptWithDecision(ctx context.Context, publication regimecore.SnapshotPublication, decisionEvent string) error {
	if s == nil || s.coreStore == nil {
		return errors.New("regime projection SQLite authority is unavailable")
	}
	if err := regimecore.ValidateSnapshotPublication(publication); err != nil {
		return err
	}
	if !validRegimeDecisionEventDisposition(decisionEvent) {
		return fmt.Errorf("regime projection decision event disposition %q is invalid", decisionEvent)
	}
	doc, ok, err := s.coreStore.GetStateDocument(ctx, stateio.DaemonStateScope, regimeProjectionReceiptKind)
	if err != nil {
		return fmt.Errorf("load regime projection receipt for update: %w", err)
	}
	if ok {
		current, err := decodeRegimeProjectionReceipt(doc.JSON)
		if err != nil {
			return fmt.Errorf("decode regime projection receipt for update: %w", err)
		}
		if regimecore.ExactSnapshotPublication(publicationFromRegimeProjectionReceipt(current), publication) {
			if current.Version == regimeProjectionReceiptVersion && current.DecisionEvent == decisionEvent {
				return nil
			}
			if current.Version == regimeProjectionReceiptVersion && current.DecisionEvent != decisionEvent {
				return fmt.Errorf("regime projection receipt decision disposition mismatch at snapshot revision %d", publication.Revision)
			}
		}
		if current.SnapshotRevision > publication.Revision {
			return fmt.Errorf("refuse to move regime projection receipt backwards from revision %d to %d", current.SnapshotRevision, publication.Revision)
		}
		if current.SnapshotRevision == publication.Revision &&
			!regimecore.ExactSnapshotPublication(publicationFromRegimeProjectionReceipt(current), publication) {
			return fmt.Errorf("refuse to replace divergent regime projection receipt at revision %d", publication.Revision)
		}
	}
	receipt := regimeProjectionReceipt{
		Version: regimeProjectionReceiptVersion, SnapshotRevision: publication.Revision,
		SnapshotPublishedAt: publication.PublishedAt.UTC(), SnapshotFingerprint: publication.Fingerprint,
		DecisionEvent: decisionEvent,
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return fmt.Errorf("encode regime projection receipt: %w", err)
	}
	expected := int64(0)
	if ok {
		expected = doc.Revision
	}
	if _, err := s.coreStore.CompareAndSwapStateDocument(ctx, corestore.StateDocumentCAS{
		ScopeKey: stateio.DaemonStateScope, Kind: regimeProjectionReceiptKind, ExpectedRevision: expected, JSON: raw,
	}); err != nil {
		return fmt.Errorf("persist regime projection receipt: %w", err)
	}
	return nil
}

func publicationFromRegimeProjectionReceipt(receipt regimeProjectionReceipt) regimecore.SnapshotPublication {
	return regimecore.SnapshotPublication{
		Revision: receipt.SnapshotRevision, PublishedAt: receipt.SnapshotPublishedAt.UTC(), Fingerprint: receipt.SnapshotFingerprint,
	}
}

func validRegimeDecisionEventDisposition(disposition string) bool {
	return disposition == regimeDecisionEventRecorded || disposition == regimeDecisionEventSkippedUnchanged ||
		disposition == regimeDecisionEventDisabled
}

func decodeRegimeProjectionReceipt(raw []byte) (regimeProjectionReceipt, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var receipt regimeProjectionReceipt
	if err := decoder.Decode(&receipt); err != nil {
		return regimeProjectionReceipt{}, err
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return regimeProjectionReceipt{}, errors.New("regime projection receipt has trailing JSON")
		}
		return regimeProjectionReceipt{}, err
	}
	if receipt.Version != regimeProjectionReceiptVersion && receipt.Version != regimeProjectionReceiptPrevious &&
		receipt.Version != regimeProjectionReceiptLegacy {
		return regimeProjectionReceipt{}, errors.New("regime projection receipt version is invalid")
	}
	if receipt.SnapshotRevision <= 0 || receipt.SnapshotPublishedAt.IsZero() || receipt.SnapshotFingerprint.Key == "" || receipt.SnapshotFingerprint.Version == "" {
		return regimeProjectionReceipt{}, errors.New("regime projection receipt is invalid")
	}
	if receipt.Version == regimeProjectionReceiptVersion && !validRegimeDecisionEventDisposition(receipt.DecisionEvent) {
		return regimeProjectionReceipt{}, errors.New("regime projection receipt decision event disposition is invalid")
	}
	if receipt.Version == regimeProjectionReceiptPrevious &&
		(receipt.DecisionEvent != regimeDecisionEventRecorded && receipt.DecisionEvent != regimeDecisionEventDisabled) {
		return regimeProjectionReceipt{}, errors.New("previous regime projection receipt decision event disposition is invalid")
	}
	if receipt.Version == regimeProjectionReceiptLegacy && receipt.DecisionEvent != "" {
		return regimeProjectionReceipt{}, errors.New("legacy regime projection receipt has a decision event disposition")
	}
	return receipt, nil
}

func (s *Server) reconcileRulesRegimeStageProjection(ctx context.Context, snapshot *rpc.RegimeSnapshotResult, plan regimeProjectionPlan) error {
	return s.projectRulesRegimeStageExact(ctx, snapshot, plan.publication, plan)
}

func (s *Server) projectRulesRegimeStageExact(ctx context.Context, snapshot *rpc.RegimeSnapshotResult, publication regimecore.SnapshotPublication, plan regimeProjectionPlan) error {
	if s == nil || s.coreStore == nil {
		return errors.New("rules regime stage SQLite authority is unavailable")
	}
	if snapshot == nil {
		return errors.New("rules regime stage snapshot is unavailable")
	}
	if !regimecore.ExactSnapshotPublication(publication, plan.publication) {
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
	if position == regimeProjectionCurrent {
		if !state.previousPresent {
			return fmt.Errorf("rules regime stage projection revision %d is missing its publication barrier predecessor", publication.Revision)
		}
		base := state.previousState()
		if plan.previous != nil && !regimecore.ExactSnapshotPublication(base.publication, *plan.previous) {
			return fmt.Errorf("rules regime stage projection predecessor diverges from receipted revision %d", plan.previous.Revision)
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
	if _, err := s.coreStore.CompareAndSwapStateDocument(ctx, corestore.StateDocumentCAS{
		ScopeKey: stateio.DaemonStateScope, Kind: stateKindRulesRegimeStage,
		ExpectedRevision: expectedRevision, JSON: raw,
	}); err != nil {
		return fmt.Errorf("write rules regime stage projection: %w", err)
	}
	return nil
}

func rulesRegimeProjectionPosition(state rulesRegimeStageState, exists bool, plan regimeProjectionPlan) (regimeProjectionPosition, error) {
	publication := plan.publication
	if exists && regimecore.HasAnySnapshotPublicationIdentity(state.publication) {
		switch {
		case regimecore.ExactSnapshotPublication(state.publication, publication):
			return regimeProjectionCurrent, nil
		case state.publication.Revision > publication.Revision:
			return 0, fmt.Errorf("rules regime stage projection revision %d is ahead of snapshot revision %d", state.publication.Revision, publication.Revision)
		case state.publication.Revision == publication.Revision:
			return 0, fmt.Errorf("rules regime stage projection diverges at snapshot revision %d", publication.Revision)
		case plan.previous != nil && regimecore.ExactSnapshotPublication(state.publication, *plan.previous):
			return regimeProjectionPrevious, nil
		case plan.previous != nil && state.publication.Revision == plan.previous.Revision:
			return 0, fmt.Errorf("rules regime stage projection diverges from receipted revision %d", plan.previous.Revision)
		default:
			return 0, fmt.Errorf("rules regime stage projection revision %d cannot safely advance to snapshot revision %d", state.publication.Revision, publication.Revision)
		}
	}
	if plan.validateOnly {
		return 0, fmt.Errorf("rules regime stage projection metadata is missing at receipted snapshot revision %d", publication.Revision)
	}
	if !plan.initial || plan.previous != nil {
		return 0, fmt.Errorf("legacy rules regime stage projection metadata cannot safely advance to snapshot revision %d", publication.Revision)
	}
	return regimeProjectionInitial, nil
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
	receipt, ok, err := s.loadRegimeProjectionReceipt(ctx)
	if err != nil {
		return fmt.Errorf("load rule-stage publication receipt: %w", err)
	}
	if !ok || receipt.Version != regimeProjectionReceiptVersion ||
		!regimecore.ExactSnapshotPublication(publicationFromRegimeProjectionReceipt(receipt), publication) {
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

func (s *Server) reconcileRegimeDecisionProjection(ctx context.Context, snapshot *rpc.RegimeSnapshotResult, plan regimeProjectionPlan) (string, error) {
	if s == nil || s.coreStore == nil || snapshot == nil {
		return "", errors.New("regime decision projection authority is unavailable")
	}
	if s.regime.regimeDecisions == nil {
		s.regime.regimeDecisions = &regimeDecisionJournal{core: s.coreStore}
	} else if s.regime.regimeDecisions.core == nil {
		s.regime.regimeDecisions.core = s.coreStore
	}
	publication := plan.publication
	events, err := loadAllCoreEvents(ctx, s.coreStore, coreEventRegimeDecision)
	if err != nil {
		return "", fmt.Errorf("load regime decisions for projection recovery: %w", err)
	}
	currentEvent, currentLine, currentOK, err := findRegimeDecisionProjectionEvent(events, publication.Revision)
	if err != nil {
		return "", err
	}
	if currentOK {
		if err := validateRegimeDecisionProjectionEvent(currentEvent, currentLine, snapshot, publication); err != nil {
			return "", err
		}
	}
	for _, event := range events {
		var line regimeDecisionLine
		if err := json.Unmarshal(event.PayloadJSON, &line); err != nil {
			return "", fmt.Errorf("decode regime decision for projection recovery: %w", err)
		}
		if line.SnapshotRevision > publication.Revision {
			return "", fmt.Errorf("regime decision projection revision %d is ahead of snapshot revision %d", line.SnapshotRevision, publication.Revision)
		}
	}

	marker, markerOK, markerDoc, err := s.loadRegimeDecisionProjectionState(ctx)
	if err != nil {
		return "", err
	}
	markerPosition, err := regimeDecisionProjectionPosition(marker, markerOK, plan)
	if err != nil {
		return "", err
	}
	if plan.previous != nil {
		if err := validatePriorRegimeDecisionDisposition(events, *plan.previous, plan.previousDecision); err != nil {
			return "", err
		}
	}

	disposition := ""
	if markerPosition == regimeProjectionCurrent {
		disposition = marker.DecisionEvent
	} else if currentOK {
		disposition = regimeDecisionEventRecorded
	} else if s.regimeJournalEnabled() {
		skip, err := regimeDecisionPublicationCanSkip(events, publication, plan)
		if err != nil {
			return "", err
		}
		if skip {
			disposition = regimeDecisionEventSkippedUnchanged
		} else {
			disposition = regimeDecisionEventRecorded
		}
	} else {
		disposition = regimeDecisionEventDisabled
	}
	if plan.validateOnly {
		want := plan.receipt.DecisionEvent
		if plan.legacyReceipt {
			want = regimeDecisionEventRecorded
		}
		if disposition != want {
			return "", fmt.Errorf("regime decision projection disposition %q does not match receipted disposition %q", disposition, want)
		}
		if markerPosition != regimeProjectionCurrent && !plan.legacyReceipt {
			return "", fmt.Errorf("regime decision projection marker is missing at receipted snapshot revision %d", publication.Revision)
		}
	}

	if markerPosition != regimeProjectionCurrent {
		if plan.validateOnly && !plan.legacyReceipt {
			return "", fmt.Errorf("regime decision projection marker cannot be repaired at receipted snapshot revision %d", publication.Revision)
		}
		if err := s.persistRegimeDecisionProjectionState(ctx, markerDoc, markerOK, publication, disposition); err != nil {
			return "", err
		}
	}

	switch disposition {
	case regimeDecisionEventRecorded:
		if !currentOK {
			if plan.validateOnly {
				return "", fmt.Errorf("regime decision event is missing at receipted snapshot revision %d", publication.Revision)
			}
			if err := s.regime.regimeDecisions.appendPublicationContext(ctx, publication.PublishedAt, snapshot, publication); err != nil {
				return "", fmt.Errorf("repair regime decision projection: %w", err)
			}
			currentLine = buildRegimeDecisionLine(publication.PublishedAt, snapshot, publication)
		}
		s.regime.regimeDecisions.mu.Lock()
		s.regime.regimeDecisions.lastFingerprint = currentLine.Fingerprint
		s.regime.regimeDecisions.lastWrite = currentLine.TS
		s.regime.regimeDecisions.mu.Unlock()
	case regimeDecisionEventDisabled:
		if currentOK {
			return "", fmt.Errorf("regime decision event exists at disabled snapshot revision %d", publication.Revision)
		}
	case regimeDecisionEventSkippedUnchanged:
		if currentOK {
			return "", fmt.Errorf("regime decision event exists at skipped snapshot revision %d", publication.Revision)
		}
		eligible, err := regimeDecisionSkipAnchorEligible(events, publication)
		if err != nil {
			return "", err
		}
		if !eligible {
			return "", fmt.Errorf("regime decision skip at snapshot revision %d has no current heartbeat anchor", publication.Revision)
		}
	default:
		return "", fmt.Errorf("regime decision projection disposition %q is invalid", disposition)
	}
	return disposition, nil
}

func findRegimeDecisionProjectionEvent(events []corestore.EventRecord, revision int64) (corestore.EventRecord, regimeDecisionLine, bool, error) {
	wantKey := fmt.Sprintf("%s:snapshot:%020d", coreEventRegimeDecision, revision)
	var found corestore.EventRecord
	var line regimeDecisionLine
	count := 0
	for _, event := range events {
		var candidate regimeDecisionLine
		if err := json.Unmarshal(event.PayloadJSON, &candidate); err != nil {
			return corestore.EventRecord{}, regimeDecisionLine{}, false, fmt.Errorf("decode regime decision projection event: %w", err)
		}
		if candidate.SnapshotRevision == revision || event.EventKey == wantKey {
			count++
			found, line = event, candidate
		}
	}
	if count > 1 {
		return corestore.EventRecord{}, regimeDecisionLine{}, false, fmt.Errorf("multiple regime decision events exist at snapshot revision %d", revision)
	}
	return found, line, count == 1, nil
}

func validateRegimeDecisionProjectionEvent(event corestore.EventRecord, line regimeDecisionLine, snapshot *rpc.RegimeSnapshotResult, publication regimecore.SnapshotPublication) error {
	wantKey := fmt.Sprintf("%s:snapshot:%020d", coreEventRegimeDecision, publication.Revision)
	if event.EventKey != wantKey || line.SnapshotRevision != publication.Revision {
		return fmt.Errorf("regime decision event key/revision mismatch at snapshot revision %d", publication.Revision)
	}
	if !event.OccurredAt.Equal(publication.PublishedAt) || !line.TS.Equal(publication.PublishedAt) ||
		!line.SnapshotPublishedAt.Equal(publication.PublishedAt) {
		return fmt.Errorf("regime decision projection publication time mismatch at snapshot revision %d", publication.Revision)
	}
	if line.SnapshotFingerprint != publication.Fingerprint || line.Fingerprint != publication.Fingerprint.Key {
		return fmt.Errorf("regime decision projection fingerprint mismatch at snapshot revision %d", publication.Revision)
	}
	if line.CurrencyPolicy != rpc.RegimeCurrencyPolicyVersion {
		// The line was rendered under a prior input-currency policy. Its key,
		// publication time and fingerprint above prove it belongs to this
		// publication; recomputing it under the current policy would produce
		// legitimately different content, so byte equality is only demanded
		// within one policy version. History partitions on the marker rather
		// than blocking the upgrade boot.
		return nil
	}
	if line.V > 0 && line.V != regimeDecisionLineVersion {
		// The event key, publication time, and typed fingerprint above bind an
		// immutable payload of another version to this exact snapshot, whether
		// an older build rendered it or a later one this build was started
		// after (a rollback). This renderer cannot reproduce its fields.
		// Current-version lines remain byte-exact below.
		return nil
	}
	if line.V != regimeDecisionLineVersion {
		return fmt.Errorf("regime decision payload version %d is not supported at snapshot revision %d", line.V, publication.Revision)
	}
	expected := buildRegimeDecisionLine(publication.PublishedAt, snapshot, publication)
	actualJSON, err := json.Marshal(line)
	if err != nil {
		return err
	}
	expectedJSON, err := json.Marshal(expected)
	if err != nil {
		return err
	}
	if !bytes.Equal(actualJSON, expectedJSON) {
		return fmt.Errorf("regime decision projection content mismatch at snapshot revision %d", publication.Revision)
	}
	return nil
}

// regimeDecisionPublicationCanSkip decides only new publications. A transition,
// first publication, or re-enabled journal always records. Equal fingerprints
// may skip only while an exact prior event remains inside the hourly heartbeat
// window; the durable marker then records that the missing revision event is
// intentional rather than a crash gap.
func regimeDecisionPublicationCanSkip(events []corestore.EventRecord, publication regimecore.SnapshotPublication, plan regimeProjectionPlan) (bool, error) {
	if plan.previous == nil || plan.previousDecision == regimeDecisionEventDisabled ||
		plan.previous.Fingerprint != publication.Fingerprint {
		return false, nil
	}
	if plan.previousDecision != regimeDecisionEventRecorded && plan.previousDecision != regimeDecisionEventSkippedUnchanged {
		return false, fmt.Errorf("regime decision projection cannot advance prior disposition %q", plan.previousDecision)
	}
	return regimeDecisionSkipAnchorEligible(events, publication)
}

// regimeDecisionSkipAnchorEligible validates the latest recorded authoritative
// event as the heartbeat anchor for a skipped revision. It intentionally does
// not accept a same-fingerprint event older than the heartbeat or a loose event
// tuple: restart recovery must distinguish an intentional skip from missing
// evidence using only durable state.
func regimeDecisionSkipAnchorEligible(events []corestore.EventRecord, publication regimecore.SnapshotPublication) (bool, error) {
	for _, event := range slices.Backward(events) {
		var line regimeDecisionLine
		if err := json.Unmarshal(event.PayloadJSON, &line); err != nil {
			return false, fmt.Errorf("decode regime decision heartbeat anchor: %w", err)
		}
		if line.SnapshotRevision <= 0 || line.SnapshotRevision >= publication.Revision {
			continue
		}
		wantKey := fmt.Sprintf("%s:snapshot:%020d", coreEventRegimeDecision, line.SnapshotRevision)
		if event.EventKey != wantKey || !event.OccurredAt.Equal(line.TS) ||
			!line.SnapshotPublishedAt.Equal(line.TS) || line.SnapshotFingerprint.Key == "" ||
			line.SnapshotFingerprint.Version == "" || line.Fingerprint != line.SnapshotFingerprint.Key {
			return false, fmt.Errorf("regime decision heartbeat anchor is not exact at snapshot revision %d", line.SnapshotRevision)
		}
		age := publication.PublishedAt.Sub(event.OccurredAt)
		if age < 0 {
			return false, fmt.Errorf("regime decision heartbeat anchor at snapshot revision %d is ahead of publication revision %d", line.SnapshotRevision, publication.Revision)
		}
		return line.SnapshotFingerprint == publication.Fingerprint && age < regimeDecisionHeartbeat, nil
	}
	return false, nil
}

func validatePriorRegimeDecisionDisposition(events []corestore.EventRecord, publication regimecore.SnapshotPublication, disposition string) error {
	event, line, ok, err := findRegimeDecisionProjectionEvent(events, publication.Revision)
	if err != nil {
		return err
	}
	switch disposition {
	case regimeDecisionEventRecorded:
		wantKey := fmt.Sprintf("%s:snapshot:%020d", coreEventRegimeDecision, publication.Revision)
		if !ok || event.EventKey != wantKey || line.SnapshotRevision != publication.Revision ||
			!event.OccurredAt.Equal(publication.PublishedAt) || !line.TS.Equal(publication.PublishedAt) ||
			!line.SnapshotPublishedAt.Equal(publication.PublishedAt) || line.SnapshotFingerprint != publication.Fingerprint ||
			line.Fingerprint != publication.Fingerprint.Key {
			return fmt.Errorf("receipted regime decision event is not exact at snapshot revision %d", publication.Revision)
		}
	case regimeDecisionEventDisabled:
		if ok {
			return fmt.Errorf("receipted disabled regime decision event exists at snapshot revision %d", publication.Revision)
		}
	case regimeDecisionEventSkippedUnchanged:
		if ok {
			return fmt.Errorf("receipted skipped regime decision event exists at snapshot revision %d", publication.Revision)
		}
		eligible, err := regimeDecisionSkipAnchorEligible(events, publication)
		if err != nil {
			return err
		}
		if !eligible {
			return fmt.Errorf("receipted regime decision skip at snapshot revision %d has no current heartbeat anchor", publication.Revision)
		}
	default:
		return fmt.Errorf("receipted regime decision disposition %q is invalid", disposition)
	}
	return nil
}

func (s *Server) loadRegimeDecisionProjectionState(ctx context.Context) (regimeDecisionProjectionState, bool, corestore.StateDocument, error) {
	doc, ok, err := s.coreStore.GetStateDocument(ctx, stateio.DaemonStateScope, regimeDecisionProjectionStateKind)
	if err != nil || !ok {
		return regimeDecisionProjectionState{}, ok, doc, err
	}
	decoder := json.NewDecoder(bytes.NewReader(doc.JSON))
	decoder.DisallowUnknownFields()
	var state regimeDecisionProjectionState
	if err := decoder.Decode(&state); err != nil {
		return regimeDecisionProjectionState{}, false, doc, fmt.Errorf("decode regime decision projection marker: %w", err)
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("trailing JSON")
		}
		return regimeDecisionProjectionState{}, false, doc, fmt.Errorf("decode regime decision projection marker: %w", err)
	}
	publication := regimeDecisionProjectionPublication(state)
	validVersion := state.Version == regimeDecisionProjectionStateVersion || state.Version == regimeDecisionProjectionStatePrevious
	validDisposition := validRegimeDecisionEventDisposition(state.DecisionEvent)
	if state.Version == regimeDecisionProjectionStatePrevious && state.DecisionEvent == regimeDecisionEventSkippedUnchanged {
		validDisposition = false
	}
	if !validVersion || regimecore.ValidateSnapshotPublication(publication) != nil || !validDisposition {
		return regimeDecisionProjectionState{}, false, doc, errors.New("decode regime decision projection marker: invalid state")
	}
	return state, true, doc, nil
}

func regimeDecisionProjectionPublication(state regimeDecisionProjectionState) regimecore.SnapshotPublication {
	return regimecore.SnapshotPublication{
		Revision: state.SnapshotRevision, PublishedAt: state.SnapshotPublishedAt.UTC(), Fingerprint: state.SnapshotFingerprint,
	}
}

func regimeDecisionProjectionPosition(state regimeDecisionProjectionState, exists bool, plan regimeProjectionPlan) (regimeProjectionPosition, error) {
	if !exists {
		if plan.validateOnly && !plan.legacyReceipt {
			return 0, fmt.Errorf("regime decision projection marker is missing at receipted snapshot revision %d", plan.publication.Revision)
		}
		if plan.previous != nil || plan.initial || plan.legacyReceipt {
			return regimeProjectionInitial, nil
		}
		return 0, fmt.Errorf("regime decision projection marker cannot safely advance to snapshot revision %d", plan.publication.Revision)
	}
	publication := regimeDecisionProjectionPublication(state)
	switch {
	case regimecore.ExactSnapshotPublication(publication, plan.publication):
		return regimeProjectionCurrent, nil
	case publication.Revision > plan.publication.Revision:
		return 0, fmt.Errorf("regime decision projection marker revision %d is ahead of snapshot revision %d", publication.Revision, plan.publication.Revision)
	case publication.Revision == plan.publication.Revision:
		return 0, fmt.Errorf("regime decision projection marker diverges at snapshot revision %d", plan.publication.Revision)
	case plan.previous != nil && regimecore.ExactSnapshotPublication(publication, *plan.previous):
		if state.DecisionEvent != plan.previousDecision {
			return 0, fmt.Errorf("regime decision projection marker disposition diverges from receipted revision %d", plan.previous.Revision)
		}
		return regimeProjectionPrevious, nil
	case plan.previous != nil && publication.Revision == plan.previous.Revision:
		return 0, fmt.Errorf("regime decision projection marker diverges from receipted revision %d", plan.previous.Revision)
	default:
		return 0, fmt.Errorf("regime decision projection marker revision %d cannot safely advance to snapshot revision %d", publication.Revision, plan.publication.Revision)
	}
}

func (s *Server) persistRegimeDecisionProjectionState(ctx context.Context, doc corestore.StateDocument, exists bool, publication regimecore.SnapshotPublication, disposition string) error {
	state := regimeDecisionProjectionState{
		Version: regimeDecisionProjectionStateVersion, SnapshotRevision: publication.Revision,
		SnapshotPublishedAt: publication.PublishedAt.UTC(), SnapshotFingerprint: publication.Fingerprint,
		DecisionEvent: disposition,
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("encode regime decision projection marker: %w", err)
	}
	expectedRevision := int64(0)
	if exists {
		expectedRevision = doc.Revision
	}
	if _, err := s.coreStore.CompareAndSwapStateDocument(ctx, corestore.StateDocumentCAS{
		ScopeKey: stateio.DaemonStateScope, Kind: regimeDecisionProjectionStateKind,
		ExpectedRevision: expectedRevision, JSON: raw,
	}); err != nil {
		return fmt.Errorf("persist regime decision projection marker: %w", err)
	}
	return nil
}
