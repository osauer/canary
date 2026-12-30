// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// KickRefreshTargets starts a background refresh of the targets that are due.
// A symbol already being fetched is skipped.
func (c *Cache) KickRefreshTargets(ctx context.Context, targets []RefreshTarget) {
	now := c.clock()
	var todo []RefreshTarget
	c.mu.Lock()
	c.kickSecondaryRecheckLocked(ctx, targets, now)
	for _, target := range targets {
		sym := strings.ToUpper(strings.TrimSpace(target.Symbol))
		if sym == "" || c.inflight[sym] {
			continue
		}
		target.Symbol = sym
		target.SecType = canonicalEarningsIdentitySecType(target.SecType)
		state := c.symbols[sym]
		if !c.anyRefreshDueLocked(state, target, now) {
			continue
		}
		c.inflight[sym] = true
		todo = append(todo, target)
	}
	c.mu.Unlock()
	if len(todo) == 0 {
		return
	}
	go c.refresh(context.WithoutCancel(ctx), todo)
}

func (c *Cache) providerNamesLocked() []string {
	providers := []string{NasdaqProvider}
	if c.secondaryFetch != nil && c.secondaryProvider != "" {
		providers = append(providers, c.secondaryProvider)
	}
	return providers
}

func (c *Cache) anyRefreshDueLocked(state SymbolState, target RefreshTarget, now time.Time) bool {
	if retryAt, blocked := c.authorityRetryNotBefore[target.Symbol]; blocked && now.Before(retryAt) {
		return false
	}
	for _, provider := range c.providerNamesLocked() {
		if c.providerDueLocked(provider, state.Providers[provider], now) {
			return true
		}
	}
	return c.identityFetch != nil && earningsIdentityTargetValid(target) && earningsIdentityDue(state.Identity, target, now)
}

// kickSecondaryRecheckLocked asks once in the background whether the account
// now holds the secondary feed, while a followed name still carries a
// not-entitled answer and the account's last verdict has expired.
func (c *Cache) kickSecondaryRecheckLocked(ctx context.Context, targets []RefreshTarget, now time.Time) {
	if c.secondaryProbe == nil || c.secondaryRechecking || earningsSecondaryAccessCurrent(c.secondaryAccess, c.secondaryCheckedAt, now) {
		return
	}
	for _, target := range targets {
		last := c.symbols[strings.ToUpper(strings.TrimSpace(target.Symbol))].Providers[c.secondaryProvider].LastAttempt
		if !providerUnentitled(last.Status, last.LastFailure) {
			continue
		}
		c.secondaryRechecking = true
		go func() {
			c.secondaryAccessFor(context.WithoutCancel(ctx))
			c.mu.Lock()
			c.secondaryRechecking = false
			c.mu.Unlock()
		}()
		return
	}
}

// providerDueLocked is earningsProviderDue, except that a name's not-entitled
// answer is out of date as soon as the account proves it holds the feed.
func (c *Cache) providerDueLocked(provider string, state ProviderState, now time.Time) bool {
	if provider == c.secondaryProvider && c.secondaryAccess == secondaryEntitled &&
		providerUnentitled(state.LastAttempt.Status, state.LastAttempt.LastFailure) {
		return true
	}
	return earningsProviderDue(provider, state, now)
}

func earningsProviderDue(provider string, state ProviderState, now time.Time) bool {
	if provider == NasdaqProvider && state.LastAttempt.Status == rpc.EarningsStatusFormatChange &&
		state.LastAttempt.ParserContractVersion != NasdaqParserContract {
		return true
	}
	if provider == NasdaqProvider && state.LastAttempt.Status == rpc.EarningsStatusNoDatePublished &&
		state.LastAttempt.ParserContractVersion == earningsNasdaqParserContractPrevious {
		return true
	}
	if state.LastAttempt.AttemptedAt.IsZero() {
		return true
	}
	if state.LastAttempt.NextAttempt == nil {
		return true
	}
	next := *state.LastAttempt.NextAttempt
	// Older builds stored a day's wait after a WSH answer.
	if at := state.LastAttempt.CompletedAt.Add(wshAnswerRetry); wshAnswered(provider, state.LastAttempt.Status) && at.Before(next) {
		next = at
	}
	return !now.Before(next)
}

// wshAnswered reports a WSH answer that is asked for again after
// wshAnswerRetry: a date, or the verdict that none is published.
func wshAnswered(provider, status string) bool {
	return provider == WSHProvider && (status == rpc.EarningsStatusDate || status == rpc.EarningsStatusNoDatePublished)
}

func canonicalEarningsIdentitySecType(secType string) string {
	switch strings.ToUpper(strings.TrimSpace(secType)) {
	case "STK", "STOCK", "ETF":
		return "STK"
	default:
		return ""
	}
}

func earningsIdentityTargetValid(target RefreshTarget) bool {
	return target.ConID > 0 && canonicalEarningsIdentitySecType(target.SecType) == "STK"
}

func earningsIdentityMatches(state *earningsIdentityState, conID int, secType string) bool {
	if state == nil || conID <= 0 || canonicalEarningsIdentitySecType(secType) != "STK" {
		return false
	}
	attempt := state.LastAttempt
	return attempt.ConID == conID && attempt.SecType == "STK"
}

func earningsIdentityProofMatches(state *earningsIdentityState, conID int, secType string) bool {
	if state == nil || state.LastNotApplicable == nil || conID <= 0 || canonicalEarningsIdentitySecType(secType) != "STK" {
		return false
	}
	proof := state.LastNotApplicable
	return proof.ConID == conID && proof.SecType == "STK"
}

func earningsIdentityDue(state *earningsIdentityState, target RefreshTarget, now time.Time) bool {
	if !earningsIdentityTargetValid(target) {
		return false
	}
	if !earningsIdentityMatches(state, target.ConID, target.SecType) {
		return true
	}
	return state.LastAttempt.NextAttempt == nil || !now.Before(*state.LastAttempt.NextAttempt)
}

func (c *Cache) refresh(ctx context.Context, targets []RefreshTarget) {
	sem := make(chan struct{}, earningsFetchConcurrency)
	var wg sync.WaitGroup
	for _, target := range targets {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			c.RefreshTarget(ctx, target)
		})
	}
	wg.Wait()
}

type earningsCompletedProvider struct {
	provider string
	attempt  ProviderAttempt
	localErr error
}

// RefreshTarget asks the providers that are due for one symbol and waits for
// the commit. If nothing is due it does nothing; a failed commit is logged and
// the result dropped.
func (c *Cache) RefreshTarget(ctx context.Context, target RefreshTarget) {
	sym := strings.ToUpper(strings.TrimSpace(target.Symbol))
	target.Symbol = sym
	target.SecType = canonicalEarningsIdentitySecType(target.SecType)
	c.mu.Lock()
	now := c.clock()
	state := cloneEarningsSymbolState(c.symbols[sym])
	providers := c.providerNamesLocked()
	secondaryProvider, secondaryFetch := c.secondaryProvider, c.secondaryFetch
	identityFetch := c.identityFetch
	providers = slices.DeleteFunc(providers, func(provider string) bool {
		return !c.providerDueLocked(provider, state.Providers[provider], now)
	})
	c.mu.Unlock()

	var completed []earningsCompletedProvider
	for _, provider := range providers {
		attemptedAt := c.clock()
		var result ProviderFetchResult
		var err error
		switch provider {
		case NasdaqProvider:
			result, err = c.fetchNasdaqProvider(ctx, sym)
		case secondaryProvider:
			if access, checkedAt := c.secondaryAccessFor(ctx); access == secondaryNotEntitled {
				// The account holds no subscription, so no request leaves for
				// this name. It records the account's verdict, which the
				// Resolution reads as a feed that does not exist.
				result = TransportFailureResult(rpc.SourceFailureNotEntitled, rpc.SourceFailureStageWSHMetadata, false, checkedAt)
				break
			}
			result, err = secondaryFetch(ctx, sym)
			completedAt := c.clock()
			c.mu.Lock()
			c.noteSecondaryAnswerLocked(normalizeEarningsAttempt(provider, sym, result, attemptedAt, completedAt, state.Providers[provider].LastAttempt))
			c.mu.Unlock()
		default:
			result = TransportFailureResult(rpc.SourceFailureInvalidPayload, rpc.SourceFailureStageAuthorityPersist, false, c.clock())
			err = fmt.Errorf("unsupported earnings provider %q", provider)
		}
		completedAt := c.clock()
		completed = append(completed, earningsCompletedProvider{
			provider: provider,
			attempt:  normalizeEarningsAttempt(provider, sym, result, attemptedAt, completedAt, state.Providers[provider].LastAttempt),
			localErr: err,
		})
	}
	var completedIdentity *earningsIdentityAttempt
	var identityErr error
	retainIdentityProof := false
	if identityFetch != nil && earningsIdentityTargetValid(target) && earningsIdentityDue(state.Identity, target, now) {
		attemptedAt := c.clock()
		result, err := identityFetch(ctx, sym, target.ConID)
		completedAt := c.clock()
		attempt := normalizeEarningsIdentityAttempt(target, result, attemptedAt, completedAt)
		completedIdentity = &attempt
		identityErr = err
		retainIdentityProof = result.RetainProof
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	defer delete(c.inflight, sym)
	if len(completed) == 0 && completedIdentity == nil {
		return
	}
	var observations []corestore.ObservationInput
	identityObservationIndex := -1
	if completedIdentity != nil {
		observation, encodeErr := earningsIdentityObservation(*completedIdentity)
		if encodeErr != nil {
			c.logf("earnings broker identity outcome encode failed")
			return
		}
		identityObservationIndex = 0
		observations = append([]corestore.ObservationInput{observation}, observations...)
	}
	for _, item := range completed {
		// An attempt without a failure record is the provider answering
		// (no_date_published, unsupported_security), not breaking; those
		// verdicts live in the earnings state, so only genuine failures warn.
		if item.localErr == nil || item.attempt.LastFailure == nil {
			continue
		}
		failure := item.attempt.LastFailure
		logf := c.logf
		// An unentitled feed is an account-level verdict the brief already
		// names; the daily retry that only confirms it is not news.
		previous := state.Providers[item.provider].LastAttempt
		if providerUnentitled(previous.Status, previous.LastFailure) && providerUnentitled(item.attempt.Status, failure) {
			logf = c.debugf
		}
		logf("earnings provider %s outcome symbol=%s status=%s code=%s stage=%s retryable=%t cause=%s", item.provider, sym, item.attempt.Status, failure.Code, failure.Stage, failure.Retryable, failureCause(item.localErr))
	}
	if completedIdentity != nil {
		identityCopy := *completedIdentity
		if identityErr != nil {
			code, stage, retryable := "", "", false
			if identityCopy.LastFailure != nil {
				code = identityCopy.LastFailure.Code
				stage = identityCopy.LastFailure.Stage
				retryable = identityCopy.LastFailure.Retryable
			}
			c.logf("earnings broker identity symbol=%s outcome=%s code=%s stage=%s retryable=%t", sym, identityCopy.Outcome, code, stage, retryable)
		}
	}
	decisionAt := c.clock()
	// The events are recorded first: a date the provider published is true
	// whether or not the attempt commits, and recording it again is a no-op,
	// so a failed attempt commit can be retried without losing the print.
	records := earningsEventRecords(sym, completed, c.events[sym], decisionAt)
	if err := c.store.recordEvents(context.WithoutCancel(ctx), records); err != nil {
		c.logf("earnings event authority commit failed")
		c.authorityRetryNotBefore[sym] = c.clock().Add(earningsAuthorityCommitRetry)
		return
	}
	candidate, err := c.store.commitBound(context.WithoutCancel(ctx), observations, decisionAt,
		func(authorityRevision int64, receipts []corestore.ObservationReceipt) (map[string]SymbolState, error) {
			if authorityRevision > 0 && len(receipts) != len(observations) {
				return nil, errors.New("earnings observation receipt count mismatch")
			}
			var identityReceipt *corestore.ObservationReceipt
			if identityObservationIndex >= 0 {
				if authorityRevision <= 0 || len(receipts) <= identityObservationIndex {
					return nil, errors.New("earnings identity observation authority unavailable")
				}
				receipt := receipts[identityObservationIndex]
				expectedDigest := sha256.Sum256(observations[identityObservationIndex].Payload)
				if receipt.ID <= 0 || receipt.PayloadSHA256 != expectedDigest {
					return nil, errors.New("earnings identity observation receipt invalid")
				}
				identityReceipt = &receipt
			}

			// Merge into the newest committed symbol snapshot. Other symbols may
			// have committed while provider calls were in flight; the store revision
			// is global and is intentionally consumed only under this lock.
			candidate := cloneEarningsSymbols(c.symbols)
			symbolState := cloneEarningsSymbolState(candidate[sym])
			if symbolState.Providers == nil {
				symbolState.Providers = map[string]ProviderState{}
			}
			for _, item := range completed {
				providerState := symbolState.Providers[item.provider]
				providerState.LastAttempt = item.attempt
				if item.attempt.Status == rpc.EarningsStatusDate && item.attempt.Entry != nil {
					entry := *item.attempt.Entry
					providerState.LastGood = &entry
				}
				symbolState.Providers[item.provider] = providerState
			}
			if completedIdentity != nil {
				identityCopy := *completedIdentity
				identityState := &earningsIdentityState{LastAttempt: identityCopy}
				switch {
				case identityCopy.Outcome == identityNotApplicable && identityCopy.LastFailure == nil:
					if identityReceipt == nil {
						return nil, errors.New("earnings identity observation receipt missing")
					}
					identityState.LastNotApplicable = &earningsIdentityProof{
						ConID: identityCopy.ConID, SecType: identityCopy.SecType, ObservedAt: identityCopy.CompletedAt,
						AuthorityRevision:    authorityRevision,
						AuthorityFingerprint: earningsIdentityDigestFingerprint(identityReceipt.PayloadSHA256),
						ObservationID:        identityReceipt.ID,
					}
				case retainIdentityProof && identityCopy.LastFailure != nil && earningsIdentityProofMatches(symbolState.Identity, identityCopy.ConID, identityCopy.SecType):
					proof := *symbolState.Identity.LastNotApplicable
					identityState.LastNotApplicable = &proof
				}
				symbolState.Identity = identityState
			}
			symbolState.Resolution = resolveEarningsState(symbolState.Providers, symbolState.Identity, decisionAt)
			symbolState.UpdatedAt = decisionAt
			candidate[sym] = symbolState
			return candidate, nil
		})
	if err != nil {
		// Publishing an uncommitted attempt would make a transient memory result
		// outrun restart authority. SQLite health reports the authority failure.
		c.logf("earnings provider authority commit failed")
		c.authorityRetryNotBefore[sym] = c.clock().Add(earningsAuthorityCommitRetry)
		return
	}
	delete(c.authorityRetryNotBefore, sym)
	c.symbols = candidate
	if len(records) > 0 {
		c.events[sym] = applyEarningsEventRecords(c.events[sym], records)
	}
}

func normalizeEarningsAttempt(provider, symbol string, result ProviderFetchResult, attemptedAt, completedAt time.Time, previous ProviderAttempt) ProviderAttempt {
	status := result.Status
	if !validEarningsProviderStatus(status) {
		status = rpc.EarningsStatusTransportFailure
		result.Entry = Entry{}
		result.Failure = &rpc.SourceFailure{Code: rpc.SourceFailureInvalidPayload, Stage: rpc.SourceFailureStageAuthorityPersist, Retryable: false}
	}
	if completedAt.Before(attemptedAt) {
		completedAt = attemptedAt
	}
	if status == rpc.EarningsStatusDate {
		if result.Entry.ObservedAt.IsZero() {
			result.Entry.ObservedAt = completedAt
		}
		if validateEarningsRowShape(symbol, result.Entry) != nil {
			status = rpc.EarningsStatusFormatChange
			result.Entry = Entry{}
			result.Failure = &rpc.SourceFailure{Code: rpc.SourceFailureInvalidPayload, Stage: earningsProviderDecodeStage(provider), Retryable: false}
		} else if result.Entry.Date < calendarDate(completedAt) {
			status = rpc.EarningsStatusNoDatePublished
			result.Entry = Entry{}
			result.Failure = nil
		}
	}
	if (status == rpc.EarningsStatusFormatChange || status == rpc.EarningsStatusTransportFailure) && result.Failure == nil {
		result.Failure = &rpc.SourceFailure{Code: rpc.SourceFailureInvalidPayload, Stage: earningsProviderDecodeStage(provider), Retryable: false}
	}
	attempt := ProviderAttempt{Status: status, AttemptedAt: attemptedAt, CompletedAt: completedAt}
	if provider == NasdaqProvider {
		attempt.ParserContractVersion = NasdaqParserContract
	}
	if status == rpc.EarningsStatusDate {
		entry := result.Entry
		attempt.Entry = &entry
	} else if result.Failure != nil {
		failure := *result.Failure
		failure.FailedAt = completedAt
		if !validSourceFailure(failure) {
			failure = rpc.SourceFailure{Code: rpc.SourceFailureInvalidPayload, Stage: rpc.SourceFailureStageAuthorityPersist, FailedAt: completedAt, Retryable: false}
		}
		attempt.LastFailure = &failure
	}
	next := earningsNextAttempt(status, attempt.LastFailure, completedAt, previous)
	if wshAnswered(provider, status) {
		next = completedAt.Add(wshAnswerRetry)
	}
	attempt.NextAttempt = &next
	return attempt
}

func normalizeEarningsIdentityAttempt(target RefreshTarget, result IdentityFetchResult, attemptedAt, completedAt time.Time) earningsIdentityAttempt {
	if completedAt.Before(attemptedAt) {
		completedAt = attemptedAt
	}
	outcome := strings.TrimSpace(result.Outcome)
	if !validEarningsIdentityOutcome(outcome) {
		outcome = identityUnknown
		result.Failure = &rpc.SourceFailure{Code: rpc.SourceFailureInvalidPayload, Stage: rpc.SourceFailureStageAuthorityPersist, Retryable: false}
	}
	attempt := earningsIdentityAttempt{
		ConID: target.ConID, SecType: canonicalEarningsIdentitySecType(target.SecType), Outcome: outcome,
		AttemptedAt: attemptedAt, CompletedAt: completedAt,
	}
	if result.Failure != nil {
		failure := *result.Failure
		failure.FailedAt = completedAt
		if !validSourceFailure(failure) {
			failure = rpc.SourceFailure{Code: rpc.SourceFailureInvalidPayload, Stage: rpc.SourceFailureStageAuthorityPersist, FailedAt: completedAt, Retryable: false}
		}
		attempt.LastFailure = &failure
		attempt.Outcome = identityUnknown
	}
	next := completedAt.Add(FreshWindow)
	if attempt.LastFailure != nil && attempt.LastFailure.Stage == rpc.SourceFailureStageWSHContractResolve {
		next = completedAt.Add(contractResolutionRetry)
	}
	attempt.NextAttempt = &next
	return attempt
}

func earningsProviderDecodeStage(provider string) string {
	if provider == WSHProvider {
		return rpc.SourceFailureStageWSHDecode
	}
	return rpc.SourceFailureStageNasdaqSchema
}

// earningsNextAttempt schedules the provider's next read. previous is the
// stored attempt this one replaces, so the backoff survives a restart and
// needs no stored field of its own.
func earningsNextAttempt(status string, failure *rpc.SourceFailure, completedAt time.Time, previous ProviderAttempt) time.Time {
	switch status {
	case rpc.EarningsStatusDate, rpc.EarningsStatusNoDatePublished:
		return completedAt.Add(FreshWindow)
	case rpc.EarningsStatusUnsupportedSecurity:
		return completedAt.Add(earningsTTL)
	case rpc.EarningsStatusFormatChange:
		return completedAt.Add(nonRetryableFailureRetry)
	case rpc.EarningsStatusTransportFailure:
		if failure != nil && !failure.Retryable {
			return completedAt.Add(nonRetryableFailureRetry)
		}
		if failure != nil && failure.Stage == rpc.SourceFailureStageWSHContractResolve {
			return completedAt.Add(contractResolutionRetry)
		}
		return completedAt.Add(earningsRefusalBackoff(previous))
	default:
		return completedAt.Add(earningsFailureRetry)
	}
}

// earningsRefusalBackoff doubles the wait after each retryable refusal in a
// row, on the shared refusal schedule (SourceRefusalBackoff). Any other
// previous outcome starts the streak again.
func earningsRefusalBackoff(previous ProviderAttempt) time.Duration {
	failure := previous.LastFailure
	if previous.Status != rpc.EarningsStatusTransportFailure || failure == nil || !failure.Retryable ||
		failure.Stage == rpc.SourceFailureStageWSHContractResolve || previous.NextAttempt == nil {
		return earningsFailureRetry
	}
	return SourceRefusalBackoff(previous.NextAttempt.Sub(previous.CompletedAt))
}
