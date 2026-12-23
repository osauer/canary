// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package state

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/rpc"
)

func (s *Store) CompactAlertDelivery(now time.Time) error {
	now = now.UTC()
	cutoff := now.Add(-alertDeliveryRetention)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.alertDeliveryQuarantineGuardLocked(); err != nil {
		return err
	}
	prior := s.data.AlertDelivery
	if prior == nil {
		return nil
	}
	next := cloneAlertDeliveryData(prior)
	removedOccurrences := make(map[string]struct{})
	next.Occurrences = slices.DeleteFunc(next.Occurrences, func(occurrence alertDeliveryOccurrence) bool {
		read := occurrence.AttentionSeq == 0 || occurrence.AttentionSeq <= next.AttentionReadThroughSeq
		remove := read && !occurrence.EndedAt.IsZero() && occurrence.EndedAt.Before(cutoff)
		if remove {
			removedOccurrences[alertDeliveryScopedKey(occurrence.AuthorityScope, occurrence.OccurrenceKey)] = struct{}{}
		}
		return remove
	})
	if len(removedOccurrences) > 0 {
		next.Attempts = slices.DeleteFunc(next.Attempts, func(attempt alertDeliveryAttempt) bool {
			_, remove := removedOccurrences[alertDeliveryScopedKey(attempt.AuthorityScope, attempt.OccurrenceKey)]
			return remove
		})
		next.Receipts = slices.DeleteFunc(next.Receipts, func(receipt alertDeliveryReceipt) bool {
			_, remove := removedOccurrences[alertDeliveryScopedKey(receipt.AuthorityScope, receipt.OccurrenceKey)]
			return remove
		})
	}
	previousBefore := len(next.PreviousContexts)
	next.PreviousContexts = slices.DeleteFunc(next.PreviousContexts, func(previous alertDeliveryPreviousContext) bool {
		read := previous.OriginalAttention == 0 || previous.OriginalAttention <= next.AttentionReadThroughSeq
		return read && previous.EndedAt.Before(cutoff)
	})
	activeTargets := s.activeAlertDeliveryTargetsLocked()
	retainedTargets := make(map[string]bool, len(next.Attempts)+len(next.Receipts))
	for _, attempt := range next.Attempts {
		retainedTargets[attempt.TargetRef] = true
	}
	for _, receipt := range next.Receipts {
		retainedTargets[receipt.TargetRef] = true
	}
	removedTargets := 0
	for target, retiredAt := range next.RetiredTargets {
		if retiredAt.Before(cutoff) && !activeTargets[target] && !retainedTargets[target] {
			delete(next.RetiredTargets, target)
			removedTargets++
		}
	}
	remainingOccurrences := make(map[string]struct{}, len(next.Occurrences))
	for _, occurrence := range next.Occurrences {
		remainingOccurrences[alertDeliveryScopedKey(occurrence.AuthorityScope, occurrence.OccurrenceKey)] = struct{}{}
	}
	next.Episodes = slices.DeleteFunc(next.Episodes, func(episode alertDeliveryEpisode) bool {
		_, remains := remainingOccurrences[alertDeliveryScopedKey(episode.AuthorityScope, episode.CurrentOccurrenceKey)]
		return !remains && episode.State == rpc.AlertEpisodeRecovered
	})
	retainedScopes := map[string]bool{next.Snapshot.AuthorityScope: true}
	for _, episode := range next.Episodes {
		retainedScopes[episode.AuthorityScope] = true
	}
	removedScopes := 0
	for scope, watermarks := range next.SourceWatermarksByScope {
		if retainedScopes[scope] {
			continue
		}
		old := len(watermarks) == 0
		if !old {
			old = true
			for _, watermark := range watermarks {
				if !watermark.Before(cutoff) {
					old = false
					break
				}
			}
		}
		if old {
			delete(next.SourceWatermarksByScope, scope)
			removedScopes++
		}
	}
	removedBaselines := 0
	for scope, baseline := range next.Baselines {
		if retainedScopes[scope] || !baseline.EstablishedAt.Before(cutoff) {
			continue
		}
		delete(next.Baselines, scope)
		removedBaselines++
	}

	for scope, sources := range next.SourceBaselines {
		for source, baseline := range sources {
			if !retainedScopes[scope] && baseline.EstablishedAt.Before(cutoff) {
				delete(sources, source)
				removedBaselines++
			}
		}
		if len(sources) == 0 {
			delete(next.SourceBaselines, scope)
		}
	}
	recoveredCapacity := prior.Health.State == AlertDeliveryHealthOverflow && alertDeliveryBelowCapacity(next, s.alertDeliveryMaxItems)
	if len(removedOccurrences) == 0 && previousBefore == len(next.PreviousContexts) && len(next.Episodes) == len(prior.Episodes) && removedTargets == 0 && removedScopes == 0 && removedBaselines == 0 && !recoveredCapacity {
		return nil
	}
	if recoveredCapacity {
		// Overflow is fail-loud but not a permanent human ritual. Only the
		// retention compactor may clear it, and only after every capped ledger
		// collection is demonstrably below its bound.
		next.Health = AlertDeliveryHealth{}
	}
	s.recomputeAlertDeliveryHealthLocked(next, now)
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

func (s *Store) activeAlertDeliveryTargetsLocked() map[string]bool {
	activeDevices := make(map[string]bool, len(s.data.Devices))
	for _, device := range s.data.Devices {
		if device.RevokedAt.IsZero() {
			activeDevices[device.ID] = true
		}
	}
	targets := make(map[string]bool, len(s.data.PushSubscriptions))
	for _, subscription := range s.data.PushSubscriptions {
		if activeDevices[subscription.DeviceID] {
			targets[AlertDeliveryTargetRef(subscription.DeviceID, subscription.ID)] = true
		}
	}
	return targets
}

func alertDeliveryBelowCapacity(data *alertDeliveryData, maximum int) bool {
	return data != nil && maximum > 0 && data.Snapshot.Coverage.State != rpc.AlertCoverageUnavailable && len(data.Episodes) < maximum && len(data.Occurrences) < maximum && len(data.PreviousContexts) < maximum && len(data.Attempts) < maximum && len(data.Receipts) < maximum && len(data.RetiredTargets) < maximum && len(data.Baselines) <= maximum && alertSourceBaselineCount(data) <= maximum
}

func alertDeliveryAttemptTotals(data *alertDeliveryData, now time.Time) AlertDeliveryAttemptTotals {
	_ = now
	var totals AlertDeliveryAttemptTotals
	latest := make(map[string]alertDeliveryAttempt)
	for _, attempt := range data.Attempts {
		totals.Attempts++
		switch attempt.Class {
		case AlertDeliveryAttemptAccepted:
			totals.Accepted++
		case AlertDeliveryAttemptConfirmed:
			totals.Confirmed++
		case AlertDeliveryAttemptRejected:
			totals.Rejected++
		case AlertDeliveryAttemptInterrupted:
			totals.Interrupted++
		case AlertDeliveryAttemptRetired:
			totals.TargetRetired++
		case AlertDeliveryAttemptInactive:
			totals.Inactive++
		case AlertDeliveryAttemptExhausted:
			totals.RetryExhausted++
		case AlertDeliveryAttemptModeSuppressed:
			totals.ModeSuppressed++
		}
		latest[attempt.ReceiptKey] = attempt
	}
	for receiptKey, attempt := range latest {
		if alertDeliveryHasReceipt(data, receiptKey) || attempt.RetryAt.IsZero() {
			continue
		}
		occurrence, episode, ok := findAlertDeliveryOccurrence(data, attempt.AuthorityScope, attempt.OccurrenceKey)
		if ok && alertDeliveryOccurrenceCurrent(data, occurrence, episode) {
			totals.RetryPending++
		}
	}
	return totals
}

func findAlertDeliveryOccurrence(data *alertDeliveryData, authorityScope, occurrenceKey string) (*alertDeliveryOccurrence, *alertDeliveryEpisode, bool) {
	if data == nil {
		return nil, nil, false
	}
	occurrenceIndex := -1
	for i := range data.Occurrences {
		if data.Occurrences[i].AuthorityScope == authorityScope && data.Occurrences[i].OccurrenceKey == occurrenceKey {
			occurrenceIndex = i
			break
		}
	}
	if occurrenceIndex < 0 {
		return nil, nil, false
	}
	episodeIndex := -1
	for i := range data.Episodes {
		if data.Episodes[i].AuthorityScope == authorityScope && data.Episodes[i].EpisodeKey == data.Occurrences[occurrenceIndex].EpisodeKey {
			episodeIndex = i
			break
		}
	}
	if episodeIndex < 0 {
		return &data.Occurrences[occurrenceIndex], nil, false
	}
	return &data.Occurrences[occurrenceIndex], &data.Episodes[episodeIndex], true
}

func alertDeliveryOccurrenceActive(occurrence *alertDeliveryOccurrence, episode *alertDeliveryEpisode) bool {
	return occurrence != nil && episode != nil && occurrence.AuthorityScope == episode.AuthorityScope && occurrence.OccurrenceKey == episode.CurrentOccurrenceKey &&
		episode.State != rpc.AlertEpisodeRecovered && occurrence.EndedAt.IsZero()
}

func alertDeliveryOccurrenceCurrent(data *alertDeliveryData, occurrence *alertDeliveryOccurrence, episode *alertDeliveryEpisode) bool {
	return data != nil && occurrence != nil && episode != nil && occurrence.AuthorityScope == data.Snapshot.AuthorityScope &&
		episode.AuthorityScope == data.Snapshot.AuthorityScope && alertDeliveryOccurrenceActive(occurrence, episode)
}

func alertDeliveryHasReceipt(data *alertDeliveryData, receiptKey string) bool {
	for _, receipt := range data.Receipts {
		if receipt.ReceiptKey == receiptKey && receipt.RetiredAt.IsZero() {
			return true
		}
	}
	return false
}

func alertDeliveryHasAnyReceipt(data *alertDeliveryData, receiptKey string) bool {
	for _, receipt := range data.Receipts {
		if receipt.ReceiptKey == receiptKey {
			return true
		}
	}
	return false
}

// recomputeAlertDeliveryHealthLocked derives current transport posture across
// targets. It deliberately does not use the most recent callback as global
// truth: a successful target cannot hide another target's pending retry,
// terminal rejection, or crash ambiguity. Overflow and unavailable are sticky
// fail-loud states remain sticky until their typed recovery path succeeds.
func (s *Store) recomputeAlertDeliveryHealthLocked(data *alertDeliveryData, now time.Time) {
	if data == nil {
		return
	}
	lastAccepted := data.Health.LastAcceptedAt
	for _, receipt := range data.Receipts {
		if receipt.AuthorityScope == data.Snapshot.AuthorityScope && receipt.AcceptedAt.After(lastAccepted) {
			lastAccepted = receipt.AcceptedAt
		}
	}
	if data.Health.State == AlertDeliveryHealthOverflow || data.Health.State == AlertDeliveryHealthUnavailable {
		data.Health.LastAcceptedAt = lastAccepted
		return
	}
	interrupted := false
	latest := make(map[string]alertDeliveryAttempt)
	for _, attempt := range data.Attempts {
		// Confirmed transport with an unknown outcome remains operationally
		// relevant even if recovery, retirement, or an authority-scope change
		// happened afterward. It is intentional uncertainty, not a scoped
		// retry/rejection that can be dismissed merely because the occurrence
		// or target is no longer active.
		if attempt.Class == AlertDeliveryAttemptInterrupted {
			interrupted = true
			continue
		}
		if attempt.AuthorityScope != data.Snapshot.AuthorityScope {
			continue
		}
		// Retired targets are no longer part of current transport posture.
		// Keep their attempts and terminal outcomes as durable history, but do
		// not let a dead subscription's retry/rejection degrade every active
		// target forever. RetiredAt is stamped on historical attempts; the
		// target map also covers callback races while retirement is persisted.
		if !attempt.RetiredAt.IsZero() || !data.RetiredTargets[attempt.TargetRef].IsZero() {
			continue
		}
		occurrence, episode, active := findAlertDeliveryOccurrence(data, attempt.AuthorityScope, attempt.OccurrenceKey)
		if !active || !alertDeliveryOccurrenceCurrent(data, occurrence, episode) {
			// A completed retry/rejection/exhaustion for an inactive occurrence is
			// retained as history but can no longer describe current delivery.
			continue
		}
		latest[attempt.ReceiptKey] = attempt
	}
	class := ""
	if interrupted {
		class = AlertDeliveryHealthClassInterrupted
	} else {
		for _, attempt := range latest {
			switch attempt.Class {
			case AlertDeliveryAttemptExhausted:
				class = AlertDeliveryAttemptExhausted
			case AlertDeliveryAttemptRejected:
				if class == "" || class == AlertDeliveryHealthClassRetry {
					class = AlertDeliveryHealthClassRejected
				}
			case AlertDeliveryAttemptRetry:
				if class == "" {
					class = AlertDeliveryHealthClassRetry
				}
			}
		}
	}
	if class == "" && !data.ObservationRejectedAt.IsZero() {
		class = AlertDeliveryHealthClassObservation
	}
	if class != "" {
		data.Health = AlertDeliveryHealth{State: AlertDeliveryHealthDegraded, Class: class, UpdatedAt: now, LastAcceptedAt: lastAccepted}
		return
	}
	data.Health = AlertDeliveryHealth{State: AlertDeliveryHealthHealthy, UpdatedAt: now, LastAcceptedAt: lastAccepted}
}

func latestAlertDeliveryAttempt(data *alertDeliveryData, receiptKey string) (alertDeliveryAttempt, bool) {
	for _, attempt := range slices.Backward(data.Attempts) {
		if attempt.ReceiptKey == receiptKey {
			return attempt, true
		}
	}
	return alertDeliveryAttempt{}, false
}

func alertDeliveryDisplayID(authorityScope, occurrenceKey string) string {
	sum := sha256.Sum256([]byte("alert-display-v2\x00" + authorityScope + "\x00" + occurrenceKey))
	return fmt.Sprintf("alert-%x", sum[:8])
}

func alertPreviousContextDisplayID(authorityScope, priorDisplayID string, endedAt time.Time, archiveSeq uint64) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "alert-previous-context-v1\x00%s\x00%s\x00%s\x00%d", authorityScope, priorDisplayID, endedAt.UTC().Format(time.RFC3339Nano), archiveSeq))
	return fmt.Sprintf("alert-previous-%x", sum[:8])
}

func alertDeliveryScopedKey(authorityScope, privateKey string) string {
	return authorityScope + "\x00" + privateKey
}

func alertDeliveryAttemptID(receiptKey string, number int, at time.Time) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "alert-attempt-v1\x00%s\x00%d\x00%s", receiptKey, number, at.UTC().Format(time.RFC3339Nano)))
	return fmt.Sprintf("alert-attempt-%x", sum[:8])
}

func alertDeliveryReceiptKey(authorityScope, occurrenceKey, targetRef string) string {
	return alertDeliveryHash("receipt-v2", authorityScope, occurrenceKey, targetRef)
}

func alertDeliveryHash(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		h.Write([]byte{0})
		h.Write([]byte(part))
	}
	return fmt.Sprintf("sha256:%x", h.Sum(nil))
}

func validAlertHash(value string) bool {
	return validAlertPrivateKey(value, "sha256:")
}

func validAlertPrivateKey(value, prefix string) bool {
	if !strings.HasPrefix(value, prefix) || len(value) != len(prefix)+sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(value[len(prefix):])
	return err == nil && value == strings.ToLower(value)
}

func validAlertAttemptID(value string) bool {
	if !strings.HasPrefix(value, "alert-attempt-") || len(value) != len("alert-attempt-")+16 {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(value, "alert-attempt-"))
	return err == nil
}

func cloneAlertDeliveryData(in *alertDeliveryData) *alertDeliveryData {
	if in == nil {
		return nil
	}
	out := *in
	out.SourceBaselines = cloneAlertSourceBaselines(in.SourceBaselines)
	out.Snapshot = cloneAlertSnapshot(in.Snapshot)
	out.SourceWatermarks = cloneAlertSourceWatermarks(in.SourceWatermarks)
	out.SourceWatermarksByScope = cloneAlertSourceWatermarksByScope(in.SourceWatermarksByScope)
	out.Episodes = append([]alertDeliveryEpisode(nil), in.Episodes...)
	out.Occurrences = append([]alertDeliveryOccurrence(nil), in.Occurrences...)
	out.PreviousContexts = append([]alertDeliveryPreviousContext(nil), in.PreviousContexts...)
	out.Attempts = append([]alertDeliveryAttempt(nil), in.Attempts...)
	out.Receipts = append([]alertDeliveryReceipt(nil), in.Receipts...)
	out.RetiredTargets = make(map[string]time.Time, len(in.RetiredTargets))
	maps.Copy(out.RetiredTargets, in.RetiredTargets)
	out.Baselines = make(map[string]alertDeliveryBaseline, len(in.Baselines))
	maps.Copy(out.Baselines, in.Baselines)
	return &out
}

func cloneAlertSnapshot(in rpc.AlertCandidateSnapshot) rpc.AlertCandidateSnapshot {
	out := in
	if in.Candidates != nil {
		out.Candidates = make([]rpc.AlertCandidate, len(in.Candidates))
		copy(out.Candidates, in.Candidates)
	}
	out.Coverage = cloneAlertCoverage(in.Coverage)
	out.Sources = cloneAlertSourceCoverageRows(in.Sources)
	return out
}

func cloneAlertSourceCoverageRows(in []rpc.AlertSourceCoverage) []rpc.AlertSourceCoverage {
	if in == nil {
		return nil
	}
	out := make([]rpc.AlertSourceCoverage, len(in))
	copy(out, in)
	return out
}

func cloneAlertCoverage(in rpc.AlertCoverage) rpc.AlertCoverage {
	out := in
	if in.ExpectedSources != nil {
		out.ExpectedSources = make([]rpc.AlertSource, len(in.ExpectedSources))
		copy(out.ExpectedSources, in.ExpectedSources)
	}
	if in.CoveredSources != nil {
		out.CoveredSources = make([]rpc.AlertSource, len(in.CoveredSources))
		copy(out.CoveredSources, in.CoveredSources)
	}
	return out
}

func cloneAlertSourceWatermarks(in map[rpc.AlertSource]time.Time) map[rpc.AlertSource]time.Time {
	out := make(map[rpc.AlertSource]time.Time, len(in))
	maps.Copy(out, in)
	return out
}

func unavailableAlertSourceRows(expected []rpc.AlertSource, reason string) []rpc.AlertSourceCoverage {
	rows := make([]rpc.AlertSourceCoverage, 0, len(expected))
	for _, source := range expected {
		rows = append(rows, rpc.AlertSourceCoverage{
			Source: source, Status: "unavailable", Reason: reason, EvidenceHealth: rpc.AlertEvidenceUnavailable,
		})
	}
	slices.SortFunc(rows, func(a, b rpc.AlertSourceCoverage) int {
		return cmp.Compare(a.Source, b.Source)
	})
	return rows
}

func cloneAlertSourceWatermarksByScope(in map[string]map[rpc.AlertSource]time.Time) map[string]map[rpc.AlertSource]time.Time {
	out := make(map[string]map[rpc.AlertSource]time.Time, len(in))
	for scope, watermarks := range in {
		out[scope] = cloneAlertSourceWatermarks(watermarks)
	}
	return out
}

// validateAlertDeliveryState decides whether the persisted alert ledger can be
// used. It checks one section after another and returns the first defect, which
// the quarantine record names. Maps an older build may have left nil are
// normalized where empty is unambiguous.
