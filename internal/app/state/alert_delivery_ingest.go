// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/osauer/canary/v4/internal/rpc"
)

func (s *Store) ObserveAlertSnapshot(snapshot rpc.AlertCandidateSnapshot) (AlertDeliveryView, error) {
	if err := rpc.ValidateAlertCandidateSnapshot(snapshot); err != nil {
		return AlertDeliveryView{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.initAlertDeliveryRuntime()
	if err := s.alertDeliveryQuarantineGuardLocked(); err != nil {
		return s.alertDeliveryViewLocked(nil, time.Now().UTC()), err
	}
	prior := s.data.AlertDelivery
	scopeChanged := prior != nil && prior.Generation > 0 && prior.Snapshot.AuthorityScope != snapshot.AuthorityScope
	allowBaselineRefresh := prior != nil && !alertDeliveryBaselineEstablished(prior, snapshot.AuthorityScope) &&
		alertSnapshotCanEstablishBaseline(snapshot) && prior.Snapshot.Coverage.State == rpc.AlertCoverageUnavailable
	if !scopeChanged && prior != nil && prior.Generation > 0 && snapshot.AsOf.Equal(prior.Snapshot.AsOf) && !allowBaselineRefresh {
		if !equalAlertCandidateSnapshot(prior.Snapshot, snapshot) {
			return AlertDeliveryView{}, fmt.Errorf("%w: snapshot %s conflicts with the persisted authority generation", ErrAlertDeliveryOldSnapshot, snapshot.AsOf.UTC().Format(time.RFC3339Nano))
		}
		return s.alertDeliveryViewLocked(prior, time.Now().UTC()), nil
	}
	next := cloneAlertDeliveryData(prior)
	if next == nil {
		next = newAlertDeliveryData()
	}
	migrateAlertSourceBaselines(next)
	if scopeChanged {
		if err := s.archiveAlertDeliveryAuthorityScopeLocked(next, snapshot); err != nil {
			if errors.Is(err, ErrAlertDeliveryOverflow) {
				return AlertDeliveryView{}, s.setAlertDeliveryOverflowLocked(prior, snapshot.AsOf)
			}
			return AlertDeliveryView{}, err
		}
		if err := rejectAlertSourceWatermarks(next, snapshot); err != nil {
			return AlertDeliveryView{}, err
		}
	} else {
		if err := rejectOldAlertSnapshot(next, snapshot); err != nil {
			return AlertDeliveryView{}, err
		}
	}
	if err := s.applyAlertSnapshotLocked(next, snapshot); err != nil {
		if errors.Is(err, ErrAlertDeliveryOverflow) {
			overflowBase := prior
			if overflowBase == nil {
				overflowBase = newAlertDeliveryData()
				overflowBase.Version = AlertDeliveryVersion
				overflowBase.Snapshot = unavailableAlertSnapshot(snapshot)
			}
			return AlertDeliveryView{}, s.setAlertDeliveryOverflowLocked(overflowBase, snapshot.AsOf)
		}
		if errors.Is(err, ErrAlertDeliveryInvalidTransition) {
			s.noteAlertObservationRejectedLocked(prior, snapshot.AsOf)
		}
		return AlertDeliveryView{}, err
	}
	// Only a snapshot carrying producer coverage can attest that intake works
	// again. The app answers its own refusals with an unavailable-coverage
	// snapshot, and letting that clear the mark would erase the evidence on the
	// very next poll.
	if snapshot.Coverage.State != rpc.AlertCoverageUnavailable {
		next.ObservationRejectedAt = time.Time{}
	}
	if alertSnapshotCanEstablishBaseline(snapshot) && !alertDeliveryBaselineEstablished(next, snapshot.AuthorityScope) {
		if next.Baselines == nil {
			next.Baselines = make(map[string]alertDeliveryBaseline)
		}
		if len(next.Baselines) >= s.alertDeliveryMaxItems {
			return AlertDeliveryView{}, s.setAlertDeliveryOverflowLocked(prior, snapshot.AsOf)
		}
		next.Baselines[snapshot.AuthorityScope] = alertDeliveryBaseline{
			EstablishedAt: snapshot.AsOf.UTC(), SnapshotAsOf: snapshot.AsOf.UTC(),
		}
	}
	if err := s.establishAlertSourceBaselines(next, snapshot); err != nil {
		return AlertDeliveryView{}, s.setAlertDeliveryOverflowLocked(prior, snapshot.AsOf)
	}
	s.recomputeAlertDeliveryHealthLocked(next, snapshot.AsOf)
	if prior != nil && prior.Generation > 0 && !scopeChanged && !allowBaselineRefresh &&
		!s.lastAlertDeliverySaveAt.IsZero() &&
		snapshot.AsOf.After(s.lastAlertDeliverySaveAt) &&
		snapshot.AsOf.Sub(s.lastAlertDeliverySaveAt) < alertDeliveryIdlePersistInterval &&
		alertDeliveryDataMateriallyEqual(prior, next, snapshot) {
		next.Generation = prior.Generation
		next.Snapshot = cloneAlertSnapshot(snapshot)
		next.Version = AlertDeliveryVersion
		s.data.AlertDelivery = next
		s.clearAlertDeliveryVolatileLocked()
		return s.alertDeliveryViewLocked(next, time.Now().UTC()), nil
	}
	if err := s.bumpAlertDeliveryGenerationLocked(next); err != nil {
		return AlertDeliveryView{}, err
	}
	next.Snapshot = cloneAlertSnapshot(snapshot)
	next.Version = AlertDeliveryVersion
	s.data.AlertDelivery = next
	if err := s.save(); err != nil {
		s.data.AlertDelivery = prior
		s.noteAlertDeliverySaveFailureLocked(snapshot.AsOf)
		return AlertDeliveryView{}, err
	}
	s.lastAlertDeliverySaveAt = snapshot.AsOf.UTC()
	s.clearAlertDeliveryVolatileLocked()
	return s.alertDeliveryViewLocked(next, time.Now().UTC()), nil
}

func alertDeliveryDataMateriallyEqual(prior, next *alertDeliveryData, incoming rpc.AlertCandidateSnapshot) bool {
	if prior == nil || next == nil {
		return false
	}
	normalize := func(src *alertDeliveryData, snap rpc.AlertCandidateSnapshot) []byte {
		cp := cloneAlertDeliveryData(src)
		cp.Generation = 0
		cp.SourceWatermarks = nil
		cp.SourceWatermarksByScope = nil
		cp.Health.UpdatedAt = time.Time{}
		cp.Snapshot = cloneAlertSnapshot(snap)
		cp.Snapshot.AsOf = time.Time{}
		cp.Snapshot.Coverage.AsOf = time.Time{}
		for i := range cp.Snapshot.Sources {
			cp.Snapshot.Sources[i].InputAsOf = time.Time{}
			cp.Snapshot.Sources[i].ObservedAt = time.Time{}
			cp.Snapshot.Sources[i].EvidenceAsOf = time.Time{}
			cp.Snapshot.Sources[i].FreshUntil = time.Time{}
		}
		for i := range cp.Snapshot.Candidates {
			cp.Snapshot.Candidates[i].ObservedAt = time.Time{}
		}
		for i := range cp.Episodes {
			cp.Episodes[i].LastSeenAt = time.Time{}
		}
		raw, err := json.Marshal(cp)
		if err != nil {
			return nil
		}
		return raw
	}
	a := normalize(prior, prior.Snapshot)
	b := normalize(next, incoming)
	return len(a) > 0 && bytes.Equal(a, b)
}

func unavailableAlertSnapshot(snapshot rpc.AlertCandidateSnapshot) rpc.AlertCandidateSnapshot {
	return rpc.AlertCandidateSnapshot{
		SchemaVersion:  rpc.AlertCandidateSnapshotVersion,
		AuthorityScope: snapshot.AuthorityScope,
		AsOf:           snapshot.AsOf,
		CurrentState:   rpc.AlertSnapshotUnknown,
		Coverage: rpc.AlertCoverage{
			State: rpc.AlertCoverageUnavailable, Freshness: rpc.AlertCoverageUnknown, AsOf: snapshot.AsOf,
			ExpectedSources: append([]rpc.AlertSource{}, snapshot.Coverage.ExpectedSources...),
			CoveredSources:  []rpc.AlertSource{},
		},
		Sources:    unavailableAlertSourceRows(snapshot.Coverage.ExpectedSources, "snapshot_unavailable"),
		Candidates: []rpc.AlertCandidate{},
	}
}

func (s *Store) archiveAlertDeliveryAuthorityScopeLocked(data *alertDeliveryData, snapshot rpc.AlertCandidateSnapshot) error {
	if data == nil {
		return nil
	}
	priorScope := data.Snapshot.AuthorityScope
	endedAt := snapshot.AsOf.UTC()
	if data.Snapshot.AsOf.After(endedAt) {
		endedAt = data.Snapshot.AsOf.UTC()
	}
	for i := range data.Episodes {
		episode := &data.Episodes[i]
		if episode.AuthorityScope != priorScope {
			continue
		}
		occurrence, _, ok := findAlertDeliveryOccurrence(data, priorScope, episode.CurrentOccurrenceKey)
		if !ok || !alertDeliveryOccurrenceActive(occurrence, episode) {
			continue
		}
		if len(data.PreviousContexts) >= s.alertDeliveryMaxItems {
			return ErrAlertDeliveryOverflow
		}
		if data.PreviousContextHighWater == ^uint64(0) {
			return ErrAlertDeliveryOverflow
		}
		data.PreviousContextHighWater++
		data.PreviousContexts = append(data.PreviousContexts, alertDeliveryPreviousContext{
			AuthorityScope: priorScope,
			ArchiveSeq:     data.PreviousContextHighWater,
			DisplayID:      alertPreviousContextDisplayID(priorScope, occurrence.DisplayID, endedAt, data.PreviousContextHighWater),
			PriorDisplayID: occurrence.DisplayID,
			Source:         occurrence.Source, Kind: occurrence.Kind, PresentationCode: occurrence.PresentationCode, State: occurrence.State,
			Severity:       occurrence.Severity,
			EvidenceHealth: occurrence.EvidenceHealth, Destination: occurrence.Destination,
			EvidenceAsOf: occurrence.EvidenceAsOf, StateChangedAt: occurrence.StateChangedAt,
			FirstSeenAt: occurrence.FirstSeenAt, LastSeenAt: occurrence.LastSeenAt,
			EndedAt: endedAt, EndReason: AlertDeliveryEndAuthorityScopeChanged,
			OriginalAttention: occurrence.AttentionSeq, Disposition: occurrence.Disposition,
		})
	}
	if data.SourceWatermarksByScope == nil {
		data.SourceWatermarksByScope = make(map[string]map[rpc.AlertSource]time.Time)
	}
	data.SourceWatermarksByScope[priorScope] = cloneAlertSourceWatermarks(data.SourceWatermarks)
	data.SourceWatermarks = cloneAlertSourceWatermarks(data.SourceWatermarksByScope[snapshot.AuthorityScope])
	if data.Health.State == AlertDeliveryHealthOverflow || data.Health.State == AlertDeliveryHealthUnavailable ||
		(data.Health.State == AlertDeliveryHealthDegraded && data.Health.Class == AlertDeliveryHealthClassInterrupted) {
		data.Health.LastAcceptedAt = time.Time{}
	} else {
		data.Health = AlertDeliveryHealth{}
	}
	return nil
}

func rejectOldAlertSnapshot(data *alertDeliveryData, snapshot rpc.AlertCandidateSnapshot) error {
	if data == nil {
		return nil
	}
	if data.Generation > 0 && snapshot.AsOf.Before(data.Snapshot.AsOf) {
		return fmt.Errorf("%w: snapshot %s precedes current view %s", ErrAlertDeliveryOldSnapshot, snapshot.AsOf.UTC().Format(time.RFC3339Nano), data.Snapshot.AsOf.UTC().Format(time.RFC3339Nano))
	}
	return rejectAlertSourceWatermarks(data, snapshot)
}

func rejectAlertSourceWatermarks(data *alertDeliveryData, snapshot rpc.AlertCandidateSnapshot) error {
	if data == nil {
		return nil
	}
	for _, candidate := range snapshot.Candidates {
		if watermark := data.SourceWatermarks[candidate.Source]; !watermark.IsZero() && candidate.ObservedAt.Before(watermark) {
			return fmt.Errorf("%w: source %s observed_at %s precedes %s", ErrAlertDeliveryOldSnapshot, candidate.Source, candidate.ObservedAt.UTC().Format(time.RFC3339Nano), watermark.UTC().Format(time.RFC3339Nano))
		}
	}
	for _, row := range snapshot.Sources {
		if !alertSourceCurrent(row, snapshot.AsOf) {
			continue
		}
		if watermark := data.SourceWatermarks[row.Source]; !watermark.IsZero() && snapshot.Coverage.AsOf.Before(watermark) {
			return fmt.Errorf("%w: source %s coverage %s precedes %s", ErrAlertDeliveryOldSnapshot, row.Source, snapshot.Coverage.AsOf.UTC().Format(time.RFC3339Nano), watermark.UTC().Format(time.RFC3339Nano))
		}
	}
	return nil
}

func equalAlertCandidateSnapshot(a, b rpc.AlertCandidateSnapshot) bool {
	if a.SchemaVersion != b.SchemaVersion || a.AuthorityScope != b.AuthorityScope || !a.AsOf.Equal(b.AsOf) || a.CurrentState != b.CurrentState ||
		a.Coverage.State != b.Coverage.State || a.Coverage.Freshness != b.Coverage.Freshness || !a.Coverage.AsOf.Equal(b.Coverage.AsOf) ||
		!slices.Equal(a.Coverage.ExpectedSources, b.Coverage.ExpectedSources) || !slices.Equal(a.Coverage.CoveredSources, b.Coverage.CoveredSources) ||
		!slices.EqualFunc(a.Sources, b.Sources, equalAlertSourceCoverage) ||
		len(a.Candidates) != len(b.Candidates) {
		return false
	}
	for i := range a.Candidates {
		left, right := a.Candidates[i], b.Candidates[i]
		if left.EpisodeKey != right.EpisodeKey || left.OccurrenceKey != right.OccurrenceKey || left.EvidenceFingerprint != right.EvidenceFingerprint ||
			left.Source != right.Source || left.Kind != right.Kind || left.PresentationCode != right.PresentationCode || left.State != right.State || left.Severity != right.Severity ||
			left.EvidenceHealth != right.EvidenceHealth || left.Destination != right.Destination ||
			!left.EvidenceAsOf.Equal(right.EvidenceAsOf) || !left.StateChangedAt.Equal(right.StateChangedAt) || !left.ObservedAt.Equal(right.ObservedAt) {
			return false
		}
	}
	return true
}

func equalAlertSourceCoverage(left, right rpc.AlertSourceCoverage) bool {
	return left.Source == right.Source && left.Status == right.Status && left.Reason == right.Reason &&
		left.EvidenceHealth == right.EvidenceHealth && left.Covered == right.Covered &&
		left.InputAsOf.Equal(right.InputAsOf) && left.ObservedAt.Equal(right.ObservedAt) &&
		left.EvidenceAsOf.Equal(right.EvidenceAsOf) && left.FreshUntil.Equal(right.FreshUntil)
}

func (s *Store) applyAlertSnapshotLocked(data *alertDeliveryData, snapshot rpc.AlertCandidateSnapshot) error {
	episodes := make(map[string]int, len(data.Episodes))
	occurrences := make(map[string]int, len(data.Occurrences))
	for i := range data.Episodes {
		episodes[alertDeliveryScopedKey(data.Episodes[i].AuthorityScope, data.Episodes[i].EpisodeKey)] = i
	}
	for i := range data.Occurrences {
		occurrences[alertDeliveryScopedKey(data.Occurrences[i].AuthorityScope, data.Occurrences[i].OccurrenceKey)] = i
	}

	seenEpisodes := make(map[string]struct{}, len(snapshot.Candidates))
	for _, candidate := range snapshot.Candidates {
		if candidate.State == rpc.AlertEpisodeRecovered && !alertCandidateSourceCurrent(snapshot, candidate, snapshot.AsOf) {
			return fmt.Errorf("%w: recovery source evidence is not current", ErrAlertDeliveryInvalidTransition)
		}
		episodeMapKey := alertDeliveryScopedKey(snapshot.AuthorityScope, candidate.EpisodeKey)
		occurrenceMapKey := alertDeliveryScopedKey(snapshot.AuthorityScope, candidate.OccurrenceKey)
		seenEpisodes[episodeMapKey] = struct{}{}
		episodeIndex, exists := episodes[episodeMapKey]
		if !exists {
			if candidate.State == rpc.AlertEpisodeRecovered {
				// The producer emits a recovery for exactly one registry
				// evaluation, and this ledger samples it once per poll: an
				// episode that opened and recovered between two samples is
				// first seen already recovered. A recovery is never
				// transport-due, so there is nothing to record or deliver.
				continue
			}
			if _, reused := occurrences[occurrenceMapKey]; reused {
				return fmt.Errorf("%w: occurrence key reused by another episode", ErrAlertDeliveryInvalidTransition)
			}
			occurrence, err := s.newAlertDeliveryOccurrenceLocked(data, snapshot.AuthorityScope, candidate)
			if err != nil {
				return err
			}
			data.Episodes = append(data.Episodes, alertDeliveryEpisode{
				AuthorityScope: snapshot.AuthorityScope,
				EpisodeKey:     candidate.EpisodeKey, Source: candidate.Source, Kind: candidate.Kind,
				CurrentOccurrenceKey: candidate.OccurrenceKey, State: candidate.State,
				FirstSeenAt: candidate.ObservedAt, LastSeenAt: candidate.ObservedAt,
			})
			data.Occurrences = append(data.Occurrences, occurrence)
			episodes[episodeMapKey] = len(data.Episodes) - 1
			occurrences[occurrenceMapKey] = len(data.Occurrences) - 1
			continue
		}

		episode := &data.Episodes[episodeIndex]
		if episode.AuthorityScope != snapshot.AuthorityScope || episode.Source != candidate.Source || episode.Kind != candidate.Kind {
			return fmt.Errorf("%w: episode source or kind changed", ErrAlertDeliveryInvalidTransition)
		}
		currentIndex, currentExists := occurrences[alertDeliveryScopedKey(snapshot.AuthorityScope, episode.CurrentOccurrenceKey)]
		if !currentExists {
			return fmt.Errorf("%w: episode current occurrence is missing", ErrInvalidPersistedState)
		}
		current := &data.Occurrences[currentIndex]

		if candidate.OccurrenceKey == episode.CurrentOccurrenceKey {
			if !current.EndedAt.IsZero() && candidate.State != rpc.AlertEpisodeRecovered {
				return fmt.Errorf("%w: ended occurrence was reused", ErrAlertDeliveryInvalidTransition)
			}
			if err := validateAlertCandidateAdvance(*current, candidate); err != nil {
				return err
			}
			s.applyAlertCandidate(current, candidate)
			if candidate.State == rpc.AlertEpisodeRecovered {
				current.EndedAt = candidate.StateChangedAt
				current.EndReason = AlertDeliveryEndRecovered
			}
			episode.State = candidate.State
			episode.LastSeenAt = candidate.ObservedAt
			continue
		}

		if _, reused := occurrences[occurrenceMapKey]; reused {
			return fmt.Errorf("%w: old occurrence replayed as current", ErrAlertDeliveryInvalidTransition)
		}
		if candidate.ObservedAt.Before(current.ObservedAt) || !candidate.StateChangedAt.After(current.StateChangedAt) {
			return fmt.Errorf("%w: new occurrence regressed lifecycle time", ErrAlertDeliveryInvalidTransition)
		}
		heldOpen := current.State != rpc.AlertEpisodeRecovered && current.EndedAt.IsZero()
		if candidate.State == rpc.AlertEpisodeRecovered {
			// A recovery under an occurrence key this ledger never saw open:
			// the producer opened and recovered it between two samples. Close
			// the occurrence still held open here and skip the unseen one;
			// a recovery is never transport-due.
			if heldOpen {
				endUnobservedAlertRecovery(current, candidate)
				episode.State = rpc.AlertEpisodeRecovered
				episode.LastSeenAt = candidate.ObservedAt
			}
			continue
		}
		switch {
		case !heldOpen:
			// A new daemon occurrence after exact recovery is a reopen.
		case candidate.State == rpc.AlertEpisodeEscalated:
			// Rotating the occurrence key while active is allowed only for a
			// producer-qualified escalation.
			current.EndedAt = candidate.StateChangedAt
			current.EndReason = AlertDeliveryEndSuperseded
		default:
			// The producer rotates an open occurrence's key only for an
			// escalation or for a reopen after recovery. Without escalation
			// this is a reopen whose recovery fell between two samples
			// (the producer emits a recovery for one evaluation only). Record
			// the unobserved recovery instead of refusing the snapshot: a
			// refusal here was permanent, because the producer keeps
			// presenting the reopened occurrence, and it blinded intake for
			// every source from then on.
			endUnobservedAlertRecovery(current, candidate)
		}
		occurrence, err := s.newAlertDeliveryOccurrenceLocked(data, snapshot.AuthorityScope, candidate)
		if err != nil {
			return err
		}
		data.Occurrences = append(data.Occurrences, occurrence)
		occurrences[occurrenceMapKey] = len(data.Occurrences) - 1
		episode.CurrentOccurrenceKey = candidate.OccurrenceKey
		episode.State = candidate.State
		episode.LastSeenAt = candidate.ObservedAt
	}

	authoritative := make(map[rpc.AlertSource]struct{})
	if snapshot.Coverage.State != rpc.AlertCoverageUnavailable {
		for _, row := range snapshot.Sources {
			if !alertSourceCurrent(row, snapshot.AsOf) {
				continue
			}
			authoritative[row.Source] = struct{}{}
			data.SourceWatermarks[row.Source] = snapshot.Coverage.AsOf
		}
	}
	// Absence resolves only the source slices this observation proves current.
	// Partial or stale coverage can never clear an unrelated active episode.
	for i := range data.Episodes {
		episode := &data.Episodes[i]
		if episode.AuthorityScope != snapshot.AuthorityScope {
			continue
		}
		if episode.State == rpc.AlertEpisodeRecovered {
			continue
		}
		if _, covered := authoritative[episode.Source]; !covered {
			continue
		}
		if _, present := seenEpisodes[alertDeliveryScopedKey(snapshot.AuthorityScope, episode.EpisodeKey)]; present {
			continue
		}
		occurrenceIndex, ok := occurrences[alertDeliveryScopedKey(snapshot.AuthorityScope, episode.CurrentOccurrenceKey)]
		if !ok {
			return fmt.Errorf("%w: omitted episode current occurrence is missing", ErrInvalidPersistedState)
		}
		occurrence := &data.Occurrences[occurrenceIndex]
		if !occurrence.EndedAt.IsZero() {
			// A previous-scope or qualified-escalation occurrence is historical
			// context. Current coverage cannot reinterpret its end as recovery.
			continue
		}
		occurrence.State = rpc.AlertEpisodeRecovered
		occurrence.EvidenceHealth = rpc.AlertEvidenceCurrent
		occurrence.EvidenceAsOf = snapshot.Coverage.AsOf
		occurrence.StateChangedAt = snapshot.AsOf
		occurrence.ObservedAt = snapshot.AsOf
		occurrence.LastSeenAt = snapshot.AsOf
		occurrence.EndedAt = snapshot.AsOf
		occurrence.EndReason = AlertDeliveryEndOmitted
		episode.State = rpc.AlertEpisodeRecovered
		episode.LastSeenAt = snapshot.AsOf
	}
	if data.SourceWatermarksByScope == nil {
		data.SourceWatermarksByScope = make(map[string]map[rpc.AlertSource]time.Time)
	}
	if _, exists := data.SourceWatermarksByScope[snapshot.AuthorityScope]; !exists && len(data.SourceWatermarksByScope) >= s.alertDeliveryMaxItems {
		return ErrAlertDeliveryOverflow
	}
	data.SourceWatermarksByScope[snapshot.AuthorityScope] = cloneAlertSourceWatermarks(data.SourceWatermarks)
	return nil
}

func (s *Store) newAlertDeliveryOccurrenceLocked(data *alertDeliveryData, authorityScope string, candidate rpc.AlertCandidate) (alertDeliveryOccurrence, error) {
	if s.alertDeliveryMaxItems <= 0 {
		s.alertDeliveryMaxItems = defaultAlertDeliveryMaxItems
	}
	if len(data.Occurrences) >= s.alertDeliveryMaxItems || len(data.Episodes) >= s.alertDeliveryMaxItems {
		return alertDeliveryOccurrence{}, ErrAlertDeliveryOverflow
	}
	if data.AttentionHighWaterSeq == ^uint64(0) {
		return alertDeliveryOccurrence{}, ErrAttentionSequenceExhausted
	}
	data.AttentionHighWaterSeq++
	disposition := s.newAlertDeliveryDispositionLocked(data, authorityScope, candidate)
	return alertDeliveryOccurrence{
		AuthorityScope: authorityScope,
		OccurrenceKey:  candidate.OccurrenceKey, EpisodeKey: candidate.EpisodeKey,
		EvidenceFingerprint: candidate.EvidenceFingerprint, DisplayID: alertDeliveryDisplayID(authorityScope, candidate.OccurrenceKey),
		Source: candidate.Source, Kind: candidate.Kind, PresentationCode: candidate.PresentationCode, State: candidate.State, Severity: candidate.Severity,
		EvidenceHealth: candidate.EvidenceHealth, Destination: candidate.Destination,
		EvidenceAsOf: candidate.EvidenceAsOf, StateChangedAt: candidate.StateChangedAt, ObservedAt: candidate.ObservedAt,
		FirstSeenAt: candidate.ObservedAt, LastSeenAt: candidate.ObservedAt, AttentionSeq: data.AttentionHighWaterSeq,
		Disposition: disposition,
	}, nil
}

func (s *Store) applyAlertCandidate(occurrence *alertDeliveryOccurrence, candidate rpc.AlertCandidate) {
	occurrence.EvidenceFingerprint = candidate.EvidenceFingerprint
	occurrence.State = candidate.State
	occurrence.Severity = candidate.Severity
	occurrence.PresentationCode = candidate.PresentationCode
	occurrence.EvidenceHealth = candidate.EvidenceHealth
	occurrence.Destination = candidate.Destination
	occurrence.EvidenceAsOf = candidate.EvidenceAsOf
	occurrence.StateChangedAt = candidate.StateChangedAt
	occurrence.ObservedAt = candidate.ObservedAt
	occurrence.LastSeenAt = candidate.ObservedAt
}

// endUnobservedAlertRecovery closes an occurrence this ledger still holds open
// after the producer proved it ended: next moved to another occurrence key
// without escalation, which the producer's registry does only after a
// recovery. The recovery itself was never sampled, so its clock is the
// latest it can have been, and the end reason says so.
func endUnobservedAlertRecovery(occurrence *alertDeliveryOccurrence, next rpc.AlertCandidate) {
	occurrence.State = rpc.AlertEpisodeRecovered
	occurrence.EvidenceHealth = rpc.AlertEvidenceCurrent
	occurrence.EvidenceAsOf = next.ObservedAt
	occurrence.StateChangedAt = next.StateChangedAt
	occurrence.ObservedAt = next.ObservedAt
	occurrence.LastSeenAt = next.ObservedAt
	occurrence.EndedAt = next.StateChangedAt
	occurrence.EndReason = AlertDeliveryEndUnobservedRecovery
}

func validateAlertCandidateAdvance(current alertDeliveryOccurrence, candidate rpc.AlertCandidate) error {
	if candidate.ObservedAt.Before(current.ObservedAt) || candidate.StateChangedAt.Before(current.StateChangedAt) {
		return fmt.Errorf("%w: occurrence timestamps regressed", ErrAlertDeliveryInvalidTransition)
	}
	// A cutover occurrence carries evidence times seeded from the retired
	// pre-baseline producer, which stamped evaluation time where the current
	// contract stamps the condition's own start. The two scales are not
	// comparable, so an earlier evidence time on a row that can never be
	// delivered reads as a re-statement rather than a replay. Observation and
	// lifecycle order still bind here, and every post-baseline occurrence keeps
	// the full rule.
	if candidate.EvidenceAsOf.Before(current.EvidenceAsOf) && current.Disposition != AlertDispositionCutoverExisting {
		return fmt.Errorf("%w: occurrence timestamps regressed", ErrAlertDeliveryInvalidTransition)
	}
	if candidate.State == current.State {
		if !candidate.StateChangedAt.Equal(current.StateChangedAt) {
			return fmt.Errorf("%w: unchanged state changed its transition time", ErrAlertDeliveryInvalidTransition)
		}
		return nil
	}
	if !candidate.StateChangedAt.After(current.StateChangedAt) {
		return fmt.Errorf("%w: lifecycle transition did not advance state_changed_at", ErrAlertDeliveryInvalidTransition)
	}
	allowed := (current.State == rpc.AlertEpisodeOpen && (candidate.State == rpc.AlertEpisodeEscalated || candidate.State == rpc.AlertEpisodeRecovered)) ||
		(current.State == rpc.AlertEpisodeEscalated && candidate.State == rpc.AlertEpisodeRecovered)
	if !allowed {
		return fmt.Errorf("%w: state transition %s to %s", ErrAlertDeliveryInvalidTransition, current.State, candidate.State)
	}
	return nil
}

func (s *Store) newAlertDeliveryDispositionLocked(data *alertDeliveryData, authorityScope string, candidate rpc.AlertCandidate) string {
	if !alertSourceBaselineEstablished(data, authorityScope, candidate.Source) {
		return AlertDispositionCutoverExisting
	}
	if candidate.State == rpc.AlertEpisodeRecovered || candidate.Severity == rpc.AlertSeverityObserve {
		return AlertDispositionObserveOnly
	}
	if alertModeAllowsSeverity(s.data.AlertSettings.Mode, candidate.Severity) {
		return AlertDispositionEligible
	}
	return AlertDispositionModeSuppressed
}

func alertDeliveryBaselineEstablished(data *alertDeliveryData, authorityScope string) bool {
	if data == nil || data.Baselines == nil {
		return false
	}
	baseline, ok := data.Baselines[authorityScope]
	return ok && !baseline.EstablishedAt.IsZero() && !baseline.SnapshotAsOf.IsZero()
}

func alertSnapshotCanEstablishBaseline(snapshot rpc.AlertCandidateSnapshot) bool {
	return snapshot.Coverage.State == rpc.AlertCoverageComplete && snapshot.Coverage.Freshness == rpc.AlertCoverageCurrent
}

func alertModeAllowsSeverity(mode string, severity rpc.AlertSeverity) bool {
	switch mode {
	case AlertModeActOnly:
		return severity == rpc.AlertSeverityAct || severity == rpc.AlertSeverityUrgent
	case AlertModeWatchAndAct:
		return severity == rpc.AlertSeverityWatch || severity == rpc.AlertSeverityAct || severity == rpc.AlertSeverityUrgent
	default:
		return false
	}
}

func alertCandidateSourceCurrent(snapshot rpc.AlertCandidateSnapshot, candidate rpc.AlertCandidate, now time.Time) bool {
	if candidate.EvidenceHealth != rpc.AlertEvidenceCurrent {
		return false
	}
	for _, row := range snapshot.Sources {
		if row.Source != candidate.Source {
			continue
		}
		return alertSourceCurrent(row, now)
	}
	return false
}

func alertDeliveryOccurrenceDispatchable(data *alertDeliveryData, occurrence *alertDeliveryOccurrence, candidate rpc.AlertCandidate, mode string, now time.Time) bool {
	if data == nil || occurrence == nil || occurrence.Disposition != AlertDispositionEligible ||
		(candidate.State != rpc.AlertEpisodeOpen && candidate.State != rpc.AlertEpisodeEscalated) ||
		!alertModeAllowsSeverity(mode, candidate.Severity) || !alertCandidateSourceCurrent(data.Snapshot, candidate, now) {
		return false
	}
	for _, current := range data.Snapshot.Candidates {
		if current.OccurrenceKey == candidate.OccurrenceKey && current.EpisodeKey == candidate.EpisodeKey &&
			current.EvidenceFingerprint == candidate.EvidenceFingerprint && current.State == candidate.State {
			return true
		}
	}
	return false
}

func alertCandidateFromOccurrence(occurrence *alertDeliveryOccurrence) rpc.AlertCandidate {
	return rpc.AlertCandidate{
		EpisodeKey: occurrence.EpisodeKey, OccurrenceKey: occurrence.OccurrenceKey,
		EvidenceFingerprint: occurrence.EvidenceFingerprint, Source: occurrence.Source, Kind: occurrence.Kind,
		PresentationCode: occurrence.PresentationCode, State: occurrence.State, Severity: occurrence.Severity,
		EvidenceHealth: occurrence.EvidenceHealth, Destination: occurrence.Destination,
		EvidenceAsOf: occurrence.EvidenceAsOf, StateChangedAt: occurrence.StateChangedAt, ObservedAt: occurrence.ObservedAt,
	}
}

// AlertDelivery returns one atomic generation of coverage, current state,
// source authority, redacted occurrence history, attention, and delivery
// totals. It contains no producer, target, attempt, or receipt identity.
