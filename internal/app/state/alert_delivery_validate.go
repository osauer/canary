// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package state

import (
	"fmt"
	"maps"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

func (s *Store) validateAlertDeliveryState() error {
	data := s.data.AlertDelivery
	if data == nil {
		return nil
	}
	s.initAlertDeliveryRuntime()
	if err := s.validateAlertLedgerHeader(data); err != nil {
		return err
	}
	if err := validateAlertLedgerEpisodes(data); err != nil {
		return err
	}
	index, err := validateAlertLedgerOccurrences(data)
	if err != nil {
		return err
	}
	if err := validateAlertLedgerPreviousContexts(data, index); err != nil {
		return err
	}
	if data.AttentionReadThroughSeq > data.AttentionHighWaterSeq || uint64(len(index.unreadSeqs)) != data.AttentionHighWaterSeq-data.AttentionReadThroughSeq {
		return fmt.Errorf("%w: invalid alert delivery attention cursor", ErrInvalidPersistedState)
	}
	for _, episode := range data.Episodes {
		occurrence, ok := index.byKey[alertDeliveryScopedKey(episode.AuthorityScope, episode.CurrentOccurrenceKey)]
		if !ok || occurrence.AuthorityScope != episode.AuthorityScope || occurrence.EpisodeKey != episode.EpisodeKey || occurrence.Source != episode.Source || occurrence.Kind != episode.Kind || occurrence.State != episode.State {
			return fmt.Errorf("%w: alert delivery episode current state mismatch", ErrInvalidPersistedState)
		}
	}
	latestByReceipt, err := validateAlertLedgerAttempts(data, index)
	if err != nil {
		return err
	}
	if err := validateAlertLedgerReceipts(data, index, latestByReceipt); err != nil {
		return err
	}
	for target, retiredAt := range data.RetiredTargets {
		if !validAlertHash(target) || retiredAt.IsZero() {
			return fmt.Errorf("%w: invalid alert delivery retired target", ErrInvalidPersistedState)
		}
	}
	if err := validateAlertSourceBaselines(data, s.alertDeliveryMaxItems); err != nil {
		return err
	}
	for scope, baseline := range data.Baselines {
		if err := rpc.ValidateAlertAuthorityScope(scope); err != nil || baseline.EstablishedAt.IsZero() || baseline.SnapshotAsOf.IsZero() || baseline.SnapshotAsOf.After(baseline.EstablishedAt) {
			return fmt.Errorf("%w: invalid alert delivery baseline", ErrInvalidPersistedState)
		}
	}
	return validateAlertLedgerWatermarks(data)
}

// validateAlertLedgerHeader checks the version, the retained snapshot, the
// presence of the required maps, the capacity bounds and the delivery health.
func (s *Store) validateAlertLedgerHeader(data *alertDeliveryData) error {
	if data.Version != AlertDeliveryVersion || data.Generation == 0 {
		return fmt.Errorf("%w: invalid alert delivery version or generation", ErrInvalidPersistedState)
	}
	if err := rpc.ValidateAlertCandidateSnapshot(data.Snapshot); err != nil {
		return fmt.Errorf("%w: invalid alert delivery snapshot: %v", ErrInvalidPersistedState, err)
	}
	// JSON written before retired_targets became non-omitempty can decode an
	// empty map as nil. Empty is unambiguous and safe to normalize.
	if data.SourceWatermarks == nil {
		data.SourceWatermarks = make(map[rpc.AlertSource]time.Time)
	}
	if data.SourceWatermarksByScope == nil {
		return fmt.Errorf("%w: missing scoped alert delivery watermarks", ErrInvalidPersistedState)
	}
	if data.RetiredTargets == nil {
		data.RetiredTargets = make(map[string]time.Time)
	}
	if data.Baselines == nil {
		return fmt.Errorf("%w: missing alert delivery baselines", ErrInvalidPersistedState)
	}
	if len(data.Episodes) > s.alertDeliveryMaxItems || len(data.Occurrences) > s.alertDeliveryMaxItems ||
		len(data.PreviousContexts) > s.alertDeliveryMaxItems || len(data.Attempts) > s.alertDeliveryMaxItems || len(data.Receipts) > s.alertDeliveryMaxItems || len(data.RetiredTargets) > s.alertDeliveryMaxItems || len(data.SourceWatermarksByScope) > s.alertDeliveryMaxItems || len(data.Baselines) > s.alertDeliveryMaxItems {
		return fmt.Errorf("%w: alert delivery evidence exceeds capacity", ErrInvalidPersistedState)
	}
	if !validAlertDeliveryHealth(data.Health) {
		return fmt.Errorf("%w: invalid alert delivery health", ErrInvalidPersistedState)
	}
	return nil
}

// validateAlertLedgerEpisodes checks that each episode is valid on its own and
// that its scoped key is unique.
func validateAlertLedgerEpisodes(data *alertDeliveryData) error {
	seen := make(map[string]struct{}, len(data.Episodes))
	for _, episode := range data.Episodes {
		key := alertDeliveryScopedKey(episode.AuthorityScope, episode.EpisodeKey)
		if err := rpc.ValidateAlertAuthorityScope(episode.AuthorityScope); err != nil {
			return fmt.Errorf("%w: invalid alert delivery episode scope", ErrInvalidPersistedState)
		}
		if _, duplicate := seen[key]; duplicate || episode.CurrentOccurrenceKey == "" || episode.FirstSeenAt.IsZero() || episode.LastSeenAt.IsZero() {
			return fmt.Errorf("%w: invalid alert delivery episode", ErrInvalidPersistedState)
		}
		seen[key] = struct{}{}
	}
	return nil
}

// alertLedgerIndex holds the validated occurrences the later sections of the
// ledger refer to.
type alertLedgerIndex struct {
	byKey      map[string]alertDeliveryOccurrence // by scope and occurrence key
	byDisplay  map[string]alertDeliveryOccurrence // by scope and display ID
	displays   map[string]struct{}                // every display ID in use
	unreadSeqs map[uint64]struct{}                // attention above the read cursor
}

// validateAlertLedgerOccurrences checks every occurrence on its own and
// against the others: keys and display IDs are unique, and so is each unread
// attention number, none of them above the high-water mark.
func validateAlertLedgerOccurrences(data *alertDeliveryData) (alertLedgerIndex, error) {
	index := alertLedgerIndex{
		byKey:      make(map[string]alertDeliveryOccurrence, len(data.Occurrences)),
		byDisplay:  make(map[string]alertDeliveryOccurrence, len(data.Occurrences)),
		displays:   map[string]struct{}{},
		unreadSeqs: make(map[uint64]struct{}),
	}
	for _, occurrence := range data.Occurrences {
		if err := validateAlertLedgerOccurrence(occurrence); err != nil {
			return index, err
		}
		key := alertDeliveryScopedKey(occurrence.AuthorityScope, occurrence.OccurrenceKey)
		if _, duplicate := index.byKey[key]; duplicate {
			return index, fmt.Errorf("%w: duplicate alert delivery occurrence", ErrInvalidPersistedState)
		}
		if _, duplicate := index.displays[occurrence.DisplayID]; duplicate {
			return index, fmt.Errorf("%w: duplicate alert delivery display id", ErrInvalidPersistedState)
		}
		if occurrence.AttentionSeq > data.AttentionHighWaterSeq {
			return index, fmt.Errorf("%w: alert delivery attention exceeds high-water", ErrInvalidPersistedState)
		}
		if occurrence.AttentionSeq > data.AttentionReadThroughSeq {
			if _, duplicate := index.unreadSeqs[occurrence.AttentionSeq]; duplicate {
				return index, fmt.Errorf("%w: duplicate alert delivery attention sequence", ErrInvalidPersistedState)
			}
			index.unreadSeqs[occurrence.AttentionSeq] = struct{}{}
		}
		index.byKey[key] = occurrence
		index.byDisplay[alertDeliveryScopedKey(occurrence.AuthorityScope, occurrence.DisplayID)] = occurrence
		index.displays[occurrence.DisplayID] = struct{}{}
	}
	return index, nil
}

// validateAlertLedgerOccurrence checks one occurrence alone: its candidate
// fields, its derived display ID, its observation interval and an end that
// agrees with its state.
func validateAlertLedgerOccurrence(occurrence alertDeliveryOccurrence) error {
	if err := rpc.ValidateAlertAuthorityScope(occurrence.AuthorityScope); err != nil {
		return fmt.Errorf("%w: invalid alert delivery occurrence scope", ErrInvalidPersistedState)
	}
	candidate := rpc.AlertCandidate{
		EpisodeKey: occurrence.EpisodeKey, OccurrenceKey: occurrence.OccurrenceKey,
		EvidenceFingerprint: occurrence.EvidenceFingerprint, Source: occurrence.Source, Kind: occurrence.Kind,
		PresentationCode: occurrence.PresentationCode, State: occurrence.State, Severity: occurrence.Severity,
		EvidenceHealth: occurrence.EvidenceHealth, Destination: occurrence.Destination,
		EvidenceAsOf: occurrence.EvidenceAsOf, StateChangedAt: occurrence.StateChangedAt, ObservedAt: occurrence.ObservedAt,
	}
	if err := rpc.ValidateAlertCandidate(candidate); err != nil {
		return fmt.Errorf("%w: invalid alert delivery occurrence: %v", ErrInvalidPersistedState, err)
	}
	expectedDisplayID := alertDeliveryDisplayID(occurrence.AuthorityScope, occurrence.OccurrenceKey)
	if occurrence.DisplayID != expectedDisplayID || occurrence.FirstSeenAt.IsZero() || occurrence.LastSeenAt.IsZero() || occurrence.AttentionSeq == 0 || !validAlertDisposition(occurrence.Disposition) {
		return fmt.Errorf("%w: invalid alert delivery occurrence metadata", ErrInvalidPersistedState)
	}
	if occurrence.FirstSeenAt.After(occurrence.LastSeenAt) || !occurrence.ObservedAt.Equal(occurrence.LastSeenAt) {
		return fmt.Errorf("%w: invalid alert delivery occurrence observation interval", ErrInvalidPersistedState)
	}
	if occurrence.EndedAt.IsZero() {
		if occurrence.EndReason != "" || occurrence.State == rpc.AlertEpisodeRecovered {
			return fmt.Errorf("%w: invalid alert delivery occurrence end state", ErrInvalidPersistedState)
		}
		return nil
	}
	if occurrence.EndedAt.Before(occurrence.StateChangedAt) {
		return fmt.Errorf("%w: invalid alert delivery occurrence end time", ErrInvalidPersistedState)
	}
	coherent := (occurrence.State == rpc.AlertEpisodeRecovered && (occurrence.EndReason == AlertDeliveryEndRecovered || occurrence.EndReason == AlertDeliveryEndOmitted || occurrence.EndReason == AlertDeliveryEndUnobservedRecovery)) ||
		(occurrence.State != rpc.AlertEpisodeRecovered && occurrence.EndReason == AlertDeliveryEndSuperseded)
	if !coherent {
		return fmt.Errorf("%w: invalid alert delivery occurrence end reason", ErrInvalidPersistedState)
	}
	return nil
}

// validateAlertLedgerPreviousContexts checks each archived context against the
// occurrence it was taken from and adds its display ID to the index. Every
// unread occurrence still open under another authority scope must have one.
func validateAlertLedgerPreviousContexts(data *alertDeliveryData, index alertLedgerIndex) error {
	archiveSeqs := make(map[uint64]struct{}, len(data.PreviousContexts))
	for _, previous := range data.PreviousContexts {
		if err := rpc.ValidateAlertAuthorityScope(previous.AuthorityScope); err != nil {
			return fmt.Errorf("%w: invalid previous alert context scope", ErrInvalidPersistedState)
		}
		origin, ok := index.byDisplay[alertDeliveryScopedKey(previous.AuthorityScope, previous.PriorDisplayID)]
		if !ok || origin.Source != previous.Source || origin.Kind != previous.Kind || !origin.FirstSeenAt.Equal(previous.FirstSeenAt) || origin.AttentionSeq != previous.OriginalAttention {
			return fmt.Errorf("%w: previous alert context origin mismatch", ErrInvalidPersistedState)
		}
		if previous.State == rpc.AlertEpisodeRecovered || previous.EndReason != AlertDeliveryEndAuthorityScopeChanged || previous.EndedAt.IsZero() ||
			previous.EndedAt.Before(previous.StateChangedAt) || previous.EndedAt.Before(previous.LastSeenAt) || previous.FirstSeenAt.After(previous.LastSeenAt) ||
			previous.ArchiveSeq == 0 || previous.ArchiveSeq > data.PreviousContextHighWater ||
			previous.DisplayID != alertPreviousContextDisplayID(previous.AuthorityScope, previous.PriorDisplayID, previous.EndedAt, previous.ArchiveSeq) || previous.OriginalAttention == 0 || previous.OriginalAttention > data.AttentionHighWaterSeq {
			return fmt.Errorf("%w: invalid previous alert context lifecycle", ErrInvalidPersistedState)
		}
		if _, duplicate := archiveSeqs[previous.ArchiveSeq]; duplicate {
			return fmt.Errorf("%w: duplicate previous alert context sequence", ErrInvalidPersistedState)
		}
		archiveSeqs[previous.ArchiveSeq] = struct{}{}
		candidate := rpc.AlertCandidate{
			EpisodeKey: origin.EpisodeKey, OccurrenceKey: origin.OccurrenceKey, EvidenceFingerprint: origin.EvidenceFingerprint,
			Source: previous.Source, Kind: previous.Kind, PresentationCode: previous.PresentationCode, State: previous.State, Severity: previous.Severity,
			EvidenceHealth: previous.EvidenceHealth, Destination: previous.Destination,
			EvidenceAsOf: previous.EvidenceAsOf, StateChangedAt: previous.StateChangedAt, ObservedAt: previous.LastSeenAt,
		}
		if err := rpc.ValidateAlertCandidate(candidate); err != nil {
			return fmt.Errorf("%w: invalid previous alert context projection: %v", ErrInvalidPersistedState, err)
		}
		if !validAlertDisposition(previous.Disposition) {
			return fmt.Errorf("%w: invalid previous alert context disposition", ErrInvalidPersistedState)
		}
		if _, duplicate := index.displays[previous.DisplayID]; duplicate {
			return fmt.Errorf("%w: duplicate previous alert context display id", ErrInvalidPersistedState)
		}
		index.displays[previous.DisplayID] = struct{}{}
	}
	for _, occurrence := range data.Occurrences {
		if occurrence.AuthorityScope == data.Snapshot.AuthorityScope || !occurrence.EndedAt.IsZero() || occurrence.AttentionSeq <= data.AttentionReadThroughSeq {
			continue
		}
		if _, ok := latestAlertDeliveryPreviousContext(data, occurrence.AuthorityScope, occurrence.DisplayID); !ok {
			return fmt.Errorf("%w: dormant alert occurrence lacks previous-context projection", ErrInvalidPersistedState)
		}
	}
	return nil
}

// validateAlertLedgerAttempts checks each delivery attempt and its place in
// the chain of attempts for the same receipt key: numbered from one without
// gaps, each a permitted successor of the one before, at most one accepted. It
// returns the latest attempt per receipt key.
func validateAlertLedgerAttempts(data *alertDeliveryData, index alertLedgerIndex) (map[string]alertDeliveryAttempt, error) {
	attemptIDs := map[string]struct{}{}
	accepted := map[string]struct{}{}
	latestByReceipt := map[string]alertDeliveryAttempt{}
	for _, attempt := range data.Attempts {
		if err := rpc.ValidateAlertAuthorityScope(attempt.AuthorityScope); err != nil {
			return nil, fmt.Errorf("%w: invalid alert delivery attempt scope", ErrInvalidPersistedState)
		}
		expectedReceiptKey := alertDeliveryReceiptKey(attempt.AuthorityScope, attempt.OccurrenceKey, attempt.TargetRef)
		if !validAlertAttemptID(attempt.ID) || !validAlertHash(attempt.TargetRef) || attempt.ReceiptKey != expectedReceiptKey || attempt.AttemptNumber < 1 || attempt.AttemptNumber > 4 || attempt.ReservedAt.IsZero() || !validAlertDeliveryAttemptClass(attempt.Class) {
			return nil, fmt.Errorf("%w: invalid alert delivery attempt", ErrInvalidPersistedState)
		}
		previous, hasPrevious := latestByReceipt[attempt.ReceiptKey]
		if attempt.AttemptNumber != previous.AttemptNumber+1 || attempt.ID != alertDeliveryAttemptID(attempt.ReceiptKey, attempt.AttemptNumber, attempt.ReservedAt) {
			return nil, fmt.Errorf("%w: invalid alert delivery attempt sequence or identity", ErrInvalidPersistedState)
		}
		if !validAlertDeliveryAttemptLifecycle(attempt) {
			return nil, fmt.Errorf("%w: invalid alert delivery attempt lifecycle", ErrInvalidPersistedState)
		}
		retiredAt := data.RetiredTargets[attempt.TargetRef]
		if !attempt.RetiredAt.IsZero() && (retiredAt.IsZero() || !attempt.RetiredAt.Equal(retiredAt)) {
			return nil, fmt.Errorf("%w: alert delivery attempt retirement mismatches target tombstone", ErrInvalidPersistedState)
		}
		if hasPrevious && !validAlertDeliveryAttemptTransition(previous, attempt, data.RetiredTargets) {
			return nil, fmt.Errorf("%w: invalid alert delivery attempt transition chain", ErrInvalidPersistedState)
		}
		if _, ok := index.byKey[alertDeliveryScopedKey(attempt.AuthorityScope, attempt.OccurrenceKey)]; !ok {
			return nil, fmt.Errorf("%w: alert delivery attempt occurrence missing", ErrInvalidPersistedState)
		}
		if _, duplicate := attemptIDs[attempt.ID]; duplicate {
			return nil, fmt.Errorf("%w: duplicate alert delivery attempt id", ErrInvalidPersistedState)
		}
		attemptIDs[attempt.ID] = struct{}{}
		latestByReceipt[attempt.ReceiptKey] = attempt
		if attempt.Class == AlertDeliveryAttemptAccepted {
			if attempt.CompletedAt.IsZero() {
				return nil, fmt.Errorf("%w: accepted alert delivery attempt is incomplete", ErrInvalidPersistedState)
			}
			if _, duplicate := accepted[attempt.ReceiptKey]; duplicate {
				return nil, fmt.Errorf("%w: duplicate accepted alert delivery attempt", ErrInvalidPersistedState)
			}
			accepted[attempt.ReceiptKey] = struct{}{}
		}
	}
	return latestByReceipt, nil
}

// validateAlertLedgerReceipts checks that each receipt matches the accepted
// attempt it records, and that every accepted attempt has its receipt.
func validateAlertLedgerReceipts(data *alertDeliveryData, index alertLedgerIndex, latestByReceipt map[string]alertDeliveryAttempt) error {
	receiptKeys := map[string]struct{}{}
	for _, receipt := range data.Receipts {
		if err := rpc.ValidateAlertAuthorityScope(receipt.AuthorityScope); err != nil {
			return fmt.Errorf("%w: invalid alert delivery receipt scope", ErrInvalidPersistedState)
		}
		expectedReceiptKey := alertDeliveryReceiptKey(receipt.AuthorityScope, receipt.OccurrenceKey, receipt.TargetRef)
		if !validAlertHash(receipt.TargetRef) || receipt.ReceiptKey != expectedReceiptKey || receipt.AcceptedAt.IsZero() {
			return fmt.Errorf("%w: invalid alert delivery receipt", ErrInvalidPersistedState)
		}
		if _, ok := index.byKey[alertDeliveryScopedKey(receipt.AuthorityScope, receipt.OccurrenceKey)]; !ok {
			return fmt.Errorf("%w: alert delivery receipt occurrence missing", ErrInvalidPersistedState)
		}
		if _, duplicate := receiptKeys[receipt.ReceiptKey]; duplicate {
			return fmt.Errorf("%w: duplicate alert delivery receipt", ErrInvalidPersistedState)
		}
		latest, ok := latestByReceipt[receipt.ReceiptKey]
		if !ok || latest.Class != AlertDeliveryAttemptAccepted || !latest.CompletedAt.Equal(receipt.AcceptedAt) {
			return fmt.Errorf("%w: alert delivery receipt lacks matching latest acceptance", ErrInvalidPersistedState)
		}
		retiredAt := data.RetiredTargets[receipt.TargetRef]
		if (!receipt.RetiredAt.IsZero() && (retiredAt.IsZero() || !receipt.RetiredAt.Equal(retiredAt))) || !receipt.RetiredAt.Equal(latest.RetiredAt) {
			return fmt.Errorf("%w: alert delivery receipt retirement mismatches latest acceptance", ErrInvalidPersistedState)
		}
		receiptKeys[receipt.ReceiptKey] = struct{}{}
	}
	for _, attempt := range data.Attempts {
		if _, ok := receiptKeys[attempt.ReceiptKey]; attempt.Class == AlertDeliveryAttemptAccepted && !ok {
			return fmt.Errorf("%w: accepted alert delivery attempt lacks receipt", ErrInvalidPersistedState)
		}
	}
	return nil
}

// validateAlertLedgerWatermarks checks every source watermark, and that the
// current ones are those of the snapshot's authority scope.
func validateAlertLedgerWatermarks(data *alertDeliveryData) error {
	for source, watermark := range data.SourceWatermarks {
		if !validAlertDeliverySource(source) || watermark.IsZero() {
			return fmt.Errorf("%w: invalid alert delivery source watermark", ErrInvalidPersistedState)
		}
	}
	for scope, watermarks := range data.SourceWatermarksByScope {
		if err := rpc.ValidateAlertAuthorityScope(scope); err != nil || watermarks == nil {
			return fmt.Errorf("%w: invalid scoped alert delivery watermarks", ErrInvalidPersistedState)
		}
		for source, watermark := range watermarks {
			if !validAlertDeliverySource(source) || watermark.IsZero() {
				return fmt.Errorf("%w: invalid scoped alert delivery source watermark", ErrInvalidPersistedState)
			}
		}
	}
	currentWatermarks, ok := data.SourceWatermarksByScope[data.Snapshot.AuthorityScope]
	if !ok || !maps.Equal(data.SourceWatermarks, currentWatermarks) {
		return fmt.Errorf("%w: current alert delivery watermarks mismatch authority scope", ErrInvalidPersistedState)
	}
	return nil
}

func validAlertDeliveryAttemptTransition(previous, current alertDeliveryAttempt, retiredTargets map[string]time.Time) bool {
	if (previous.Class == AlertDeliveryAttemptRetry || previous.Class == AlertDeliveryAttemptInterrupted) &&
		!previous.RetryAt.IsZero() && !current.ReservedAt.Before(previous.RetryAt) {
		return true
	}

	// Retirement closes all attempts for a target, including historical retry
	// evidence. The writer therefore clears RetryAt and rewrites retryable
	// predecessors after a successor may already have been reserved. Accept
	// that otherwise-terminal predecessor only when the exact target tombstone
	// stamps both records and proves the successor existed by retirement time.
	retiredAt := retiredTargets[previous.TargetRef]
	if retiredAt.IsZero() || !previous.RetiredAt.Equal(retiredAt) || !current.RetiredAt.Equal(retiredAt) ||
		previous.Disposition != AlertDeliveryCompletionRetired || !previous.RetryAt.IsZero() || current.ReservedAt.After(retiredAt) {
		return false
	}
	return previous.Class == AlertDeliveryAttemptRetired || previous.Class == AlertDeliveryAttemptInterrupted
}

// validAlertDeliveryAttemptLifecycle reports whether an attempt's timestamps
// and disposition are ones its class can have.
func validAlertDeliveryAttemptLifecycle(attempt alertDeliveryAttempt) bool {
	completed := !attempt.CompletedAt.IsZero()
	retrying := !attempt.RetryAt.IsZero()
	retired := !attempt.RetiredAt.IsZero()
	if completed && attempt.CompletedAt.Before(attempt.ReservedAt) {
		return false
	}

	switch attempt.Class {
	case AlertDeliveryAttemptReserved:
		return !completed && !retrying && !retired && attempt.Disposition == ""
	case AlertDeliveryAttemptConfirmed:
		return !completed && !retrying && ((!retired && attempt.Disposition == "") || (retired && attempt.Disposition == AlertDeliveryCompletionRetired))
	case AlertDeliveryAttemptAccepted, AlertDeliveryAttemptRejected:
		if !completed || retrying {
			return false
		}
		switch attempt.Disposition {
		case AlertDeliveryCompletionApplied, AlertDeliveryCompletionInactive:
			// A later target retirement stamps RetiredAt while preserving the
			// transport-time disposition, so retirement is optional here.
			return true
		case AlertDeliveryCompletionRetired:
			return retired
		default:
			return false
		}
	case AlertDeliveryAttemptRetry:
		return completed && validAlertDeliveryRetryOutcome(attempt)
	case AlertDeliveryAttemptInterrupted:
		return completed && validAlertDeliveryInterruptedOutcome(attempt)
	case AlertDeliveryAttemptRetired:
		return completed && !retrying && retired && attempt.Disposition == AlertDeliveryCompletionRetired
	case AlertDeliveryAttemptInactive:
		return completed && !retrying && attempt.Disposition == AlertDeliveryCompletionInactive
	case AlertDeliveryAttemptExhausted:
		return attempt.AttemptNumber == 4 && completed && !retrying && (attempt.Disposition == "" || attempt.Disposition == AlertDeliveryCompletionApplied)
	case AlertDeliveryAttemptModeSuppressed:
		return completed && !retrying && attempt.Disposition == ""
	default:
		return false
	}
}

// validAlertDeliveryRetryOutcome checks a completed retryable attempt: it is
// scheduled again unless its occurrence ended or its target retired.
func validAlertDeliveryRetryOutcome(attempt alertDeliveryAttempt) bool {
	retrying, retired := !attempt.RetryAt.IsZero(), !attempt.RetiredAt.IsZero()
	switch attempt.Disposition {
	case "", AlertDeliveryCompletionApplied:
		return !retired && alertDeliveryRetryOnSchedule(attempt)
	case AlertDeliveryCompletionInactive:
		return !retired && !retrying
	case AlertDeliveryCompletionRetired:
		return retired && !retrying
	default:
		return false
	}
}

// validAlertDeliveryInterruptedOutcome checks an attempt a restart cut short:
// it is scheduled again while attempts remain, unless its occurrence ended or
// its target retired.
func validAlertDeliveryInterruptedOutcome(attempt alertDeliveryAttempt) bool {
	retrying, retired := !attempt.RetryAt.IsZero(), !attempt.RetiredAt.IsZero()
	switch attempt.Disposition {
	case "":
		if retired {
			return false
		}
		if _, ok := alertDeliveryRetryDelay(attempt.AttemptNumber); ok {
			return alertDeliveryRetryOnSchedule(attempt)
		}
		return !retrying
	case AlertDeliveryCompletionInactive:
		return !retrying
	case AlertDeliveryCompletionRetired:
		return retired && !retrying
	default:
		return false
	}
}

// alertDeliveryRetryOnSchedule reports whether the attempt's retry time is its
// completion plus the delay for its number.
func alertDeliveryRetryOnSchedule(attempt alertDeliveryAttempt) bool {
	delay, ok := alertDeliveryRetryDelay(attempt.AttemptNumber)
	return ok && !attempt.RetryAt.IsZero() && attempt.RetryAt.Equal(attempt.CompletedAt.Add(delay))
}

func validAlertDeliveryAttemptClass(class string) bool {
	switch class {
	case AlertDeliveryAttemptReserved, AlertDeliveryAttemptConfirmed, AlertDeliveryAttemptAccepted, AlertDeliveryAttemptRetry,
		AlertDeliveryAttemptRejected, AlertDeliveryAttemptInterrupted, AlertDeliveryAttemptRetired,
		AlertDeliveryAttemptInactive, AlertDeliveryAttemptExhausted, AlertDeliveryAttemptModeSuppressed:
		return true
	default:
		return false
	}
}

func validAlertDeliverySource(source rpc.AlertSource) bool {
	switch source {
	case rpc.AlertSourceStress, rpc.AlertSourceRegime, rpc.AlertSourceRulebook, rpc.AlertSourceRiskPolicy,
		rpc.AlertSourceProtection, rpc.AlertSourceOrderIntegrity, rpc.AlertSourceReconciliation,
		rpc.AlertSourceGovernance, rpc.AlertSourceDataHealth, rpc.AlertSourceDelivery:
		return true
	default:
		return false
	}
}

func validAlertDisposition(disposition string) bool {
	switch disposition {
	case AlertDispositionEligible, AlertDispositionModeSuppressed, AlertDispositionObserveOnly, AlertDispositionCutoverExisting:
		return true
	default:
		return false
	}
}

func validAlertDeliveryHealth(health AlertDeliveryHealth) bool {
	if health.UpdatedAt.IsZero() {
		return false
	}
	switch health.State {
	case AlertDeliveryHealthHealthy:
		return health.Class == ""
	case AlertDeliveryHealthDegraded:
		switch health.Class {
		case AlertDeliveryHealthClassRetry, AlertDeliveryHealthClassRejected, AlertDeliveryHealthClassInterrupted, AlertDeliveryHealthClassObservation, AlertDeliveryAttemptExhausted:
			return true
		default:
			return false
		}
	case AlertDeliveryHealthUnavailable:
		return health.Class == AlertDeliveryHealthClassStateWrite || validAlertDeliveryPrerequisiteClass(health.Class)
	case AlertDeliveryHealthOverflow:
		return health.Class == AlertDeliveryHealthClassOverflow
	default:
		return false
	}
}

func validAlertDeliveryPrerequisiteClass(class string) bool {
	switch class {
	case AlertDeliveryHealthClassNoSubscription, AlertDeliveryHealthClassSigningKeys, AlertDeliveryHealthClassSender, AlertDeliveryHealthClassFuse:
		return true
	default:
		return false
	}
}

// AcceptedAlertPushesSince counts push-service-accepted deliveries since the
// given instant. It backs the runaway fuse: a guard against software
// malfunction, never an alarm-policy cap — distinct real events are always
// deliverable below the fuse rate.
func (s *Store) AcceptedAlertPushesSince(since time.Time) int {
	since = since.UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	data := s.data.AlertDelivery
	if data == nil {
		return 0
	}
	n := 0
	for _, receipt := range data.Receipts {
		if !receipt.AcceptedAt.IsZero() && !receipt.AcceptedAt.Before(since) {
			n++
		}
	}
	return n
}
