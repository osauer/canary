// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketevents

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

type BorrowFeeEntry struct {
	FetchedAt time.Time                  `json:"fetched_at"`
	AsOf      time.Time                  `json:"as_of"`
	SourceURL string                     `json:"source_url"`
	Symbols   map[string]BorrowFeeRecord `json:"symbols"`
	// SkippedRows counts malformed data rows the parser left out; their
	// symbols are absent, not observed.
	SkippedRows int `json:"skipped_rows,omitempty"`
}

type BorrowFeeRecord struct {
	Symbol     string  `json:"symbol"`
	Currency   string  `json:"currency,omitempty"`
	Name       string  `json:"name,omitempty"`
	ConID      string  `json:"conid,omitempty"`
	ISIN       string  `json:"isin,omitempty"`
	RebateRate float64 `json:"rebate_rate"`
	FeeRate    float64 `json:"fee_rate"`
	Available  int64   `json:"available"`
	// AvailableLowerBound marks a published ">N": at least Available shares,
	// never a scarcity reading.
	AvailableLowerBound bool `json:"available_lower_bound,omitempty"`
	// FeeRateUnpublished and RebateRateUnpublished mark a published "NA": the
	// symbol is observed but that rate is not, and its zero value is no rate.
	FeeRateUnpublished    bool `json:"fee_rate_unpublished,omitempty"`
	RebateRateUnpublished bool `json:"rebate_rate_unpublished,omitempty"`
}

func (c *Cache) BorrowFees(ctx context.Context) (BorrowFeeEntry, rpc.SourceHealth, error) {
	if c.noIBKRHosts || c.offline {
		// Off for this broker, not stale: there is nothing to retry.
		return BorrowFeeEntry{}, sourceHealth("borrow_fee", rpc.SourceStatusNotApplicable, time.Time{}, c.now().UTC(), borrowFeeMaxAge, "none", []string{"IBKR only"}), nil
	}
	gate := c.borrowFeesGate()
	select {
	case gate <- struct{}{}:
	case <-ctx.Done():
		return c.canceledBorrowFeeRefresh(ctx.Err(), c.now().UTC())
	}
	defer func() { <-gate }()
	now := c.now().UTC()
	if err := ctx.Err(); err != nil {
		return c.canceledBorrowFeeRefresh(err, now)
	}

	c.mu.Lock()
	cached := cloneBorrowFeeEntry(c.borrowFees)
	lastAttempt := cloneBorrowFeeAttempt(c.borrowFeesLastAttempt)
	if due, nextOpen := borrowFeeSourceDue(now); !due {
		c.mu.Unlock()
		return borrowFeesNotDue(cached, lastAttempt, now, nextOpen)
	}
	if borrowFeeEntryFresh(cached, now) {
		c.mu.Unlock()
		return cached, borrowFeeDeliveredHealth(cached, now), nil
	}
	if next := borrowFeeOldFileRetryAt(cached, lastAttempt); now.Before(next) {
		c.mu.Unlock()
		health := borrowFeeDeliveredHealth(cached, now)
		health.NextAttempt = &next
		return cached, health, nil
	}
	if lastAttempt != nil && lastAttempt.Outcome == borrowFeeOutcomeFailure && lastAttempt.NextAttempt != nil && now.Before(*lastAttempt.NextAttempt) {
		c.mu.Unlock()
		entry, health, err := borrowFeesFallback(cached, now, lastAttempt.Failure)
		health.RefreshState = rpc.SourceRefreshFetchFailedBackoff
		health.NextAttempt = cloneBorrowFeeTimePtr(lastAttempt.NextAttempt)
		return entry, health, err
	}
	c.mu.Unlock()

	attemptedAt := now.UTC()
	entry, err := c.fetchBorrowFees(ctx, cached.SourceURL)
	if ctx.Err() != nil {
		return c.canceledBorrowFeeRefresh(ctx.Err(), c.now().UTC())
	}
	completedAt := c.now().UTC()
	if completedAt.Before(attemptedAt) {
		completedAt = attemptedAt
	}
	now = completedAt
	if err != nil {
		failure := borrowFeeFailureFromError(err, completedAt)
		next := completedAt.Add(borrowFeeRetryAfter).UTC()
		attempt := borrowFeeAttempt{
			Outcome: borrowFeeOutcomeFailure, AttemptedAt: attemptedAt,
			CompletedAt: completedAt, NextAttempt: &next, Failure: &failure,
		}
		c.logBorrowFeeFailure(lastAttempt, failure, err, next)
		if persistErr := c.persistBorrowFeeFailure(ctx, cached, attempt); persistErr != nil {
			persistFailure := borrowFeeSourceFailure(rpc.SourceFailureAuthorityWriteFailed, rpc.SourceFailureStageAuthorityPersist, completedAt, false)
			entry, health, fallbackErr := borrowFeesFallback(cached, now, &persistFailure)
			health.RefreshState = rpc.SourceRefreshFetchFailed
			return entry, health, fallbackErr
		}
		entry, health, fallbackErr := borrowFeesFallback(cached, now, &failure)
		health.RefreshState = rpc.SourceRefreshFetchFailed
		health.NextAttempt = cloneBorrowFeeTimePtr(&next)
		return entry, health, fallbackErr
	}
	entry.FetchedAt = completedAt
	if err := c.persistBorrowFeeSuccess(ctx, entry, attemptedAt, completedAt); err != nil {
		persistFailure := borrowFeeSourceFailure(rpc.SourceFailureAuthorityWriteFailed, rpc.SourceFailureStageAuthorityPersist, completedAt, false)
		entry, health, fallbackErr := borrowFeesFallback(cached, now, &persistFailure)
		health.RefreshState = rpc.SourceRefreshFetchFailed
		return entry, health, fallbackErr
	}
	c.logBorrowFeeRecovery(lastAttempt, entry)
	health := borrowFeeDeliveredHealth(entry, now)
	if next := borrowFeeOldFileRetryAt(entry, &borrowFeeAttempt{Outcome: borrowFeeOutcomeSuccess, CompletedAt: completedAt}); now.Before(next) {
		health.NextAttempt = &next
	}
	return entry, health, nil
}

func (c *Cache) borrowFeesGate() chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.borrowFeesRefreshGate == nil {
		c.borrowFeesRefreshGate = make(chan struct{}, 1)
	}
	return c.borrowFeesRefreshGate
}

// SaveBorrowFeesAfterClose writes the session's last file once the session is
// over, or a crash before the next open would leave an older one to serve until
// then. The daemon calls it by its own clock, whether or not anyone reads the
// fees. It does nothing in the session, while a refresh runs, or when the store
// has the newest fees; after a failed save the next call tries again.
func (c *Cache) SaveBorrowFeesAfterClose(ctx context.Context) error {
	if c == nil {
		return nil
	}
	gate := c.borrowFeesGate()
	select {
	case gate <- struct{}{}:
	default:
		return nil
	}
	defer func() { <-gate }()
	c.mu.Lock()
	held := c.borrowFeesHeld
	c.mu.Unlock()
	if !held {
		return nil
	}
	if due, _ := borrowFeeSourceDue(c.now().UTC()); due {
		return nil
	}
	c.mu.Lock()
	cached, attempt := cloneBorrowFeeEntry(c.borrowFees), cloneBorrowFeeAttempt(c.borrowFeesLastAttempt)
	c.mu.Unlock()
	return c.persistBorrowFeeState(ctx, time.Time{}, cached, *attempt)
}

// borrowFeeDeliveredHealth is the health of a file IBKR delivered, by the
// file's own time.
func borrowFeeDeliveredHealth(entry BorrowFeeEntry, now time.Time) rpc.SourceHealth {
	status, confidence := rpc.SourceStatusOK, "medium"
	if !borrowFeeEntryFresh(entry, now) {
		status, confidence = rpc.SourceStatusStale, "medium-low"
	}
	health := sourceHealth("borrow_fee", status, entry.AsOf, now, borrowFeeMaxAge, confidence, borrowFeeEntryNotes(entry, "IBKR short-stock availability fee rate"))
	health.RefreshState = rpc.SourceRefreshCurrent
	return health
}

// borrowFeeOldFileRetryAt is when to ask IBKR again after it delivered a file
// that was not fresh when it arrived; zero when the last delivery was fresh.
// Such a file never becomes fresh, so without a wait every reader would
// download and store the whole of it again. A file that was fresh on arrival
// is asked for as soon as it ages.
func borrowFeeOldFileRetryAt(entry BorrowFeeEntry, last *borrowFeeAttempt) time.Time {
	if last == nil || last.Outcome != borrowFeeOutcomeSuccess || borrowFeeEntryFresh(entry, last.CompletedAt) {
		return time.Time{}
	}
	return last.CompletedAt.Add(borrowFeeRetryAfter).UTC()
}

func (c *Cache) canceledBorrowFeeRefresh(err error, now time.Time) (BorrowFeeEntry, rpc.SourceHealth, error) {
	c.mu.Lock()
	cached, attempt := cloneBorrowFeeEntry(c.borrowFees), cloneBorrowFeeAttempt(c.borrowFeesLastAttempt)
	c.mu.Unlock()
	status := rpc.SourceStatusUnknown
	if len(cached.Symbols) > 0 {
		status = rpc.SourceStatusStale
	}
	if borrowFeeEntryFresh(cached, now) {
		status = rpc.SourceStatusOK
	}
	health := sourceHealth("borrow_fee", status, cached.AsOf, now, borrowFeeMaxAge, "low", borrowFeeEntryNotes(cached, "refresh canceled; prior source evidence is retained"))
	applyBorrowFeeLastFailure(&health, attempt)
	if attempt != nil && attempt.Outcome == borrowFeeOutcomeFailure {
		health.NextAttempt = cloneBorrowFeeTimePtr(attempt.NextAttempt)
		health.RefreshState = rpc.SourceRefreshFetchFailed
		if health.NextAttempt != nil && now.Before(*health.NextAttempt) {
			health.RefreshState = rpc.SourceRefreshFetchFailedBackoff
		}
	}
	return cached, health, err
}

// borrowFeeEntryNotes discloses skipped provider rows beside a served entry.
func borrowFeeEntryNotes(entry BorrowFeeEntry, note string) []string {
	notes := []string{note}
	if entry.SkippedRows > 0 {
		notes = append(notes, fmt.Sprintf("%d malformed IBKR short-stock rows were skipped; their symbols are unobserved", entry.SkippedRows))
	}
	return notes
}

// logBorrowFeeFailure warns once per change of failure class (code and stage),
// so a persistent outage is visible without logging every retry.
func (c *Cache) logBorrowFeeFailure(previous *borrowFeeAttempt, failure rpc.SourceFailure, err error, next time.Time) {
	if c.warnf == nil {
		return
	}
	if previous != nil && previous.Outcome == borrowFeeOutcomeFailure && previous.Failure != nil &&
		previous.Failure.Code == failure.Code && previous.Failure.Stage == failure.Stage {
		return
	}
	endpoint := "unknown endpoint"
	if sourceErr, ok := errors.AsType[*borrowFeeFetchError](err); ok && sourceErr.endpoint != "" {
		endpoint = sourceErr.endpoint
	}
	c.warnf("borrow fees: IBKR short-stock refresh failed at %s (%s) on %s; retrying after %s",
		failure.Stage, failure.Code, endpoint, next.Format(time.RFC3339))
}

// logBorrowFeeRecovery reports the first success after a failed attempt.
func (c *Cache) logBorrowFeeRecovery(previous *borrowFeeAttempt, entry BorrowFeeEntry) {
	if c.infof == nil || previous == nil || previous.Outcome != borrowFeeOutcomeFailure {
		return
	}
	c.infof("borrow fees: IBKR short-stock refresh recovered from %s: %d symbols as of %s",
		entry.SourceURL, len(entry.Symbols), entry.AsOf.Format(time.RFC3339))
}

func borrowFeeEntryFresh(entry BorrowFeeEntry, now time.Time) bool {
	if entry.AsOf.IsZero() || entry.AsOf.After(now) {
		return false
	}
	return now.Sub(entry.AsOf) <= borrowFeeFreshFor
}

// borrowFeeSourceDue reports whether the US regular session is open at now and,
// when it is not, the calendar's next regular open. An unverified calendar
// date is treated as due.
func borrowFeeSourceDue(now time.Time) (bool, *time.Time) {
	session, err := marketcal.NewWithClock(func() time.Time { return now }).SessionAt(marketcal.MarketUSEquity, now)
	if err != nil || session.State == marketcal.StateUnknown {
		return true, nil
	}
	return session.IsOpen, session.NextOpen
}

func borrowFeesNotDue(cached BorrowFeeEntry, lastAttempt *borrowFeeAttempt, now time.Time, nextOpen *time.Time) (BorrowFeeEntry, rpc.SourceHealth, error) {
	// The next attempt is the next regular open, unless a retained failure
	// backoff reaches past it.
	var nextAttempt *time.Time
	if nextOpen != nil {
		nextAttempt = new(nextOpen.UTC())
	}
	if lastAttempt != nil && lastAttempt.NextAttempt != nil && (nextAttempt == nil || lastAttempt.NextAttempt.After(*nextAttempt)) {
		nextAttempt = new(lastAttempt.NextAttempt.UTC())
	}
	if len(cached.Symbols) == 0 {
		// No source clock: nothing was ever delivered.
		health := sourceHealth("borrow_fee", rpc.SourceStatusUnknown, time.Time{}, now, borrowFeeMaxAge, "low", []string{"IBKR borrow-fee source is outside its official US-equity refresh window"})
		health.RefreshState = rpc.SourceRefreshNotDue
		health.NextAttempt = nextAttempt
		applyBorrowFeeLastFailure(&health, lastAttempt)
		return BorrowFeeEntry{}, health, nil
	}
	status := rpc.SourceStatusStale
	if completed, _, ok := marketcal.LastCompletedSession(now, marketcal.MarketUSEquity); ok && !cached.AsOf.IsZero() && !cached.AsOf.After(now) {
		ny, err := time.LoadLocation("America/New_York")
		if err == nil && cached.AsOf.In(ny).Format("2006-01-02") == completed.Date {
			status = rpc.SourceStatusOK
		}
	} else if !cached.AsOf.IsZero() && !cached.AsOf.After(now) && now.Sub(cached.AsOf) <= borrowFeeMaxAge {
		status = rpc.SourceStatusOK
	}
	health := sourceHealth("borrow_fee", status, cached.AsOf, now, borrowFeeMaxAge, "medium-low", borrowFeeEntryNotes(cached, "serving last-good IBKR borrow-fee data; no regular-session refresh is due"))
	health.RefreshState = rpc.SourceRefreshNotDue
	health.NextAttempt = nextAttempt
	applyBorrowFeeLastFailure(&health, lastAttempt)
	return cached, health, nil
}

// borrowFeesFallback mirrors regSHOFallback for the IBKR short-stock
// availability file.
func borrowFeesFallback(cached BorrowFeeEntry, now time.Time, failure *rpc.SourceFailure) (BorrowFeeEntry, rpc.SourceHealth, error) {
	cause := borrowFeeFailureError(failure)
	if len(cached.Symbols) > 0 {
		health := sourceHealth("borrow_fee", rpc.SourceStatusStale, cached.AsOf, now, borrowFeeMaxAge, "medium-low", borrowFeeEntryNotes(cached, "using stale cached IBKR short-stock availability; latest refresh "+cause.Error()))
		health.LastFailure = cloneBorrowFeeSourceFailure(failure)
		return cached, health, nil
	}
	health := sourceHealth("borrow_fee", rpc.SourceStatusUnknown, time.Time{}, now, borrowFeeMaxAge, "low", []string{"IBKR borrow-fee data is unavailable; latest refresh " + cause.Error()})
	health.LastFailure = cloneBorrowFeeSourceFailure(failure)
	return BorrowFeeEntry{}, health, cause
}

func borrowFeeFailureFromError(err error, failedAt time.Time) rpc.SourceFailure {
	if sourceErr, ok := errors.AsType[*borrowFeeFetchError](err); ok {
		return borrowFeeSourceFailure(sourceErr.code, sourceErr.stage, failedAt, sourceErr.retryable)
	}
	return borrowFeeSourceFailure(rpc.SourceFailureTransportFailed, rpc.SourceFailureStageFTPControlConnect, failedAt, true)
}

func borrowFeeSourceFailure(code, stage string, failedAt time.Time, retryable bool) rpc.SourceFailure {
	return rpc.SourceFailure{Code: code, Stage: stage, FailedAt: failedAt.UTC(), Retryable: retryable}
}

func borrowFeeFailureError(failure *rpc.SourceFailure) error {
	if failure == nil {
		return NewBorrowFeeFetchError(rpc.SourceFailureTransportFailed, rpc.SourceFailureStageFTPControlConnect, true)
	}
	return NewBorrowFeeFetchError(failure.Code, failure.Stage, failure.Retryable)
}

func validateBorrowFeeSourceFailure(failure rpc.SourceFailure) error {
	if !rpc.ValidSourceFailure(&failure) || failure.FailedAt.IsZero() {
		return errors.New("invalid borrow-fee source failure")
	}
	switch failure.Code {
	case rpc.SourceFailureTimeout, rpc.SourceFailureDNSFailed, rpc.SourceFailureConnectionRefused,
		rpc.SourceFailureTransportFailed, rpc.SourceFailureProtocolRejected,
		rpc.SourceFailureAuthenticationRejected, rpc.SourceFailureInvalidPayload,
		rpc.SourceFailureAuthorityWriteFailed:
	default:
		return errors.New("invalid borrow-fee source failure code")
	}
	switch failure.Stage {
	case rpc.SourceFailureStageFTPControlConnect, rpc.SourceFailureStageFTPGreeting,
		rpc.SourceFailureStageFTPAuthenticate, rpc.SourceFailureStageFTPPassiveNegotiate,
		rpc.SourceFailureStageFTPPassiveConnect, rpc.SourceFailureStageFTPRetrieve,
		rpc.SourceFailureStageBorrowParse, rpc.SourceFailureStageAuthorityPersist:
	default:
		return errors.New("invalid borrow-fee source failure stage")
	}
	if (failure.Code == rpc.SourceFailureAuthorityWriteFailed) != (failure.Stage == rpc.SourceFailureStageAuthorityPersist) {
		return errors.New("invalid borrow-fee authority failure pairing")
	}
	return nil
}

func applyBorrowFeeLastFailure(health *rpc.SourceHealth, attempt *borrowFeeAttempt) {
	if health == nil || attempt == nil || attempt.Outcome != borrowFeeOutcomeFailure {
		return
	}
	health.LastFailure = cloneBorrowFeeSourceFailure(attempt.Failure)
}

func cloneBorrowFeeSourceFailure(in *rpc.SourceFailure) *rpc.SourceFailure {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func cloneBorrowFeeTimePtr(in *time.Time) *time.Time {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func borrowFeeFlag(sym string, rec BorrowFeeRecord, source BorrowFeeEntry, now time.Time) (rpc.MarketEventFlag, bool) {
	if rec.FeeRateUnpublished || rec.FeeRate < borrowFeeExtremePct {
		return rpc.MarketEventFlag{}, false
	}
	value := rec.FeeRate
	rebate := fmt.Sprintf("rebate_rate=%.4f%%", rec.RebateRate)
	if rec.RebateRateUnpublished {
		rebate = "rebate_rate=unpublished"
	}
	available := "available=" + strconv.FormatInt(rec.Available, 10)
	if rec.AvailableLowerBound {
		available = "available>=" + strconv.FormatInt(rec.Available, 10)
	}
	return rpc.MarketEventFlag{
		ID:         rpc.MarketEventBorrowFeeExtreme,
		Symbol:     sym,
		Label:      "Fee extreme",
		Status:     rpc.MarketEventStatusActive,
		Severity:   rpc.MarketEventSeverityAct,
		Role:       rpc.MarketEventRoleProposalModifier,
		Source:     "IBKR short stock availability",
		SourceURL:  source.SourceURL,
		AsOf:       source.AsOf,
		ObservedAt: now,
		Value:      &value,
		Unit:       "pct_annualized",
		Details: rpc.CompactDetails(
			fmt.Sprintf("fee_rate=%.4f%%", rec.FeeRate),
			rebate,
			available,
			rec.Currency,
			rec.Name,
		),
	}, true
}

func cloneBorrowFeeEntry(in BorrowFeeEntry) BorrowFeeEntry {
	out := in
	if in.Symbols != nil {
		out.Symbols = make(map[string]BorrowFeeRecord, len(in.Symbols))
		maps.Copy(out.Symbols, in.Symbols)
	}
	return out
}
