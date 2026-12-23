// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package state

import (
	"cmp"
	"errors"
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

func (s *Store) AlertDelivery(now time.Time) AlertDeliveryView {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.alertDeliveryViewLocked(s.data.AlertDelivery, now.UTC())
}

func (s *Store) alertDeliveryViewLocked(data *alertDeliveryData, now time.Time) AlertDeliveryView {
	view := alertDeliveryViewLocked(data, now)
	if s.alertDeliveryVolatile != nil {
		view.DeliveryHealth = *s.alertDeliveryVolatile
		if s.alertDeliveryVolatileGeneration > view.Generation {
			view.Generation = s.alertDeliveryVolatileGeneration
		}
	}
	return view
}

// AlertDeliveriesDue reconstructs active transport-eligible work from durable
// state, including after restart without a fresh daemon snapshot. Per-target
// receipt/retry dedupe remains authoritative in BeginAlertDelivery.
func (s *Store) AlertDeliveriesDue(now time.Time) []AlertDeliveryDueWork {
	now = now.UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.alertDeliveryQuarantinedLocked() {
		return nil
	}
	data := s.data.AlertDelivery
	if data == nil || s.alertDeliveryVolatile != nil || data.Health.State == AlertDeliveryHealthOverflow ||
		(data.Health.State == AlertDeliveryHealthUnavailable && !validAlertDeliveryPrerequisiteClass(data.Health.Class)) {
		return nil
	}
	out := make([]AlertDeliveryDueWork, 0)
	for i := range data.Occurrences {
		occurrence := &data.Occurrences[i]
		_, episode, ok := findAlertDeliveryOccurrence(data, occurrence.AuthorityScope, occurrence.OccurrenceKey)
		if !ok || !alertDeliveryOccurrenceCurrent(data, occurrence, episode) {
			continue
		}
		candidate := alertCandidateFromOccurrence(occurrence)
		if rpc.ValidateAlertCandidate(candidate) != nil || !alertDeliveryOccurrenceDispatchable(data, occurrence, candidate, s.data.AlertSettings.Mode, now) {
			continue
		}
		out = append(out, AlertDeliveryDueWork{OccurrenceKey: occurrence.OccurrenceKey, Candidate: candidate, DisplayID: occurrence.DisplayID})
	}
	slices.SortFunc(out, func(a, b AlertDeliveryDueWork) int { return cmp.Compare(a.DisplayID, b.DisplayID) })
	return out
}

// SetAlertDeliveryPrerequisiteHealth persists the current dispatcher's
// allowlisted prerequisite posture. An empty class clears only a prior
// prerequisite outage and recomputes health from durable attempts; it cannot
// clear overflow, a state-write failure, or interrupted transport evidence.
func (s *Store) SetAlertDeliveryPrerequisiteHealth(class string, now time.Time) error {
	if class != "" && !validAlertDeliveryPrerequisiteClass(class) {
		return errors.New("invalid alert delivery prerequisite health class")
	}
	now = now.UTC()
	if now.IsZero() {
		return errors.New("alert delivery prerequisite health time required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.alertDeliveryQuarantineGuardLocked(); err != nil {
		return err
	}
	prior := s.data.AlertDelivery
	if prior == nil {
		return nil
	}
	if s.alertDeliveryVolatile != nil {
		return ErrAlertDeliveryUnavailable
	}
	if prior.Health.State == AlertDeliveryHealthOverflow ||
		(prior.Health.State == AlertDeliveryHealthUnavailable && prior.Health.Class == AlertDeliveryHealthClassStateWrite) {
		return ErrAlertDeliveryUnavailable
	}
	if class == "" && !validAlertDeliveryPrerequisiteClass(prior.Health.Class) {
		return nil
	}
	if class != "" && prior.Health.State == AlertDeliveryHealthUnavailable && prior.Health.Class == class {
		return nil
	}

	next := cloneAlertDeliveryData(prior)
	if class == "" {
		next.Health = AlertDeliveryHealth{}
		s.recomputeAlertDeliveryHealthLocked(next, now)
	} else {
		next.Health = AlertDeliveryHealth{
			State: AlertDeliveryHealthUnavailable, Class: class, UpdatedAt: now,
			LastAcceptedAt: prior.Health.LastAcceptedAt,
		}
	}
	if err := s.bumpAlertDeliveryGenerationLocked(next); err != nil {
		return err
	}
	s.data.AlertDelivery = next
	if err := s.save(); err != nil {
		s.data.AlertDelivery = prior
		s.noteAlertDeliverySaveFailureLocked(now)
		return err
	}
	s.clearAlertDeliveryVolatileLocked()
	return nil
}

func alertDeliveryViewLocked(data *alertDeliveryData, now time.Time) AlertDeliveryView {
	view := AlertDeliveryView{Occurrences: []AlertDeliveryOccurrenceView{}, Attention: AlertDeliveryAttention{UnreadRefs: []AlertDeliveryAttentionRef{}}}
	if data == nil {
		return view
	}
	view.Initialized = true
	view.Version = data.Version
	view.Generation = data.Generation
	view.AsOf = data.Snapshot.AsOf
	view.CurrentState = data.Snapshot.CurrentState
	view.Coverage = cloneAlertCoverage(data.Snapshot.Coverage)
	view.Sources = cloneAlertSourceCoverageRows(data.Snapshot.Sources)
	view.AuthorityScope = data.Snapshot.AuthorityScope
	view.SourceWatermarks = cloneAlertSourceWatermarks(data.SourceWatermarks)
	for _, occurrence := range data.Occurrences {
		if occurrence.AuthorityScope != data.Snapshot.AuthorityScope && occurrence.EndedAt.IsZero() {
			// Active occurrences in another account/mode remain privately live so
			// the daemon can resume them on re-entry. Their immutable boundary
			// projection below is the only public representation while dormant.
			continue
		}
		view.Occurrences = append(view.Occurrences, AlertDeliveryOccurrenceView{
			DisplayID: occurrence.DisplayID, Source: occurrence.Source, Kind: occurrence.Kind, PresentationCode: occurrence.PresentationCode, State: occurrence.State,
			Severity:       occurrence.Severity,
			EvidenceHealth: occurrence.EvidenceHealth, Destination: occurrence.Destination,
			EvidenceAsOf: occurrence.EvidenceAsOf, StateChangedAt: occurrence.StateChangedAt,
			FirstSeenAt: occurrence.FirstSeenAt, LastSeenAt: occurrence.LastSeenAt,
			EndedAt: occurrence.EndedAt, EndReason: occurrence.EndReason,
			AttentionSeq: occurrence.AttentionSeq, Disposition: occurrence.Disposition,
		})
	}
	for _, previous := range data.PreviousContexts {
		view.Occurrences = append(view.Occurrences, AlertDeliveryOccurrenceView{
			DisplayID: previous.DisplayID, Source: previous.Source, Kind: previous.Kind, PresentationCode: previous.PresentationCode, State: previous.State,
			Severity:       previous.Severity,
			EvidenceHealth: previous.EvidenceHealth, Destination: previous.Destination,
			EvidenceAsOf: previous.EvidenceAsOf, StateChangedAt: previous.StateChangedAt,
			FirstSeenAt: previous.FirstSeenAt, LastSeenAt: previous.LastSeenAt,
			EndedAt: previous.EndedAt, EndReason: previous.EndReason,
			AttentionSeq: previous.OriginalAttention, Disposition: previous.Disposition,
		})
	}
	view.Attention = alertDeliveryAttentionLocked(data)
	view.AttemptTotals = alertDeliveryAttemptTotals(data, now)
	view.DeliveryHealth = data.Health
	ageAlertDeliveryEvidence(&view, now)
	return view
}

func ageAlertDeliveryEvidence(view *AlertDeliveryView, now time.Time) {
	if view == nil {
		return
	}
	expiredSources := make(map[rpc.AlertSource]struct{})
	for i := range view.Sources {
		row := &view.Sources[i]
		if !row.Covered || row.EvidenceHealth != rpc.AlertEvidenceCurrent || row.FreshUntil.IsZero() || !now.After(row.FreshUntil) {
			continue
		}
		row.Status = "stale"
		row.Reason = "freshness_expired"
		row.EvidenceHealth = rpc.AlertEvidenceStale
		expiredSources[row.Source] = struct{}{}
	}
	if len(expiredSources) == 0 {
		return
	}
	for i := range view.Occurrences {
		if _, expired := expiredSources[view.Occurrences[i].Source]; expired && view.Occurrences[i].EvidenceHealth == rpc.AlertEvidenceCurrent {
			view.Occurrences[i].EvidenceHealth = rpc.AlertEvidenceStale
		}
	}
	view.Coverage.Freshness = rpc.AlertCoverageStale
	if view.CurrentState == rpc.AlertSnapshotClear {
		view.CurrentState = rpc.AlertSnapshotUnknown
	}
}

func alertDeliveryAttentionLocked(data *alertDeliveryData) AlertDeliveryAttention {
	if data == nil {
		return AlertDeliveryAttention{UnreadRefs: []AlertDeliveryAttentionRef{}}
	}
	type entry struct {
		seq uint64
		ref AlertDeliveryAttentionRef
	}
	entries := make([]entry, 0)
	for _, occurrence := range data.Occurrences {
		if occurrence.AttentionSeq > data.AttentionReadThroughSeq && occurrence.AttentionSeq <= data.AttentionHighWaterSeq {
			displayID := occurrence.DisplayID
			if occurrence.AuthorityScope != data.Snapshot.AuthorityScope && occurrence.EndedAt.IsZero() {
				if previous, ok := latestAlertDeliveryPreviousContext(data, occurrence.AuthorityScope, occurrence.DisplayID); ok {
					displayID = previous.DisplayID
				} else {
					// Corrupt states are rejected at open. Keep this defensive path
					// from emitting an unread reference to a hidden public row.
					continue
				}
			}
			entries = append(entries, entry{seq: occurrence.AttentionSeq, ref: AlertDeliveryAttentionRef{DisplayID: displayID, Source: occurrence.Source, Kind: occurrence.Kind}})
		}
	}
	slices.SortFunc(entries, func(a, b entry) int { return cmp.Compare(a.seq, b.seq) })
	refs := make([]AlertDeliveryAttentionRef, len(entries))
	for i := range entries {
		refs[i] = entries[i].ref
	}
	return AlertDeliveryAttention{UnreadCount: len(refs), HighWaterSeq: data.AttentionHighWaterSeq, ReadThroughSeq: data.AttentionReadThroughSeq, UnreadRefs: refs}
}

func latestAlertDeliveryPreviousContext(data *alertDeliveryData, authorityScope, priorDisplayID string) (alertDeliveryPreviousContext, bool) {
	if data == nil {
		return alertDeliveryPreviousContext{}, false
	}
	for _, previous := range slices.Backward(data.PreviousContexts) {
		if previous.AuthorityScope == authorityScope && previous.PriorDisplayID == priorDisplayID {
			return previous, true
		}
	}
	return alertDeliveryPreviousContext{}, false
}

// MarkAlertDeliveryAttentionRead durably advances the source-neutral inbox
// cursor only across a complete contiguous set of retained references. It is
// evidence of rendered app state, not human attention or physical delivery.
func (s *Store) MarkAlertDeliveryAttentionRead(throughSeq uint64) (AlertDeliveryAttention, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.alertDeliveryQuarantineGuardLocked(); err != nil {
		return AlertDeliveryAttention{UnreadRefs: []AlertDeliveryAttentionRef{}}, err
	}
	data := s.data.AlertDelivery
	if data == nil {
		if throughSeq == 0 {
			return AlertDeliveryAttention{UnreadRefs: []AlertDeliveryAttentionRef{}}, nil
		}
		return AlertDeliveryAttention{UnreadRefs: []AlertDeliveryAttentionRef{}}, ErrAlertDeliveryAttentionRead
	}
	if throughSeq < data.AttentionReadThroughSeq || throughSeq > data.AttentionHighWaterSeq || !alertDeliveryAttentionCompleteThrough(data, throughSeq) {
		return alertDeliveryAttentionLocked(data), ErrAlertDeliveryAttentionRead
	}
	if throughSeq == data.AttentionReadThroughSeq {
		return alertDeliveryAttentionLocked(data), nil
	}
	prior := s.data.AlertDelivery
	next := cloneAlertDeliveryData(prior)
	next.AttentionReadThroughSeq = throughSeq
	if err := s.bumpAlertDeliveryGenerationLocked(next); err != nil {
		return alertDeliveryAttentionLocked(prior), err
	}
	s.data.AlertDelivery = next
	if err := s.save(); err != nil {
		s.data.AlertDelivery = prior
		s.noteAlertDeliverySaveFailureLocked(time.Now().UTC())
		return alertDeliveryAttentionLocked(prior), err
	}
	s.clearAlertDeliveryVolatileLocked()
	return alertDeliveryAttentionLocked(next), nil
}

func alertDeliveryAttentionCompleteThrough(data *alertDeliveryData, throughSeq uint64) bool {
	seen := make(map[uint64]struct{})
	for _, occurrence := range data.Occurrences {
		seq := occurrence.AttentionSeq
		if seq <= data.AttentionReadThroughSeq || seq > throughSeq {
			continue
		}
		if _, duplicate := seen[seq]; duplicate {
			return false
		}
		seen[seq] = struct{}{}
	}
	return uint64(len(seen)) == throughSeq-data.AttentionReadThroughSeq
}

// AlertDeliveryTargetRef hides device/subscription identities before they
// enter delivery state. A retired subscription must receive a new target ref.
