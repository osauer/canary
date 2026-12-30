// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

func calendarDate(now time.Time) string {
	loc, err := time.LoadLocation("America/New_York")
	if err == nil {
		now = now.In(loc)
	}
	return now.Format(time.DateOnly)
}

// agreedEntry folds entries for one report into one, and reports false when
// they name different dates or incompatible sessions. The result keeps the
// first known session, is estimated when any entry is, and is as old as the
// oldest. entries must not be empty.
func agreedEntry(entries []Entry) (Entry, bool) {
	chosen := entries[0]
	for _, entry := range entries {
		if entry.Date != chosen.Date || incompatibleEarningsSessions(entry.TimeOfDay, chosen.TimeOfDay) {
			return Entry{}, false
		}
		if chosen.TimeOfDay == "" {
			chosen.TimeOfDay = entry.TimeOfDay
		}
		chosen.Estimated = chosen.Estimated || entry.Estimated
		if entry.ObservedAt.Before(chosen.ObservedAt) {
			chosen.ObservedAt = entry.ObservedAt
		}
	}
	return chosen, true
}

func resolveEarningsProviders(providers map[string]ProviderState, now time.Time) Resolution {
	type candidate struct {
		entry    Entry
		retained bool
	}
	var candidates []candidate
	statuses := map[string]int{}
	for _, state := range providers {
		attempt := state.LastAttempt
		statuses[attempt.Status]++
		switch attempt.Status {
		case rpc.EarningsStatusDate:
			if attempt.Entry != nil && usableEarningsEntry(*attempt.Entry, now) {
				candidates = append(candidates, candidate{entry: *attempt.Entry})
			}
		case rpc.EarningsStatusTransportFailure:
			if state.LastGood != nil && usableEarningsEntry(*state.LastGood, now) {
				candidates = append(candidates, candidate{entry: *state.LastGood, retained: true})
			}
		}
	}
	if len(candidates) > 0 {
		chosen := candidates[0].entry
		stale := false
		for _, candidate := range candidates {
			if candidate.entry.Date != chosen.Date || incompatibleEarningsSessions(candidate.entry.TimeOfDay, chosen.TimeOfDay) {
				return Resolution{Status: rpc.EarningsStatusConflictingSources, Reason: ReasonConflicting}
			}
			if chosen.TimeOfDay == "" {
				chosen.TimeOfDay = candidate.entry.TimeOfDay
			}
			chosen.Estimated = chosen.Estimated || candidate.entry.Estimated
			if candidate.entry.ObservedAt.Before(chosen.ObservedAt) {
				chosen.ObservedAt = candidate.entry.ObservedAt
			}
			stale = stale || candidate.retained || now.Sub(candidate.entry.ObservedAt) > FreshWindow
		}
		reason := reasonSingleSource
		if len(candidates) > 1 {
			reason = earningsReasonConsensus
		} else if candidates[0].retained {
			reason = earningsReasonRetainedLastGood
		}
		return Resolution{Status: rpc.EarningsStatusDate, Reason: reason, Entry: &chosen, Stale: stale}
	}
	if status, ok := earningsNasdaqObservedWithoutSecondOpinion(providers); ok {
		return Resolution{Status: status, Reason: status}
	}

	return resolutionWithoutDate(statuses)
}

// resolutionWithoutDate names why no provider yields a usable date, from the
// count of each provider outcome. The outcome that most needs attention wins.
func resolutionWithoutDate(statuses map[string]int) Resolution {
	if statuses[rpc.EarningsStatusFormatChange] > 0 {
		return Resolution{Status: rpc.EarningsStatusFormatChange, Reason: rpc.EarningsStatusFormatChange}
	}
	if statuses[rpc.EarningsStatusTransportFailure] > 0 {
		return Resolution{Status: rpc.EarningsStatusTransportFailure, Reason: rpc.EarningsStatusTransportFailure}
	}
	if statuses[rpc.EarningsStatusUnsupportedSecurity] > 0 {
		return Resolution{Status: rpc.EarningsStatusUnsupportedSecurity, Reason: rpc.EarningsStatusUnsupportedSecurity}
	}
	if statuses[rpc.EarningsStatusNoDatePublished] > 0 {
		return Resolution{Status: rpc.EarningsStatusNoDatePublished, Reason: rpc.EarningsStatusNoDatePublished}
	}
	if statuses[rpc.EarningsStatusDate] > 0 {
		return Resolution{Status: rpc.EarningsStatusNoDatePublished, Reason: earningsReasonDateElapsed}
	}
	return Resolution{Status: rpc.EarningsStatusTransportFailure, Reason: rpc.EarningsStatusTransportFailure}
}

// earningsNasdaqObservedWithoutSecondOpinion accepts Nasdaq's definitive
// no-date or unsupported verdict when nothing can contradict it: either no
// second provider is configured, or the configured one is permanently
// unusable because the entitlement is not held. An unentitled provider is
// nonexistent and must not influence any decision. A second source that is
// merely down still withholds the verdict — a temporary outage of an entitled
// feed must not be laundered into a definitive answer.
func earningsNasdaqObservedWithoutSecondOpinion(providers map[string]ProviderState) (string, bool) {
	nasdaq, hasNasdaq := providers[NasdaqProvider]
	if !hasNasdaq || (nasdaq.LastAttempt.Status != rpc.EarningsStatusNoDatePublished &&
		nasdaq.LastAttempt.Status != rpc.EarningsStatusUnsupportedSecurity) {
		return "", false
	}
	for name, state := range providers {
		if name == NasdaqProvider {
			continue
		}
		if !providerUnentitled(state.LastAttempt.Status, state.LastAttempt.LastFailure) {
			return "", false
		}
	}
	return nasdaq.LastAttempt.Status, true
}

// providerUnentitled reports the one permanently-unusable provider
// state: a non-retryable entitlement refusal. This is the single shared
// definition — the daemon's resolution ladder and the rulebook's source health
// must agree on what "we do not hold this feed" looks like.
func providerUnentitled(status string, failure *rpc.SourceFailure) bool {
	return status == rpc.EarningsStatusTransportFailure && failure != nil &&
		failure.Code == rpc.SourceFailureNotEntitled && !failure.Retryable &&
		(failure.Stage == rpc.SourceFailureStageWSHMetadata || failure.Stage == rpc.SourceFailureStageWSHEvent)
}

func resolveLiveEarningsState(providers map[string]ProviderState, identity *earningsIdentityState, now time.Time) Resolution {
	providerResolution := resolveLiveEarningsProviders(providers, now)
	if !usableEarningsNotApplicable(identity, now) {
		return providerResolution
	}
	if providerResolution.Status == rpc.EarningsStatusDate || providerResolution.Status == rpc.EarningsStatusConflictingSources {
		return Resolution{Status: rpc.EarningsStatusConflictingSources, Reason: ReasonConflicting}
	}
	return Resolution{Status: rpc.EarningsStatusNotApplicable, Reason: ReasonBrokerNonIssuer}
}

// resolveLiveEarningsProviders computes the served cross-provider verdict at
// read time without altering the persisted V4 Resolution invariant checked on
// daemon.db load. A stale (>24h) retained LastGood from a refusing peer may
// neither mark a live provider's current date stale nor conflict with an
// updated live date, while a same-day (<=24h) disagreement still fails closed.
func resolveLiveEarningsProviders(providers map[string]ProviderState, now time.Time) Resolution {
	names := make([]string, 0, len(providers))
	for name := range providers {
		names = append(names, name)
	}
	sort.Strings(names)

	var live, retained []Entry
	statuses := map[string]int{}
	for _, name := range names {
		state := providers[name]
		attempt := state.LastAttempt
		statuses[attempt.Status]++
		switch attempt.Status {
		case rpc.EarningsStatusDate:
			if attempt.Entry != nil && usableEarningsEntry(*attempt.Entry, now) {
				live = append(live, *attempt.Entry)
			}
		case rpc.EarningsStatusTransportFailure:
			if state.LastGood != nil && usableEarningsEntry(*state.LastGood, now) {
				retained = append(retained, *state.LastGood)
			}
		}
	}
	if len(live) > 0 {
		chosen, ok := agreedEntry(live)
		if !ok {
			return Resolution{Status: rpc.EarningsStatusConflictingSources, Reason: ReasonConflicting}
		}
		stale := slices.ContainsFunc(live, func(entry Entry) bool { return now.Sub(entry.ObservedAt) > FreshWindow })
		for _, entry := range retained {
			if !now.Before(entry.ObservedAt) && now.Sub(entry.ObservedAt) <= FreshWindow {
				if entry.Date != chosen.Date || incompatibleEarningsSessions(entry.TimeOfDay, chosen.TimeOfDay) {
					return Resolution{Status: rpc.EarningsStatusConflictingSources, Reason: ReasonConflicting}
				}
			}
		}
		reason := reasonSingleSource
		if len(live) > 1 {
			reason = earningsReasonConsensus
		}
		return Resolution{Status: rpc.EarningsStatusDate, Reason: reason, Entry: &chosen, Stale: stale}
	}
	if status, ok := earningsLiveDefinitiveWithoutContradiction(providers, names, now); ok {
		return Resolution{Status: status, Reason: status}
	}
	if len(retained) > 0 {
		chosen, ok := agreedEntry(retained)
		if !ok {
			return Resolution{Status: rpc.EarningsStatusConflictingSources, Reason: ReasonConflicting}
		}
		// The oldest observation decides. One unanswered request does not age a
		// date that was read within the day.
		stale := now.Before(chosen.ObservedAt) || now.Sub(chosen.ObservedAt) > FreshWindow
		return Resolution{Status: rpc.EarningsStatusDate, Reason: earningsReasonRetainedLastGood, Entry: &chosen, Stale: stale}
	}
	return resolutionWithoutDate(statuses)
}

func earningsLiveDefinitiveWithoutContradiction(providers map[string]ProviderState, names []string, now time.Time) (string, bool) {
	verdict := ""
	for _, name := range names {
		status := providers[name].LastAttempt.Status
		if status != rpc.EarningsStatusNoDatePublished && status != rpc.EarningsStatusUnsupportedSecurity {
			continue
		}
		if verdict == "" || status == rpc.EarningsStatusUnsupportedSecurity {
			verdict = status
		}
	}
	if verdict == "" {
		return "", false
	}
	for _, name := range names {
		state := providers[name]
		status := state.LastAttempt.Status
		if status == rpc.EarningsStatusNoDatePublished || status == rpc.EarningsStatusUnsupportedSecurity {
			continue
		}
		if providerUnentitled(status, state.LastAttempt.LastFailure) || earningsProviderSustainedFailure(state, now) {
			continue
		}
		return "", false
	}
	return verdict, true
}

func earningsProviderSustainedFailure(state ProviderState, now time.Time) bool {
	attempt := state.LastAttempt
	if attempt.Status != rpc.EarningsStatusTransportFailure && attempt.Status != rpc.EarningsStatusFormatChange {
		return false
	}
	if state.LastGood != nil && usableEarningsEntry(*state.LastGood, now) && !now.Before(state.LastGood.ObservedAt) && now.Sub(state.LastGood.ObservedAt) <= FreshWindow {
		return false
	}
	if state.LastGood != nil && !state.LastGood.ObservedAt.IsZero() && now.Sub(state.LastGood.ObservedAt) > FreshWindow {
		return true
	}
	if attempt.LastFailure == nil {
		return false
	}
	if !attempt.LastFailure.Retryable {
		return true
	}
	if attempt.NextAttempt == nil || attempt.CompletedAt.IsZero() {
		return false
	}
	return attempt.NextAttempt.Sub(attempt.CompletedAt) >= SourceRefusalRetryMax
}

func resolveEarningsState(providers map[string]ProviderState, identity *earningsIdentityState, now time.Time) Resolution {
	providerResolution := resolveEarningsProviders(providers, now)
	if !usableEarningsNotApplicable(identity, now) {
		return providerResolution
	}
	if providerResolution.Status == rpc.EarningsStatusDate || providerResolution.Status == rpc.EarningsStatusConflictingSources {
		return Resolution{Status: rpc.EarningsStatusConflictingSources, Reason: ReasonConflicting}
	}
	return Resolution{Status: rpc.EarningsStatusNotApplicable, Reason: ReasonBrokerNonIssuer}
}

func usableEarningsNotApplicable(identity *earningsIdentityState, now time.Time) bool {
	if identity == nil || identity.LastNotApplicable == nil {
		return false
	}
	proof := identity.LastNotApplicable
	return proof.ConID > 0 && proof.SecType == "STK" && !proof.ObservedAt.IsZero() && !now.Before(proof.ObservedAt) &&
		proof.AuthorityRevision > 0 && stateio.ValidSHA256Fingerprint(proof.AuthorityFingerprint) && proof.ObservationID > 0
}

func usableEarningsEntry(entry Entry, now time.Time) bool {
	if entry.ObservedAt.IsZero() || now.Before(entry.ObservedAt) || now.Sub(entry.ObservedAt) > earningsTTL {
		return false
	}
	return entry.Date >= calendarDate(now)
}

func incompatibleEarningsSessions(a, b string) bool {
	return a != "" && b != "" && a != b
}

func projectEarningsProviders(providers map[string]ProviderState) []rpc.EarningsProviderInfo {
	names := make([]string, 0, len(providers))
	for provider := range providers {
		names = append(names, provider)
	}
	sort.Strings(names)
	out := make([]rpc.EarningsProviderInfo, 0, len(names))
	for _, provider := range names {
		state := providers[provider]
		attempt := state.LastAttempt
		info := rpc.EarningsProviderInfo{
			Provider: provider, Status: attempt.Status, AttemptedAt: attempt.AttemptedAt,
			NextAttempt: cloneTimePointer(attempt.NextAttempt), LastFailure: cloneEarningsSourceFailure(attempt.LastFailure),
		}
		if attempt.Entry != nil {
			info.Date = attempt.Entry.Date
			info.TimeOfDay = attempt.Entry.TimeOfDay
			info.Estimated = attempt.Entry.Estimated
			info.ObservedAt = attempt.Entry.ObservedAt
		}
		if state.LastGood != nil {
			info.LastGoodDate = state.LastGood.Date
		}
		out = append(out, info)
	}
	return out
}

func projectEarningsIdentity(symbol string, identity *earningsIdentityState, now time.Time) *rpc.EarningsIdentityInfo {
	if identity == nil {
		return nil
	}
	attempt := identity.LastAttempt
	info := &rpc.EarningsIdentityInfo{
		Outcome: attempt.Outcome, NotApplicable: usableEarningsNotApplicable(identity, now), AttemptedAt: attempt.AttemptedAt,
		NextAttempt: cloneTimePointer(attempt.NextAttempt), LastFailure: cloneEarningsSourceFailure(attempt.LastFailure),
	}
	if info.NotApplicable {
		proof := identity.LastNotApplicable
		info.ProofObservedAt = proof.ObservedAt
		info.AuthorityRevision = proof.AuthorityRevision
		info.AuthorityFingerprint = proof.AuthorityFingerprint
		info.ObservationID = opaqueEarningsIdentityObservationID(proof.ObservationID, proof.AuthorityFingerprint)
		info.ProofOutcome = rpc.EarningsStatusNotApplicable
		info.AuthorityBinding = rpc.BuildEarningsIdentityAuthorityBinding(symbol, *info)
	}
	return info
}

func earningsIdentityObservation(attempt earningsIdentityAttempt) (corestore.ObservationInput, error) {
	payload, err := json.Marshal(earningsIdentityObservationPayload{Version: earningsIdentityObservationVersion, Attempt: attempt})
	if err != nil {
		return corestore.ObservationInput{}, fmt.Errorf("encode earnings identity observation: %w", err)
	}
	metadata, err := json.Marshal(struct {
		Version int    `json:"version"`
		Outcome string `json:"outcome"`
	}{earningsIdentityObservationVersion, attempt.Outcome})
	if err != nil {
		return corestore.ObservationInput{}, fmt.Errorf("encode earnings identity metadata: %w", err)
	}
	return corestore.ObservationInput{
		ScopeKey: AuthorityScope, Source: earningsIdentityObservationSource,
		Kind: earningsIdentityObservationKind, ObservedAt: attempt.CompletedAt,
		ContentType: "application/json", Payload: payload, MetadataJSON: metadata, DecisionEligible: true,
	}, nil
}

func earningsIdentityDigestFingerprint(digest [sha256.Size]byte) string {
	return "sha256:" + hex.EncodeToString(digest[:])
}

func opaqueEarningsIdentityObservationID(id int64, fingerprint string) string {
	if id <= 0 || !stateio.ValidSHA256Fingerprint(fingerprint) {
		return ""
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%s:%d:%s", earningsIdentityObservationKind, id, fingerprint))
	return "oid:sha256:" + hex.EncodeToString(sum[:])
}

// validOpaqueIdentityObservationID reports whether value is a well-formed
// observation ID.
func validOpaqueIdentityObservationID(value string) bool {
	const prefix = "oid:sha256:"
	if !strings.HasPrefix(value, prefix) || len(value) != len(prefix)+sha256.Size*2 {
		return false
	}
	raw := value[len(prefix):]
	decoded, err := hex.DecodeString(raw)
	return err == nil && len(decoded) == sha256.Size && hex.EncodeToString(decoded) == raw
}

func validEarningsProviderStatus(status string) bool {
	switch status {
	case rpc.EarningsStatusDate, rpc.EarningsStatusNoDatePublished,
		rpc.EarningsStatusUnsupportedSecurity, rpc.EarningsStatusFormatChange,
		rpc.EarningsStatusTransportFailure:
		return true
	default:
		return false
	}
}

func validEarningsIdentityOutcome(outcome string) bool {
	switch outcome {
	case identityNotApplicable, identityIssuer, identityUnknown:
		return true
	default:
		return false
	}
}

// validSourceFailure reports whether failure is typed and dated.
func validSourceFailure(failure rpc.SourceFailure) bool {
	return rpc.ValidSourceFailure(&failure) && !failure.FailedAt.IsZero()
}
