// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package state

import (
	"errors"
	"strings"
	"time"
)

func AlertDeliveryTargetRef(deviceID, subscriptionID string) string {
	return alertDeliveryHash("target", strings.TrimSpace(deviceID), strings.TrimSpace(subscriptionID))
}

// BeginAlertDelivery durably reserves one private occurrence+target attempt
// before a transport caller is allowed to send. DisplayID is never accepted as
// authority and receipt identity is constructed internally.
func (s *Store) BeginAlertDelivery(occurrenceKey, targetRef string, now time.Time) (AlertDeliveryReservation, bool, error) {
	if !validAlertPrivateKey(occurrenceKey, "alert-occurrence-v1:") {
		return AlertDeliveryReservation{}, false, errors.New("invalid private alert occurrence key")
	}
	if !validAlertHash(targetRef) {
		return AlertDeliveryReservation{}, false, errors.New("invalid alert delivery target ref")
	}
	now = now.UTC()
	if now.IsZero() {
		return AlertDeliveryReservation{}, false, errors.New("alert delivery reservation time required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initAlertDeliveryRuntime()
	if err := s.alertDeliveryQuarantineGuardLocked(); err != nil {
		return AlertDeliveryReservation{}, false, err
	}
	prior := s.data.AlertDelivery
	if prior == nil {
		return AlertDeliveryReservation{}, false, ErrAlertDeliveryUnknownOccurrence
	}
	if prior.Health.State == AlertDeliveryHealthOverflow {
		return AlertDeliveryReservation{}, false, ErrAlertDeliveryOverflow
	}
	if prior.Health.State == AlertDeliveryHealthUnavailable {
		return AlertDeliveryReservation{}, false, ErrAlertDeliveryUnavailable
	}
	if s.alertDeliveryVolatile != nil {
		return AlertDeliveryReservation{}, false, ErrAlertDeliveryUnavailable
	}
	currentScope := prior.Snapshot.AuthorityScope
	occurrence, episode, ok := findAlertDeliveryOccurrence(prior, currentScope, occurrenceKey)
	if !ok {
		return AlertDeliveryReservation{}, false, ErrAlertDeliveryUnknownOccurrence
	}
	if !alertDeliveryOccurrenceCurrent(prior, occurrence, episode) ||
		!alertDeliveryOccurrenceDispatchable(prior, occurrence, alertCandidateFromOccurrence(occurrence), s.data.AlertSettings.Mode, now) {
		return AlertDeliveryReservation{DisplayID: occurrence.DisplayID}, false, nil
	}
	if _, retired := prior.RetiredTargets[targetRef]; retired {
		return AlertDeliveryReservation{DisplayID: occurrence.DisplayID}, false, nil
	}
	receiptKey := alertDeliveryReceiptKey(currentScope, occurrenceKey, targetRef)
	if alertDeliveryHasReceipt(prior, receiptKey) {
		return AlertDeliveryReservation{DisplayID: occurrence.DisplayID}, false, nil
	}
	// Reserve-before-send must also reserve the possibility of an accepted
	// receipt. Letting transport run at receipt capacity would discover the
	// overflow only after an external acceptance that cannot be persisted.
	if len(prior.Receipts) >= s.alertDeliveryMaxItems {
		return AlertDeliveryReservation{}, false, s.setAlertDeliveryOverflowLocked(prior, now)
	}
	latest, hasLatest := latestAlertDeliveryAttempt(prior, receiptKey)
	if hasLatest {
		if latest.Class == AlertDeliveryAttemptReserved || latest.Class == AlertDeliveryAttemptConfirmed || latest.Class == AlertDeliveryAttemptAccepted || latest.Class == AlertDeliveryAttemptRejected ||
			latest.Class == AlertDeliveryAttemptRetired || latest.Class == AlertDeliveryAttemptInactive || latest.Class == AlertDeliveryAttemptExhausted ||
			latest.Class == AlertDeliveryAttemptModeSuppressed ||
			(latest.Class == AlertDeliveryAttemptInterrupted && latest.RetryAt.IsZero()) {
			return alertDeliveryReservationView(latest, occurrence.DisplayID), false, nil
		}
		if !latest.RetryAt.IsZero() && now.Before(latest.RetryAt) {
			return alertDeliveryReservationView(latest, occurrence.DisplayID), false, nil
		}
	}
	if len(prior.Attempts) >= s.alertDeliveryMaxItems {
		return AlertDeliveryReservation{}, false, s.setAlertDeliveryOverflowLocked(prior, now)
	}
	next := cloneAlertDeliveryData(prior)
	attemptNumber := 1
	if hasLatest {
		attemptNumber = latest.AttemptNumber + 1
	}
	attempt := alertDeliveryAttempt{
		AuthorityScope: currentScope,
		ID:             alertDeliveryAttemptID(receiptKey, attemptNumber, now), OccurrenceKey: occurrenceKey,
		TargetRef: targetRef, ReceiptKey: receiptKey, AttemptNumber: attemptNumber,
		ReservedAt: now, Class: AlertDeliveryAttemptReserved,
	}
	next.Attempts = append(next.Attempts, attempt)
	s.recomputeAlertDeliveryHealthLocked(next, now)
	if err := s.bumpAlertDeliveryGenerationLocked(next); err != nil {
		return AlertDeliveryReservation{}, false, err
	}
	s.data.AlertDelivery = next
	if err := s.save(); err != nil {
		s.data.AlertDelivery = prior
		s.noteAlertDeliverySaveFailureLocked(now)
		return AlertDeliveryReservation{}, false, err
	}
	// A successful durable reservation is owned by this process until Confirm
	// and Complete finish or a persistence failure explicitly releases it.
	// In-process orphan recovery must not rewrite a genuinely active caller.
	s.alertDeliveryInFlight[attempt.ID] = true
	s.clearAlertDeliveryVolatileLocked()
	return alertDeliveryReservationView(attempt, occurrence.DisplayID), true, nil
}

func alertDeliveryReservationView(attempt alertDeliveryAttempt, displayID string) AlertDeliveryReservation {
	return AlertDeliveryReservation{AttemptID: attempt.ID, DisplayID: displayID, AttemptNumber: attempt.AttemptNumber, ReservedAt: attempt.ReservedAt, RetryAt: attempt.RetryAt}
}

// ConfirmAlertTransport is the last durable-authority check immediately before
// an external Sender.Send call. Reservation alone never grants transport: a
// recovery or target retirement between Begin and Confirm finalizes the
// attempt without sending. The store cannot hold its lock across Sender.Send;
// a transition after Confirm is consequently recorded as interrupted
// uncertainty rather than proof that transport did or did not occur.
func (s *Store) ConfirmAlertTransport(attemptID string, now time.Time) (AlertDeliveryReservation, bool, error) {
	if !validAlertAttemptID(attemptID) {
		return AlertDeliveryReservation{}, false, errors.New("invalid alert delivery attempt id")
	}
	now = now.UTC()
	if now.IsZero() {
		return AlertDeliveryReservation{}, false, errors.New("alert delivery confirmation time required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initAlertDeliveryRuntime()
	if err := s.alertDeliveryQuarantineGuardLocked(); err != nil {
		return AlertDeliveryReservation{}, false, err
	}
	prior := s.data.AlertDelivery
	if prior == nil {
		return AlertDeliveryReservation{}, false, errors.New("alert delivery attempt not found")
	}
	attemptIndex := -1
	for i := range prior.Attempts {
		if prior.Attempts[i].ID == attemptID {
			attemptIndex = i
			break
		}
	}
	if attemptIndex < 0 {
		return AlertDeliveryReservation{}, false, errors.New("alert delivery attempt not found")
	}
	stored := prior.Attempts[attemptIndex]
	if now.Before(stored.ReservedAt) {
		return AlertDeliveryReservation{}, false, errors.New("alert delivery confirmation precedes reservation")
	}
	occurrence, episode, found := findAlertDeliveryOccurrence(prior, stored.AuthorityScope, stored.OccurrenceKey)
	displayID := ""
	if found {
		displayID = occurrence.DisplayID
	}
	if stored.Class != AlertDeliveryAttemptReserved || !s.alertDeliveryInFlight[attemptID] {
		return alertDeliveryReservationView(stored, displayID), false, nil
	}
	class := ""
	retiredAt := time.Time{}
	switch {
	case s.alertDeliveryVolatile != nil:
		delete(s.alertDeliveryInFlight, attemptID)
		return AlertDeliveryReservation{}, false, ErrAlertDeliveryUnavailable
	case !found || !alertDeliveryOccurrenceCurrent(prior, occurrence, episode):
		class = AlertDeliveryAttemptInactive
	case !prior.RetiredTargets[stored.TargetRef].IsZero():
		class = AlertDeliveryAttemptRetired
		retiredAt = prior.RetiredTargets[stored.TargetRef]
	case !alertModeAllowsSeverity(s.data.AlertSettings.Mode, occurrence.Severity):
		class = AlertDeliveryAttemptModeSuppressed
	case !alertDeliveryOccurrenceDispatchable(prior, occurrence, alertCandidateFromOccurrence(occurrence), s.data.AlertSettings.Mode, now):
		class = AlertDeliveryAttemptRetry
	}
	if class != "" {
		next := cloneAlertDeliveryData(prior)
		attempt := &next.Attempts[attemptIndex]
		attempt.Class = class
		attempt.CompletedAt = now
		attempt.RetiredAt = retiredAt
		if class == AlertDeliveryAttemptRetry {
			if delay, retry := alertDeliveryRetryDelay(attempt.AttemptNumber); retry {
				attempt.RetryAt = now.Add(delay)
			} else {
				attempt.Class = AlertDeliveryAttemptExhausted
			}
		}
		if class == AlertDeliveryAttemptInactive {
			attempt.Disposition = AlertDeliveryCompletionInactive
		} else if class == AlertDeliveryAttemptRetired {
			attempt.Disposition = AlertDeliveryCompletionRetired
		} else if class == AlertDeliveryAttemptModeSuppressed {
			if current, _, ok := findAlertDeliveryOccurrence(next, stored.AuthorityScope, stored.OccurrenceKey); ok {
				current.Disposition = AlertDispositionModeSuppressed
			}
		}
		s.recomputeAlertDeliveryHealthLocked(next, now)
		if err := s.bumpAlertDeliveryGenerationLocked(next); err != nil {
			delete(s.alertDeliveryInFlight, attemptID)
			return AlertDeliveryReservation{}, false, err
		}
		s.data.AlertDelivery = next
		if err := s.save(); err != nil {
			s.data.AlertDelivery = prior
			delete(s.alertDeliveryInFlight, attemptID)
			s.noteAlertDeliverySaveFailureLocked(now)
			return AlertDeliveryReservation{}, false, err
		}
		delete(s.alertDeliveryInFlight, attemptID)
		s.clearAlertDeliveryVolatileLocked()
		return alertDeliveryReservationView(*attempt, displayID), false, nil
	}
	// Persist the narrow confirmed-pending-outcome window. A crash or a
	// lifecycle change after this return cannot prove whether Sender.Send ran;
	// recovery therefore reports interrupted_uncertain for this attempt. The
	// caller must use the returned DisplayID as the transport collapse/tag key.
	next := cloneAlertDeliveryData(prior)
	attempt := &next.Attempts[attemptIndex]
	attempt.Class = AlertDeliveryAttemptConfirmed
	s.recomputeAlertDeliveryHealthLocked(next, now)
	if err := s.bumpAlertDeliveryGenerationLocked(next); err != nil {
		delete(s.alertDeliveryInFlight, attemptID)
		return AlertDeliveryReservation{}, false, err
	}
	s.data.AlertDelivery = next
	if err := s.save(); err != nil {
		s.data.AlertDelivery = prior
		delete(s.alertDeliveryInFlight, attemptID)
		s.noteAlertDeliverySaveFailureLocked(now)
		return AlertDeliveryReservation{}, false, err
	}
	s.clearAlertDeliveryVolatileLocked()
	confirmed := alertDeliveryReservationView(*attempt, displayID)
	confirmed.Candidate = alertCandidateFromOccurrence(occurrence)
	return confirmed, true, nil
}

// CompleteAlertDelivery completes only a persisted reservation. It rechecks
// occurrence and target authority under the store lock before recording a
// receipt. The caller supplies neither occurrence, target, receipt key nor
// DisplayID, so it cannot redirect acceptance evidence.
func (s *Store) CompleteAlertDelivery(attemptID string, completion AlertDeliveryCompletion, now time.Time) (AlertDeliveryCompletionOutcome, error) {
	if !validAlertAttemptID(attemptID) {
		return AlertDeliveryCompletionOutcome{}, errors.New("invalid alert delivery attempt id")
	}
	if completion != AlertDeliveryCompletionAccepted && completion != AlertDeliveryCompletionRetryable && completion != AlertDeliveryCompletionRejected {
		return AlertDeliveryCompletionOutcome{}, errors.New("invalid alert delivery completion")
	}
	now = now.UTC()
	if now.IsZero() {
		return AlertDeliveryCompletionOutcome{}, errors.New("alert delivery completion time required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initAlertDeliveryRuntime()
	if err := s.alertDeliveryQuarantineGuardLocked(); err != nil {
		return AlertDeliveryCompletionOutcome{}, err
	}
	prior := s.data.AlertDelivery
	if prior == nil {
		return AlertDeliveryCompletionOutcome{}, errors.New("alert delivery attempt not found")
	}
	attemptIndex := -1
	for i := range prior.Attempts {
		if prior.Attempts[i].ID == attemptID {
			attemptIndex = i
			break
		}
	}
	if attemptIndex < 0 {
		return AlertDeliveryCompletionOutcome{}, errors.New("alert delivery attempt not found")
	}
	stored := prior.Attempts[attemptIndex]
	if now.Before(stored.ReservedAt) {
		return AlertDeliveryCompletionOutcome{}, errors.New("alert delivery completion precedes reservation")
	}
	if stored.Class != AlertDeliveryAttemptConfirmed {
		return AlertDeliveryCompletionOutcome{Disposition: AlertDeliveryCompletionAlreadyComplete, Class: stored.Class, RetryAt: stored.RetryAt}, nil
	}
	if !s.alertDeliveryInFlight[attemptID] {
		return AlertDeliveryCompletionOutcome{}, errors.New("alert delivery transport was not confirmed")
	}
	next := cloneAlertDeliveryData(prior)
	attempt := &next.Attempts[attemptIndex]
	occurrence, episode, active := findAlertDeliveryOccurrence(next, attempt.AuthorityScope, attempt.OccurrenceKey)
	disposition := AlertDeliveryCompletionApplied
	if retiredAt := next.RetiredTargets[attempt.TargetRef]; !retiredAt.IsZero() {
		disposition = AlertDeliveryCompletionRetired
		attempt.RetiredAt = retiredAt
	} else if !active || !alertDeliveryOccurrenceCurrent(next, occurrence, episode) {
		disposition = AlertDeliveryCompletionInactive
	}
	attempt.Disposition = disposition
	attempt.CompletedAt = now
	switch completion {
	case AlertDeliveryCompletionAccepted:
		if !alertDeliveryHasAnyReceipt(next, attempt.ReceiptKey) {
			if len(next.Receipts) >= s.alertDeliveryMaxItems {
				err := s.setAlertDeliveryOverflowLocked(prior, now)
				delete(s.alertDeliveryInFlight, attemptID)
				return AlertDeliveryCompletionOutcome{}, err
			}
			next.Receipts = append(next.Receipts, alertDeliveryReceipt{
				AuthorityScope: attempt.AuthorityScope,
				OccurrenceKey:  attempt.OccurrenceKey, TargetRef: attempt.TargetRef,
				ReceiptKey: attempt.ReceiptKey, AcceptedAt: now, RetiredAt: attempt.RetiredAt,
			})
		}
		attempt.Class = AlertDeliveryAttemptAccepted
	case AlertDeliveryCompletionRetryable:
		if disposition == AlertDeliveryCompletionApplied {
			if delay, ok := alertDeliveryRetryDelay(attempt.AttemptNumber); ok {
				attempt.Class = AlertDeliveryAttemptRetry
				attempt.RetryAt = now.Add(delay)
			} else {
				attempt.Class = AlertDeliveryAttemptExhausted
			}
		} else {
			attempt.Class = AlertDeliveryAttemptRetry
		}
	case AlertDeliveryCompletionRejected:
		attempt.Class = AlertDeliveryAttemptRejected
	}
	s.recomputeAlertDeliveryHealthLocked(next, now)
	if err := s.bumpAlertDeliveryGenerationLocked(next); err != nil {
		delete(s.alertDeliveryInFlight, attemptID)
		return AlertDeliveryCompletionOutcome{}, err
	}
	s.data.AlertDelivery = next
	if err := s.save(); err != nil {
		s.data.AlertDelivery = prior
		delete(s.alertDeliveryInFlight, attemptID)
		s.noteAlertDeliverySaveFailureLocked(now)
		return AlertDeliveryCompletionOutcome{}, err
	}
	delete(s.alertDeliveryInFlight, attemptID)
	s.clearAlertDeliveryVolatileLocked()
	return AlertDeliveryCompletionOutcome{Disposition: disposition, Class: attempt.Class, RetryAt: attempt.RetryAt}, nil
}

func alertDeliveryRetryDelay(attemptNumber int) (time.Duration, bool) {
	delays := [...]time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}
	if attemptNumber < 1 || attemptNumber > len(delays) {
		return 0, false
	}
	return delays[attemptNumber-1], true
}

// RetireAlertDeliveryTarget permanently closes delivery evidence for one
// private target ref. A re-paired/re-subscribed endpoint must use a new ref.
func (s *Store) RetireAlertDeliveryTarget(targetRef string, at time.Time) error {
	if !validAlertHash(targetRef) {
		return errors.New("invalid alert delivery target ref")
	}
	at = at.UTC()
	if at.IsZero() {
		return errors.New("alert delivery target retirement time required")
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
	release, changed, err := s.retireAlertDeliveryTargetsLocked(map[string]bool{targetRef: true}, at)
	if errors.Is(err, ErrAlertDeliveryOverflow) {
		return s.setAlertDeliveryOverflowLocked(prior, at)
	}
	if err != nil || !changed {
		return err
	}
	if err := s.save(); err != nil {
		s.data.AlertDelivery = prior
		s.noteAlertDeliverySaveFailureLocked(at)
		return err
	}
	s.clearAlertDeliveryVolatileLocked()
	for _, attemptID := range release {
		delete(s.alertDeliveryInFlight, attemptID)
	}
	return nil
}

// retireAlertDeliveryTargetsLocked stages one atomic ledger retirement without
// saving. Callers already hold s.mu and must either persist every surrounding
// device/subscription mutation in the same save or restore the prior ledger.
func (s *Store) retireAlertDeliveryTargetsLocked(targets map[string]bool, at time.Time) ([]string, bool, error) {
	s.initAlertDeliveryRuntime()
	if s.alertDeliveryQuarantinedLocked() {
		// Device/subscription lifecycle remains available to legacy Canary.
		// The quarantined raw ledger is reinserted unchanged by save().
		return nil, false, nil
	}
	prior := s.data.AlertDelivery
	if prior == nil || len(targets) == 0 {
		return nil, false, nil
	}
	if prior.Health.State == AlertDeliveryHealthOverflow {
		return nil, false, ErrAlertDeliveryOverflow
	}
	newTargets := 0
	for target := range targets {
		if !validAlertHash(target) {
			return nil, false, errors.New("invalid alert delivery target ref")
		}
		if prior.RetiredTargets[target].IsZero() {
			newTargets++
		}
	}
	if newTargets == 0 {
		return nil, false, nil
	}
	if len(prior.RetiredTargets)+newTargets > s.alertDeliveryMaxItems {
		return nil, false, ErrAlertDeliveryOverflow
	}
	for _, attempt := range prior.Attempts {
		if targets[attempt.TargetRef] && attempt.RetiredAt.IsZero() &&
			(attempt.Class == AlertDeliveryAttemptReserved || attempt.Class == AlertDeliveryAttemptRetry) && at.Before(attempt.ReservedAt) {
			return nil, false, errors.New("alert delivery retirement precedes reservation")
		}
	}

	next := cloneAlertDeliveryData(prior)
	for target := range targets {
		if next.RetiredTargets[target].IsZero() {
			next.RetiredTargets[target] = at
		}
	}
	release := make([]string, 0)
	for i := range next.Attempts {
		attempt := &next.Attempts[i]
		if !targets[attempt.TargetRef] || !attempt.RetiredAt.IsZero() {
			continue
		}
		attempt.RetiredAt = at
		attempt.RetryAt = time.Time{}
		switch attempt.Class {
		case AlertDeliveryAttemptConfirmed:
			// Sender.Send may already be running. Keep the confirmed attempt
			// completable so known transport truth is never replaced by inference.
			attempt.Disposition = AlertDeliveryCompletionRetired
		case AlertDeliveryAttemptInterrupted:
			// An unknown confirmed outcome remains operationally relevant even
			// after retirement; keep its class while closing future retries.
			attempt.Disposition = AlertDeliveryCompletionRetired
			release = append(release, attempt.ID)
		case AlertDeliveryAttemptReserved, AlertDeliveryAttemptRetry:
			attempt.Class = AlertDeliveryAttemptRetired
			attempt.CompletedAt = at
			attempt.Disposition = AlertDeliveryCompletionRetired
			release = append(release, attempt.ID)
		}
	}
	for i := range next.Receipts {
		if targets[next.Receipts[i].TargetRef] && next.Receipts[i].RetiredAt.IsZero() {
			next.Receipts[i].RetiredAt = at
		}
	}
	s.recomputeAlertDeliveryHealthLocked(next, at)
	if err := s.bumpAlertDeliveryGenerationLocked(next); err != nil {
		return nil, false, err
	}
	s.data.AlertDelivery = next
	return release, true, nil
}

func (s *Store) finishAlertDeliveryRetirementLocked(release []string, changed bool) {
	if !changed {
		return
	}
	s.clearAlertDeliveryVolatileLocked()
	for _, attemptID := range release {
		delete(s.alertDeliveryInFlight, attemptID)
	}
}

// RecoverAlertDeliveries converts unowned reserve-before-send records into
// definite no-send retries. Only confirmed-pending-outcome records become
// interrupted uncertainty because Sender is unreachable before Confirm has
// durably committed that class. Both paths use the same bounded retry sequence.
// It is safe both after restart (the ownership map is empty) and in-process
// after Confirm or Complete persistence failures release their reservation.
// Genuinely owned work is never rewritten under an active dispatcher.
func (s *Store) RecoverAlertDeliveries(now time.Time) error {
	now = now.UTC()
	if now.IsZero() {
		return errors.New("alert delivery recovery time required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initAlertDeliveryRuntime()
	if err := s.alertDeliveryQuarantineGuardLocked(); err != nil {
		return err
	}
	prior := s.data.AlertDelivery
	if prior == nil {
		return nil
	}
	next := cloneAlertDeliveryData(prior)
	changed := false
	for i := range next.Attempts {
		attempt := &next.Attempts[i]
		if (attempt.Class != AlertDeliveryAttemptReserved && attempt.Class != AlertDeliveryAttemptConfirmed) || !attempt.CompletedAt.IsZero() {
			continue
		}
		if s.alertDeliveryInFlight[attempt.ID] {
			continue
		}
		if now.Before(attempt.ReservedAt) {
			return errors.New("alert delivery recovery precedes reservation")
		}
		occurrence, episode, active := findAlertDeliveryOccurrence(next, attempt.AuthorityScope, attempt.OccurrenceKey)
		switch {
		case !active || !alertDeliveryOccurrenceCurrent(next, occurrence, episode):
			if attempt.Class == AlertDeliveryAttemptConfirmed {
				attempt.Class = AlertDeliveryAttemptInterrupted
			} else {
				attempt.Class = AlertDeliveryAttemptInactive
			}
			attempt.Disposition = AlertDeliveryCompletionInactive
		case !next.RetiredTargets[attempt.TargetRef].IsZero():
			if attempt.Class == AlertDeliveryAttemptConfirmed {
				attempt.Class = AlertDeliveryAttemptInterrupted
			} else {
				attempt.Class = AlertDeliveryAttemptRetired
			}
			attempt.RetiredAt = next.RetiredTargets[attempt.TargetRef]
			attempt.Disposition = AlertDeliveryCompletionRetired
		default:
			delay, retry := alertDeliveryRetryDelay(attempt.AttemptNumber)
			if attempt.Class == AlertDeliveryAttemptConfirmed {
				attempt.Class = AlertDeliveryAttemptInterrupted
				if retry {
					attempt.RetryAt = now.Add(delay)
				}
			} else if retry {
				attempt.Class = AlertDeliveryAttemptRetry
				attempt.RetryAt = now.Add(delay)
			} else {
				attempt.Class = AlertDeliveryAttemptExhausted
			}
		}
		attempt.CompletedAt = now
		changed = true
	}
	probeVolatileRecovery := s.alertDeliveryVolatile != nil
	if !changed && !probeVolatileRecovery {
		return nil
	}
	if changed {
		s.recomputeAlertDeliveryHealthLocked(next, now)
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

// CompactAlertDelivery removes read, ended evidence older than the retention
// window and retired targets no longer referenced by active subscriptions or
// retained attempts. Unread occurrences are never compacted.
