// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	projectionReceiptKind     = "regime_snapshot.projections.v1"
	ProjectionReceiptVersion  = 3
	projectionReceiptPrevious = 2
	projectionReceiptLegacy   = 1

	decisionProjectionStateKind     = "regime_snapshot.decision_projection.v1"
	decisionProjectionStateVersion  = 2
	decisionProjectionStatePrevious = 1
	DecisionEventRecorded           = "recorded"
	DecisionEventSkippedUnchanged   = "skipped_unchanged"
	decisionEventDisabled           = "disabled_by_setting"
)

var (
	_ = corestore.StoredAs[ProjectionReceipt](projectionReceiptKind)
	_ = corestore.StoredAs[decisionProjectionState](decisionProjectionStateKind)
)

// ProjectionReceipt is written only after streaks, the rule-stage
// latch, and the decision journal have all accepted one authoritative Regime
// publication. Its snapshot revision and SQLite commit timestamp form a stable
// recovery identity across restart; wall-clock snapshot as_of alone does not.
type ProjectionReceipt struct {
	Version             int             `json:"version"`
	SnapshotRevision    int64           `json:"snapshot_revision"`
	SnapshotPublishedAt time.Time       `json:"snapshot_published_at"`
	SnapshotFingerprint rpc.Fingerprint `json:"snapshot_fingerprint"`
	DecisionEvent       string          `json:"decision_event"`
}

// ProjectionPlan pins the one safe recovery relation. A projection may
// already match the current publication, or may advance exactly once from the
// prior receipted publication (missing/legacy metadata is accepted only for a
// first publication with no receipt). When the receipt already names current,
// validateOnly forbids every content or metadata repair but two: a streak's
// last value, and an outage floor the stored rule stage lacks.
type ProjectionPlan struct {
	Publication      SnapshotPublication
	receipt          ProjectionReceipt
	receiptOK        bool
	ValidateOnly     bool
	Initial          bool
	legacyReceipt    bool
	Previous         *SnapshotPublication
	previousDecision string
}

type decisionProjectionState struct {
	Version             int             `json:"version"`
	SnapshotRevision    int64           `json:"snapshot_revision"`
	SnapshotPublishedAt time.Time       `json:"snapshot_published_at"`
	SnapshotFingerprint rpc.Fingerprint `json:"snapshot_fingerprint"`
	DecisionEvent       string          `json:"decision_event"`
}

// StreakPlan is the part of the plan the streaks move by.
func (p ProjectionPlan) StreakPlan() StreakProjectionPlan {
	return StreakProjectionPlan{
		Publication:  p.Publication,
		ValidateOnly: p.ValidateOnly,
		Initial:      p.Initial,
		Previous:     p.Previous,
	}
}

// StoredProjections is what daemon.db held of the projections when they were
// read. A publication is judged on it within its own commit, during which the
// store cannot be read; the revisions make a commit on anything newer fail.
type StoredProjections struct {
	receipt         ProjectionReceipt
	receiptRevision int64 // zero without a receipt
	marker          decisionProjectionState
	markerRevision  int64 // zero without a marker
	events          []corestore.EventRecord
}

// ReadProjections reads the receipt, the decision marker and all recorded
// decisions. Every publication reads all decisions again; no shorter read
// proves that none is ahead or doubled.
func ReadProjections(ctx context.Context, core *corestore.Store) (StoredProjections, error) {
	var stored StoredProjections
	var err error
	if stored.receipt, stored.receiptRevision, err = loadProjectionReceipt(ctx, core); err != nil {
		return StoredProjections{}, err
	}
	if stored.marker, stored.markerRevision, err = loadDecisionProjectionState(ctx, core); err != nil {
		return StoredProjections{}, err
	}
	if stored.events, err = stateio.LoadAllEvents(ctx, core, DecisionEventType); err != nil {
		return StoredProjections{}, fmt.Errorf("load regime decisions for projection recovery: %w", err)
	}
	return stored, nil
}

// Plan says how far the projections of a publication may move, or refuses a
// gap no safe recovery covers.
func (stored StoredProjections) Plan(publication SnapshotPublication) (ProjectionPlan, error) {
	publication.PublishedAt = publication.PublishedAt.UTC()
	if err := ValidateSnapshotPublication(publication); err != nil {
		return ProjectionPlan{}, err
	}
	plan := ProjectionPlan{Publication: publication, Initial: publication.Revision == 1}
	receipt := stored.receipt
	if stored.receiptRevision == 0 {
		if publication.Revision != 1 {
			return ProjectionPlan{}, fmt.Errorf("regime projection receipt is missing for snapshot revision %d", publication.Revision)
		}
		return plan, nil
	}
	plan.receipt, plan.receiptOK = receipt, true
	if receipt.Version == projectionReceiptLegacy {
		if receipt.SnapshotRevision != 1 {
			return ProjectionPlan{}, fmt.Errorf("legacy regime projection receipt revision %d cannot be repaired", receipt.SnapshotRevision)
		}
		plan.legacyReceipt = true
	}
	if receipt.SnapshotRevision > publication.Revision {
		return ProjectionPlan{}, fmt.Errorf("regime projection receipt revision %d is ahead of snapshot revision %d", receipt.SnapshotRevision, publication.Revision)
	}
	if ExactSnapshotPublication(PublicationOfReceipt(receipt), publication) {
		plan.ValidateOnly = true
		return plan, nil
	}
	if receipt.SnapshotRevision == publication.Revision {
		return ProjectionPlan{}, fmt.Errorf("regime projection receipt revision %d cannot safely recover divergent snapshot publication", receipt.SnapshotRevision)
	}
	if receipt.SnapshotRevision != publication.Revision-1 {
		return ProjectionPlan{}, fmt.Errorf("regime projection receipt revision %d cannot safely recover snapshot revision %d", receipt.SnapshotRevision, publication.Revision)
	}
	previous := PublicationOfReceipt(receipt)
	plan.Previous = &previous
	plan.previousDecision = receipt.DecisionEvent
	if plan.legacyReceipt {
		plan.previousDecision = DecisionEventRecorded
	}
	return plan, nil
}

// LoadProjectionReceipt returns the last publication every projection has
// accepted, and false when there is none.
func LoadProjectionReceipt(ctx context.Context, core *corestore.Store) (ProjectionReceipt, bool, error) {
	receipt, revision, err := loadProjectionReceipt(ctx, core)
	return receipt, revision > 0, err
}

func loadProjectionReceipt(ctx context.Context, core *corestore.Store) (ProjectionReceipt, int64, error) {
	if core == nil {
		return ProjectionReceipt{}, 0, errors.New("regime projection SQLite authority is unavailable")
	}
	doc, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, projectionReceiptKind)
	if err != nil || !ok {
		return ProjectionReceipt{}, 0, err
	}
	receipt, err := decodeProjectionReceipt(doc.JSON)
	if err != nil {
		return ProjectionReceipt{}, 0, fmt.Errorf("decode regime projection receipt: %w", err)
	}
	return receipt, doc.Revision, nil
}

// ProjectReceipt adds to commit that every projection has accepted the
// publication. It never moves the receipt back or replaces another one of the
// same revision.
func (stored StoredProjections) ProjectReceipt(publication SnapshotPublication, disposition string, commit *corestore.StateCommit) error {
	if err := ValidateSnapshotPublication(publication); err != nil {
		return err
	}
	if !validDecisionEventDisposition(disposition) {
		return fmt.Errorf("regime projection decision event disposition %q is invalid", disposition)
	}
	if stored.receiptRevision > 0 {
		current := stored.receipt
		if ExactSnapshotPublication(PublicationOfReceipt(current), publication) {
			if current.Version == ProjectionReceiptVersion && current.DecisionEvent == disposition {
				return nil
			}
			if current.Version == ProjectionReceiptVersion && current.DecisionEvent != disposition {
				return fmt.Errorf("regime projection receipt decision disposition mismatch at snapshot revision %d", publication.Revision)
			}
		}
		if current.SnapshotRevision > publication.Revision {
			return fmt.Errorf("refuse to move regime projection receipt backwards from revision %d to %d", current.SnapshotRevision, publication.Revision)
		}
		if current.SnapshotRevision == publication.Revision &&
			!ExactSnapshotPublication(PublicationOfReceipt(current), publication) {
			return fmt.Errorf("refuse to replace divergent regime projection receipt at revision %d", publication.Revision)
		}
	}
	raw, err := json.Marshal(ProjectionReceipt{
		Version: ProjectionReceiptVersion, SnapshotRevision: publication.Revision,
		SnapshotPublishedAt: publication.PublishedAt.UTC(), SnapshotFingerprint: publication.Fingerprint,
		DecisionEvent: disposition,
	})
	if err != nil {
		return fmt.Errorf("encode regime projection receipt: %w", err)
	}
	commit.Documents = append(commit.Documents, corestore.StateDocumentCAS{
		ScopeKey: stateio.DaemonStateScope, Kind: projectionReceiptKind, ExpectedRevision: stored.receiptRevision, JSON: raw,
	})
	return nil
}

// PublicationOfReceipt is the publication a receipt names.
func PublicationOfReceipt(receipt ProjectionReceipt) SnapshotPublication {
	return SnapshotPublication{
		Revision: receipt.SnapshotRevision, PublishedAt: receipt.SnapshotPublishedAt.UTC(), Fingerprint: receipt.SnapshotFingerprint,
	}
}

func validDecisionEventDisposition(disposition string) bool {
	return disposition == DecisionEventRecorded || disposition == DecisionEventSkippedUnchanged ||
		disposition == decisionEventDisabled
}

func decodeProjectionReceipt(raw []byte) (ProjectionReceipt, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var receipt ProjectionReceipt
	if err := decoder.Decode(&receipt); err != nil {
		return ProjectionReceipt{}, err
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return ProjectionReceipt{}, errors.New("regime projection receipt has trailing JSON")
		}
		return ProjectionReceipt{}, err
	}
	if receipt.Version != ProjectionReceiptVersion && receipt.Version != projectionReceiptPrevious &&
		receipt.Version != projectionReceiptLegacy {
		return ProjectionReceipt{}, errors.New("regime projection receipt version is invalid")
	}
	if receipt.SnapshotRevision <= 0 || receipt.SnapshotPublishedAt.IsZero() || receipt.SnapshotFingerprint.Key == "" || receipt.SnapshotFingerprint.Version == "" {
		return ProjectionReceipt{}, errors.New("regime projection receipt is invalid")
	}
	if receipt.Version == ProjectionReceiptVersion && !validDecisionEventDisposition(receipt.DecisionEvent) {
		return ProjectionReceipt{}, errors.New("regime projection receipt decision event disposition is invalid")
	}
	if receipt.Version == projectionReceiptPrevious &&
		(receipt.DecisionEvent != DecisionEventRecorded && receipt.DecisionEvent != decisionEventDisabled) {
		return ProjectionReceipt{}, errors.New("previous regime projection receipt decision event disposition is invalid")
	}
	if receipt.Version == projectionReceiptLegacy && receipt.DecisionEvent != "" {
		return ProjectionReceipt{}, errors.New("legacy regime projection receipt has a decision event disposition")
	}
	return receipt, nil
}

// ProjectDecision adds the decision of the plan's publication to commit and
// returns what became of it: the event is recorded, skipped as unchanged or
// disabled by the setting.
func (stored StoredProjections) ProjectDecision(snapshot *rpc.RegimeSnapshotResult, plan ProjectionPlan, journalEnabled bool, commit *corestore.StateCommit) (string, error) {
	publication, events, marker := plan.Publication, stored.events, stored.marker
	currentEvent, currentLine, currentOK, err := findDecisionProjectionEvent(events, publication.Revision)
	if err != nil {
		return "", err
	}
	if currentOK {
		if err := validateDecisionProjectionEvent(currentEvent, currentLine, snapshot, publication); err != nil {
			return "", err
		}
	}
	for _, event := range events {
		var line DecisionLine
		if err := json.Unmarshal(event.PayloadJSON, &line); err != nil {
			return "", fmt.Errorf("decode regime decision for projection recovery: %w", err)
		}
		if line.SnapshotRevision > publication.Revision {
			return "", fmt.Errorf("regime decision projection revision %d is ahead of snapshot revision %d", line.SnapshotRevision, publication.Revision)
		}
	}

	markerPosition, err := decisionProjectionPosition(marker, stored.markerRevision > 0, plan)
	if err != nil {
		return "", err
	}
	if plan.Previous != nil {
		if err := validatePriorDecisionDisposition(events, *plan.Previous, plan.previousDecision); err != nil {
			return "", err
		}
	}

	disposition := ""
	if markerPosition == ProjectionCurrent {
		disposition = marker.DecisionEvent
	} else if currentOK {
		disposition = DecisionEventRecorded
	} else if journalEnabled {
		skip, err := decisionPublicationCanSkip(events, publication, plan)
		if err != nil {
			return "", err
		}
		if skip {
			disposition = DecisionEventSkippedUnchanged
		} else {
			disposition = DecisionEventRecorded
		}
	} else {
		disposition = decisionEventDisabled
	}
	if plan.ValidateOnly {
		want := plan.receipt.DecisionEvent
		if plan.legacyReceipt {
			want = DecisionEventRecorded
		}
		if disposition != want {
			return "", fmt.Errorf("regime decision projection disposition %q does not match receipted disposition %q", disposition, want)
		}
		if markerPosition != ProjectionCurrent && !plan.legacyReceipt {
			return "", fmt.Errorf("regime decision projection marker is missing at receipted snapshot revision %d", publication.Revision)
		}
	}

	if markerPosition != ProjectionCurrent {
		if plan.ValidateOnly && !plan.legacyReceipt {
			return "", fmt.Errorf("regime decision projection marker cannot be repaired at receipted snapshot revision %d", publication.Revision)
		}
		update, err := decisionProjectionDocument(stored.markerRevision, publication, disposition)
		if err != nil {
			return "", err
		}
		commit.Documents = append(commit.Documents, update)
	}

	switch disposition {
	case DecisionEventRecorded:
		if !currentOK {
			if plan.ValidateOnly {
				return "", fmt.Errorf("regime decision event is missing at receipted snapshot revision %d", publication.Revision)
			}
			event, err := decisionEvent(snapshot, publication)
			if err != nil {
				return "", fmt.Errorf("project regime decision: %w", err)
			}
			commit.Events = append(commit.Events, event)
		}
	case decisionEventDisabled:
		if currentOK {
			return "", fmt.Errorf("regime decision event exists at disabled snapshot revision %d", publication.Revision)
		}
	case DecisionEventSkippedUnchanged:
		if currentOK {
			return "", fmt.Errorf("regime decision event exists at skipped snapshot revision %d", publication.Revision)
		}
		eligible, err := decisionSkipAnchorEligible(events, publication)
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

func findDecisionProjectionEvent(events []corestore.EventRecord, revision int64) (corestore.EventRecord, DecisionLine, bool, error) {
	wantKey := fmt.Sprintf("%s:snapshot:%020d", DecisionEventType, revision)
	var found corestore.EventRecord
	var line DecisionLine
	count := 0
	for _, event := range events {
		var candidate DecisionLine
		if err := json.Unmarshal(event.PayloadJSON, &candidate); err != nil {
			return corestore.EventRecord{}, DecisionLine{}, false, fmt.Errorf("decode regime decision projection event: %w", err)
		}
		if candidate.SnapshotRevision == revision || event.EventKey == wantKey {
			count++
			found, line = event, candidate
		}
	}
	if count > 1 {
		return corestore.EventRecord{}, DecisionLine{}, false, fmt.Errorf("multiple regime decision events exist at snapshot revision %d", revision)
	}
	return found, line, count == 1, nil
}

func validateDecisionProjectionEvent(event corestore.EventRecord, line DecisionLine, snapshot *rpc.RegimeSnapshotResult, publication SnapshotPublication) error {
	wantKey := fmt.Sprintf("%s:snapshot:%020d", DecisionEventType, publication.Revision)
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
	if line.V > 0 && line.V != decisionLineVersion {
		// The event key, publication time, and typed fingerprint above bind an
		// immutable payload of another version to this exact snapshot, whether
		// an older build rendered it or a later one this build was started
		// after (a rollback). This renderer cannot reproduce its fields.
		// Current-version lines remain byte-exact below.
		return nil
	}
	if line.V != decisionLineVersion {
		return fmt.Errorf("regime decision payload version %d is not supported at snapshot revision %d", line.V, publication.Revision)
	}
	expected := BuildDecisionLine(publication.PublishedAt, snapshot, publication)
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

// decisionPublicationCanSkip decides only new publications. A transition,
// first publication, or re-enabled journal always records. Equal fingerprints
// may skip only while an exact prior event remains inside the hourly heartbeat
// window; the durable marker then records that the missing revision event is
// intentional rather than a crash gap.
func decisionPublicationCanSkip(events []corestore.EventRecord, publication SnapshotPublication, plan ProjectionPlan) (bool, error) {
	if plan.Previous == nil || plan.previousDecision == decisionEventDisabled ||
		plan.Previous.Fingerprint != publication.Fingerprint {
		return false, nil
	}
	if plan.previousDecision != DecisionEventRecorded && plan.previousDecision != DecisionEventSkippedUnchanged {
		return false, fmt.Errorf("regime decision projection cannot advance prior disposition %q", plan.previousDecision)
	}
	return decisionSkipAnchorEligible(events, publication)
}

// decisionSkipAnchorEligible validates the latest recorded authoritative
// event as the heartbeat anchor for a skipped revision. It intentionally does
// not accept a same-fingerprint event older than the heartbeat or a loose event
// tuple: restart recovery must distinguish an intentional skip from missing
// evidence using only durable state.
func decisionSkipAnchorEligible(events []corestore.EventRecord, publication SnapshotPublication) (bool, error) {
	for _, event := range slices.Backward(events) {
		var line DecisionLine
		if err := json.Unmarshal(event.PayloadJSON, &line); err != nil {
			return false, fmt.Errorf("decode regime decision heartbeat anchor: %w", err)
		}
		if line.SnapshotRevision <= 0 || line.SnapshotRevision >= publication.Revision {
			continue
		}
		wantKey := fmt.Sprintf("%s:snapshot:%020d", DecisionEventType, line.SnapshotRevision)
		if event.EventKey != wantKey || !event.OccurredAt.Equal(line.TS) ||
			!line.SnapshotPublishedAt.Equal(line.TS) || line.SnapshotFingerprint.Key == "" ||
			line.SnapshotFingerprint.Version == "" || line.Fingerprint != line.SnapshotFingerprint.Key {
			return false, fmt.Errorf("regime decision heartbeat anchor is not exact at snapshot revision %d", line.SnapshotRevision)
		}
		age := publication.PublishedAt.Sub(event.OccurredAt)
		if age < 0 {
			return false, fmt.Errorf("regime decision heartbeat anchor at snapshot revision %d is ahead of publication revision %d", line.SnapshotRevision, publication.Revision)
		}
		return line.SnapshotFingerprint == publication.Fingerprint && age < decisionHeartbeat, nil
	}
	return false, nil
}

func validatePriorDecisionDisposition(events []corestore.EventRecord, publication SnapshotPublication, disposition string) error {
	event, line, ok, err := findDecisionProjectionEvent(events, publication.Revision)
	if err != nil {
		return err
	}
	switch disposition {
	case DecisionEventRecorded:
		wantKey := fmt.Sprintf("%s:snapshot:%020d", DecisionEventType, publication.Revision)
		if !ok || event.EventKey != wantKey || line.SnapshotRevision != publication.Revision ||
			!event.OccurredAt.Equal(publication.PublishedAt) || !line.TS.Equal(publication.PublishedAt) ||
			!line.SnapshotPublishedAt.Equal(publication.PublishedAt) || line.SnapshotFingerprint != publication.Fingerprint ||
			line.Fingerprint != publication.Fingerprint.Key {
			return fmt.Errorf("receipted regime decision event is not exact at snapshot revision %d", publication.Revision)
		}
	case decisionEventDisabled:
		if ok {
			return fmt.Errorf("receipted disabled regime decision event exists at snapshot revision %d", publication.Revision)
		}
	case DecisionEventSkippedUnchanged:
		if ok {
			return fmt.Errorf("receipted skipped regime decision event exists at snapshot revision %d", publication.Revision)
		}
		eligible, err := decisionSkipAnchorEligible(events, publication)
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

func loadDecisionProjectionState(ctx context.Context, core *corestore.Store) (decisionProjectionState, int64, error) {
	doc, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, decisionProjectionStateKind)
	if err != nil || !ok {
		return decisionProjectionState{}, 0, err
	}
	decoder := json.NewDecoder(bytes.NewReader(doc.JSON))
	decoder.DisallowUnknownFields()
	var state decisionProjectionState
	if err := decoder.Decode(&state); err != nil {
		return decisionProjectionState{}, 0, fmt.Errorf("decode regime decision projection marker: %w", err)
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("trailing JSON")
		}
		return decisionProjectionState{}, 0, fmt.Errorf("decode regime decision projection marker: %w", err)
	}
	publication := decisionProjectionPublication(state)
	validVersion := state.Version == decisionProjectionStateVersion || state.Version == decisionProjectionStatePrevious
	validDisposition := validDecisionEventDisposition(state.DecisionEvent)
	if state.Version == decisionProjectionStatePrevious && state.DecisionEvent == DecisionEventSkippedUnchanged {
		validDisposition = false
	}
	if !validVersion || ValidateSnapshotPublication(publication) != nil || !validDisposition {
		return decisionProjectionState{}, 0, errors.New("decode regime decision projection marker: invalid state")
	}
	return state, doc.Revision, nil
}

func decisionProjectionPublication(state decisionProjectionState) SnapshotPublication {
	return SnapshotPublication{
		Revision: state.SnapshotRevision, PublishedAt: state.SnapshotPublishedAt.UTC(), Fingerprint: state.SnapshotFingerprint,
	}
}

func decisionProjectionPosition(state decisionProjectionState, exists bool, plan ProjectionPlan) (ProjectionPosition, error) {
	if !exists {
		if plan.ValidateOnly && !plan.legacyReceipt {
			return 0, fmt.Errorf("regime decision projection marker is missing at receipted snapshot revision %d", plan.Publication.Revision)
		}
		if plan.Previous != nil || plan.Initial || plan.legacyReceipt {
			return ProjectionInitial, nil
		}
		return 0, fmt.Errorf("regime decision projection marker cannot safely advance to snapshot revision %d", plan.Publication.Revision)
	}
	publication := decisionProjectionPublication(state)
	switch {
	case ExactSnapshotPublication(publication, plan.Publication):
		return ProjectionCurrent, nil
	case publication.Revision > plan.Publication.Revision:
		return 0, fmt.Errorf("regime decision projection marker revision %d is ahead of snapshot revision %d", publication.Revision, plan.Publication.Revision)
	case publication.Revision == plan.Publication.Revision:
		return 0, fmt.Errorf("regime decision projection marker diverges at snapshot revision %d", plan.Publication.Revision)
	case plan.Previous != nil && ExactSnapshotPublication(publication, *plan.Previous):
		if state.DecisionEvent != plan.previousDecision {
			return 0, fmt.Errorf("regime decision projection marker disposition diverges from receipted revision %d", plan.Previous.Revision)
		}
		return ProjectionPrevious, nil
	case plan.Previous != nil && publication.Revision == plan.Previous.Revision:
		return 0, fmt.Errorf("regime decision projection marker diverges from receipted revision %d", plan.Previous.Revision)
	default:
		return 0, fmt.Errorf("regime decision projection marker revision %d cannot safely advance to snapshot revision %d", publication.Revision, plan.Publication.Revision)
	}
}

func decisionProjectionDocument(expectedRevision int64, publication SnapshotPublication, disposition string) (corestore.StateDocumentCAS, error) {
	raw, err := json.Marshal(decisionProjectionState{
		Version: decisionProjectionStateVersion, SnapshotRevision: publication.Revision,
		SnapshotPublishedAt: publication.PublishedAt.UTC(), SnapshotFingerprint: publication.Fingerprint,
		DecisionEvent: disposition,
	})
	if err != nil {
		return corestore.StateDocumentCAS{}, fmt.Errorf("encode regime decision projection marker: %w", err)
	}
	return corestore.StateDocumentCAS{
		ScopeKey: stateio.DaemonStateScope, Kind: decisionProjectionStateKind, ExpectedRevision: expectedRevision, JSON: raw,
	}, nil
}
