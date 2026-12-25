// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/xdgcache"
)

type earningsStore struct {
	dir       string
	authority *corestore.Store
	revision  int64
}

// useCoreStore returns the stored symbols without the answers dated after now,
// and counts the symbols that concerned.
func (s *earningsStore) useCoreStore(store *corestore.Store, now time.Time) (loaded map[string]SymbolState, fromFuture int, err error) {
	if s == nil {
		return nil, 0, errors.New("earnings store: nil store")
	}
	doc, ok, err := store.GetStateDocument(context.Background(), AuthorityScope, earningsStateKind)
	if err != nil {
		return nil, 0, fmt.Errorf("read earnings authority: %w", err)
	}
	loaded = map[string]SymbolState{}
	if !ok {
		raw, err := json.Marshal(earningsPersistEnvelope{Version: earningsPersistVersion, Symbols: loaded})
		if err != nil {
			return nil, 0, fmt.Errorf("encode initial earnings authority: %w", err)
		}
		doc, err = store.CompareAndSwapStateDocument(context.Background(), corestore.StateDocumentCAS{
			ScopeKey: AuthorityScope, Kind: earningsStateKind, JSON: raw,
		})
		if err != nil {
			return nil, 0, fmt.Errorf("initialize earnings authority: %w", err)
		}
	} else {
		if err := rejectDuplicateJSONKeys(doc.JSON); err != nil {
			return nil, 0, fmt.Errorf("decode earnings authority header: %w", err)
		}
		var header struct {
			Version int `json:"version"`
		}
		if err := json.Unmarshal(doc.JSON, &header); err != nil {
			return nil, 0, fmt.Errorf("decode earnings authority header: %w", err)
		}
		switch header.Version {
		case earningsLegacyVersion:
			legacy, future, err := decodeEarningsEnvelopeV1(doc.JSON, now, true)
			if err != nil {
				return nil, 0, fmt.Errorf("decode earnings authority v1: %w", err)
			}
			loaded, fromFuture = migrateEarningsV1(legacy, now), future
			if doc, err = persistMigratedEarnings(store, doc.Revision, loaded); err != nil {
				return nil, 0, err
			}
		case earningsPreviousPersistVersion:
			loaded, fromFuture, err = decodeEarningsEnvelopeV2(doc.JSON, now)
			if err != nil {
				return nil, 0, fmt.Errorf("decode earnings authority v2: %w", err)
			}
			if doc, err = persistMigratedEarnings(store, doc.Revision, loaded); err != nil {
				return nil, 0, err
			}
		case earningsIdentityPersistVersion:
			loaded, fromFuture, err = decodeEarningsEnvelopeV3(doc.JSON, now)
			if err != nil {
				return nil, 0, fmt.Errorf("decode earnings authority v3: %w", err)
			}
			if doc, err = persistMigratedEarnings(store, doc.Revision, loaded); err != nil {
				return nil, 0, err
			}
		case earningsPersistVersion:
			loaded, fromFuture, err = decodeEarningsEnvelopeV4(doc.JSON, now)
			if err != nil {
				return nil, 0, fmt.Errorf("decode earnings authority v4: %w", err)
			}
		default:
			return nil, 0, fmt.Errorf("decode earnings authority: unsupported version %d", header.Version)
		}
	}
	if err := validateEarningsIdentityProofObservations(context.Background(), store, loaded, doc.Revision); err != nil {
		return nil, 0, fmt.Errorf("validate earnings identity observation authority: %w", err)
	}
	s.authority = store
	s.revision = doc.Revision
	return loaded, fromFuture, nil
}

// persistMigratedEarnings writes symbols read from an older envelope back in
// the current one, over exactly the revision they were read from.
func persistMigratedEarnings(store *corestore.Store, revision int64, symbols map[string]SymbolState) (corestore.StateDocument, error) {
	raw, err := json.Marshal(earningsPersistEnvelope{Version: earningsPersistVersion, Symbols: symbols})
	if err != nil {
		return corestore.StateDocument{}, fmt.Errorf("encode migrated earnings authority: %w", err)
	}
	doc, err := store.CompareAndSwapStateDocument(context.Background(), corestore.StateDocumentCAS{
		ScopeKey: AuthorityScope, Kind: earningsStateKind,
		ExpectedRevision: revision, JSON: raw,
	})
	if err != nil {
		return corestore.StateDocument{}, fmt.Errorf("persist migrated earnings authority: %w", err)
	}
	return doc, nil
}

// loadEvents reads the kept events by symbol from the authority; a cache
// without one (tests, tools) keeps events in memory only.
func (s *earningsStore) loadEvents(ctx context.Context) (map[string][]Event, error) {
	out := map[string][]Event{}
	if s == nil || s.authority == nil {
		return out, nil
	}
	rows, err := s.authority.ListEarningsEvents(ctx)
	if err != nil {
		return nil, fmt.Errorf("read earnings events: %w", err)
	}
	for _, row := range rows {
		out[row.Symbol] = append(out[row.Symbol], Event{
			Date: row.Date, Source: row.Source, TimeOfDay: row.TimeOfDay, Estimated: row.Estimated,
			FirstSeen: row.FirstSeen, LastSeen: row.LastSeen, WithdrawnAt: CloneTimePointer(row.WithdrawnAt),
		})
	}
	return out, nil
}

func (s *earningsStore) recordEvents(ctx context.Context, records []corestore.EarningsEventRecord) error {
	if s == nil || s.authority == nil || len(records) == 0 {
		return nil
	}
	return s.authority.RecordEarningsEvents(ctx, records)
}

func (s *earningsStore) commitBound(
	ctx context.Context,
	observations []corestore.ObservationInput,
	now time.Time,
	build func(authorityRevision int64, receipts []corestore.ObservationReceipt) (map[string]SymbolState, error),
) (map[string]SymbolState, error) {
	if s == nil {
		return nil, errors.New("earnings store: nil store")
	}
	if build == nil {
		return nil, errors.New("earnings state builder is required")
	}
	if s.authority == nil {
		candidate, err := build(0, nil)
		if err != nil {
			return nil, err
		}
		if err := validateEarningsSymbols(candidate, now); err != nil {
			return nil, err
		}
		if err := s.save(resolvedEarningsEntries(candidate, now)); err != nil {
			return nil, err
		}
		return candidate, nil
	}
	if len(observations) == 0 {
		candidate, err := build(s.revision+1, nil)
		if err != nil {
			return nil, err
		}
		if err := validateEarningsSymbols(candidate, now); err != nil {
			return nil, err
		}
		payload, err := json.Marshal(earningsPersistEnvelope{Version: earningsPersistVersion, Symbols: candidate})
		if err != nil {
			return nil, fmt.Errorf("encode earnings authority: %w", err)
		}
		saved, err := s.authority.CompareAndSwapStateDocument(ctx, corestore.StateDocumentCAS{
			ScopeKey: AuthorityScope, Kind: earningsStateKind,
			ExpectedRevision: s.revision, JSON: payload,
		})
		if err != nil {
			return nil, fmt.Errorf("commit earnings authority: %w", err)
		}
		s.revision = saved.Revision
		return candidate, nil
	}
	update := corestore.StateDocumentCAS{
		ScopeKey: AuthorityScope, Kind: earningsStateKind,
		ExpectedRevision: s.revision,
	}
	var candidate map[string]SymbolState
	saved, _, err := s.authority.CompareAndSwapStateDocumentWithBoundObservations(ctx, update, observations,
		func(authorityRevision int64, receipts []corestore.ObservationReceipt) ([]byte, error) {
			var buildErr error
			candidate, buildErr = build(authorityRevision, receipts)
			if buildErr != nil {
				return nil, buildErr
			}
			if err := validateEarningsSymbols(candidate, now); err != nil {
				return nil, err
			}
			payload, err := json.Marshal(earningsPersistEnvelope{Version: earningsPersistVersion, Symbols: candidate})
			if err != nil {
				return nil, fmt.Errorf("encode earnings authority: %w", err)
			}
			return payload, nil
		})
	if err != nil {
		return nil, fmt.Errorf("commit earnings authority: %w", err)
	}
	s.revision = saved.Revision
	return candidate, nil
}

func decodeEarningsEnvelopeV1(data []byte, now time.Time, strict bool) (entries map[string]Entry, fromFuture int, err error) {
	var env earningsPersistEnvelopeV1
	if strict {
		if err := rejectDuplicateJSONKeys(data); err != nil {
			return nil, 0, fmt.Errorf("decode earnings cache: %w", err)
		}
		err = stateio.DecodeStrictJSON(data, &env)
	} else {
		err = json.Unmarshal(data, &env)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("decode earnings cache: %w", err)
	}
	if env.Version != earningsLegacyVersion {
		if strict {
			return nil, 0, fmt.Errorf("invalid earnings version %d", env.Version)
		}
		return nil, 0, nil
	}
	if strict && env.Entries == nil {
		return nil, 0, errors.New("earnings authority has no entries map")
	}
	entries = make(map[string]Entry, len(env.Entries))
	for sym, entry := range env.Entries {
		if err := validateEarningsRowShape(sym, entry); err != nil {
			if strict {
				return nil, 0, err
			}
			continue
		}
		if entry.ObservedAt.After(now) {
			fromFuture++
			continue
		}
		if now.Sub(entry.ObservedAt) <= earningsTTL {
			entries[strings.ToUpper(sym)] = entry
		}
	}
	return entries, fromFuture, nil
}

func decodeEarningsEnvelopeV2(data []byte, now time.Time) (symbols map[string]SymbolState, fromFuture int, err error) {
	var env earningsPersistEnvelopeV2
	if err := rejectDuplicateJSONKeys(data); err != nil {
		return nil, 0, fmt.Errorf("decode earnings authority: %w", err)
	}
	if err := stateio.DecodeStrictJSON(data, &env); err != nil {
		return nil, 0, fmt.Errorf("decode earnings authority: %w", err)
	}
	if env.Version != earningsPreviousPersistVersion {
		return nil, 0, fmt.Errorf("invalid earnings version %d", env.Version)
	}
	if env.Symbols == nil {
		return nil, 0, errors.New("earnings authority has no symbols map")
	}
	converted := make(map[string]SymbolState, len(env.Symbols))
	for symbol, state := range env.Symbols {
		converted[symbol] = SymbolState{
			Resolution: state.Resolution, Providers: migrateEarningsProviderStates(state.Providers), UpdatedAt: state.UpdatedAt,
		}
	}
	if err := validateEarningsSymbols(converted, stateio.EndOfTime); err != nil {
		return nil, 0, err
	}
	fromFuture = dropFutureEarnings(converted, now)
	return cloneEarningsSymbols(converted), fromFuture, nil
}

func decodeEarningsEnvelopeV3(data []byte, now time.Time) (symbols map[string]SymbolState, fromFuture int, err error) {
	var env earningsPersistEnvelopeV3
	if err := rejectDuplicateJSONKeys(data); err != nil {
		return nil, 0, fmt.Errorf("decode earnings authority: %w", err)
	}
	if err := stateio.DecodeStrictJSON(data, &env); err != nil {
		return nil, 0, fmt.Errorf("decode earnings authority: %w", err)
	}
	if env.Version != earningsIdentityPersistVersion {
		return nil, 0, fmt.Errorf("invalid earnings version %d", env.Version)
	}
	if env.Symbols == nil {
		return nil, 0, errors.New("earnings authority has no symbols map")
	}
	converted := make(map[string]SymbolState, len(env.Symbols))
	for symbol, state := range env.Symbols {
		converted[symbol] = SymbolState{
			Resolution: state.Resolution, Providers: migrateEarningsProviderStates(state.Providers),
			Identity: state.Identity, UpdatedAt: state.UpdatedAt,
		}
	}
	if err := validateEarningsSymbols(converted, stateio.EndOfTime); err != nil {
		return nil, 0, err
	}
	fromFuture = dropFutureEarnings(converted, now)
	return cloneEarningsSymbols(converted), fromFuture, nil
}

func decodeEarningsEnvelopeV4(data []byte, now time.Time) (symbols map[string]SymbolState, fromFuture int, err error) {
	var env earningsPersistEnvelope
	if err := rejectDuplicateJSONKeys(data); err != nil {
		return nil, 0, fmt.Errorf("decode earnings authority: %w", err)
	}
	if err := stateio.DecodeStrictJSON(data, &env); err != nil {
		return nil, 0, fmt.Errorf("decode earnings authority: %w", err)
	}
	if env.Version != earningsPersistVersion {
		return nil, 0, fmt.Errorf("invalid earnings version %d", env.Version)
	}
	if env.Symbols == nil {
		return nil, 0, errors.New("earnings authority has no symbols map")
	}
	if err := validateEarningsSymbols(env.Symbols, stateio.EndOfTime); err != nil {
		return nil, 0, err
	}
	fromFuture = dropFutureEarnings(env.Symbols, now)
	return cloneEarningsSymbols(env.Symbols), fromFuture, nil
}

// dropFutureEarnings removes from validated symbols the answers dated after
// now, which a clock set back leaves behind, and resolves what is left again.
// The provider that lost its answer stays, as one that has given none and is
// due at once: without it, the other provider's "no date" would read as the
// verdict of the only source. A provider's failure from the future is dated now
// and keeps its full wait: when it happened is unknown, and a source that
// refused must not be asked sooner for that. It returns the number of symbols
// changed.
func dropFutureEarnings(symbols map[string]SymbolState, now time.Time) int {
	changed := 0
	for symbol, state := range symbols {
		future := state.UpdatedAt.After(now)
		var newest time.Time
		for provider, ps := range state.Providers {
			if ps.LastGood != nil && ps.LastGood.ObservedAt.After(now) {
				ps.LastGood, future = nil, true
			}
			attempt := &ps.LastAttempt
			if attempt.CompletedAt.After(now) {
				wait := attempt.NextAttempt.Sub(attempt.CompletedAt)
				if attempt.LastFailure == nil {
					stage := rpc.SourceFailureStageNasdaqRequest
					if provider == WSHProvider {
						stage = rpc.SourceFailureStageWSHEvent
					}
					attempt.Status, attempt.Entry = rpc.EarningsStatusTransportFailure, nil
					attempt.LastFailure = &rpc.SourceFailure{Code: rpc.SourceFailureNoData, Stage: stage, Retryable: true}
					ps.LastGood, wait = nil, 0
				}
				attempt.NextAttempt = new(now.Add(wait))
				attempt.AttemptedAt, attempt.CompletedAt, attempt.LastFailure.FailedAt = now, now, now
			}
			state.Providers[provider] = ps
			if attempt.CompletedAt.After(newest) {
				newest = attempt.CompletedAt
			}
		}
		if !future {
			continue // a valid state is never older than its attempts
		}
		changed++
		if state.Identity != nil {
			if at := state.Identity.LastAttempt.CompletedAt; at.After(now) {
				state.Identity = nil
			} else if at.After(newest) {
				newest = at
			}
		}
		if newest.IsZero() {
			delete(symbols, symbol)
			continue
		}
		state.UpdatedAt = newest
		state.Resolution = resolveEarningsState(state.Providers, state.Identity, newest)
		symbols[symbol] = state
	}
	return changed
}

func migrateEarningsProviderStates(legacy map[string]earningsProviderStateLegacy) map[string]ProviderState {
	if legacy == nil {
		return nil
	}
	providers := make(map[string]ProviderState, len(legacy))
	for provider, state := range legacy {
		attempt := state.LastAttempt
		converted := ProviderAttempt{
			Status: attempt.Status, Entry: attempt.Entry, AttemptedAt: attempt.AttemptedAt,
			CompletedAt: attempt.CompletedAt, NextAttempt: attempt.NextAttempt, LastFailure: attempt.LastFailure,
		}
		if provider == NasdaqProvider && attempt.Status == rpc.EarningsStatusFormatChange {
			converted.ParserContractVersion = earningsNasdaqParserContractLegacy
		}
		providers[provider] = ProviderState{LastAttempt: converted, LastGood: state.LastGood}
	}
	return providers
}

var errInvalidEarningsIdentityObservation = errors.New("invalid retained earnings identity observation")

func validateEarningsIdentityProofObservations(ctx context.Context, store *corestore.Store, symbols map[string]SymbolState, stateRevision int64) error {
	for _, state := range symbols {
		if state.Identity == nil || state.Identity.LastNotApplicable == nil {
			continue
		}
		proof := state.Identity.LastNotApplicable
		if store == nil || proof.AuthorityRevision <= 0 || proof.AuthorityRevision > stateRevision || proof.ObservationID <= 0 {
			return errInvalidEarningsIdentityObservation
		}
		observation, found, err := store.ExactDecisionEligibleObservation(ctx, proof.ObservationID,
			AuthorityScope, earningsIdentityObservationSource, earningsIdentityObservationKind, proof.ObservedAt)
		if err != nil {
			return fmt.Errorf("%w: authority read failed", errInvalidEarningsIdentityObservation)
		}
		if !found || observation.ID != proof.ObservationID ||
			!validEarningsIdentityProofObservation(*state.Identity, *proof, observation) {
			return errInvalidEarningsIdentityObservation
		}
	}
	return nil
}

func validEarningsIdentityProofObservation(state earningsIdentityState, proof earningsIdentityProof, observation corestore.Observation) bool {
	if observation.ID != proof.ObservationID || observation.ScopeKey != AuthorityScope ||
		observation.Source != earningsIdentityObservationSource || observation.Kind != earningsIdentityObservationKind ||
		observation.ContentType != "application/json" || !observation.DecisionEligible ||
		!observation.ObservedAt.Equal(proof.ObservedAt) {
		return false
	}
	payloadDigest := sha256.Sum256(observation.Payload)
	if payloadDigest != observation.PayloadSHA256 || earningsIdentityDigestFingerprint(observation.PayloadSHA256) != proof.AuthorityFingerprint {
		return false
	}
	var payload earningsIdentityObservationPayload
	if stateio.DecodeStrictJSON(observation.Payload, &payload) != nil || payload.Version != earningsIdentityObservationVersion {
		return false
	}
	attempt := payload.Attempt
	if attempt.ConID != proof.ConID || attempt.SecType != "STK" || attempt.Outcome != IdentityNotApplicable ||
		attempt.AttemptedAt.IsZero() || attempt.CompletedAt.IsZero() || attempt.CompletedAt.Before(attempt.AttemptedAt) ||
		!attempt.CompletedAt.Equal(proof.ObservedAt) || attempt.LastFailure != nil || attempt.NextAttempt == nil ||
		!attempt.NextAttempt.Equal(attempt.CompletedAt.Add(FreshWindow)) {
		return false
	}
	if state.LastAttempt.LastFailure == nil && !sameEarningsIdentityProofAttempt(state.LastAttempt, attempt) {
		return false
	}
	return true
}

func sameEarningsIdentityProofAttempt(a, b earningsIdentityAttempt) bool {
	return a.ConID == b.ConID && a.SecType == b.SecType && a.Outcome == b.Outcome &&
		a.AttemptedAt.Equal(b.AttemptedAt) && a.CompletedAt.Equal(b.CompletedAt) &&
		a.NextAttempt != nil && b.NextAttempt != nil && a.NextAttempt.Equal(*b.NextAttempt) &&
		a.LastFailure == nil && b.LastFailure == nil
}

func validateEarningsSymbols(symbols map[string]SymbolState, now time.Time) error {
	for symbol, state := range symbols {
		canonical := strings.ToUpper(strings.TrimSpace(symbol))
		if canonical == "" || canonical != symbol || state.Providers == nil || state.UpdatedAt.IsZero() || now.Before(state.UpdatedAt) {
			return errors.New("invalid earnings symbol state")
		}
		if !validAggregateEarningsStatus(state.Resolution.Status) {
			return errors.New("invalid earnings resolution")
		}
		recomputed := resolveEarningsState(state.Providers, state.Identity, state.UpdatedAt)
		if !sameEarningsResolution(state.Resolution, recomputed) {
			if !legacyWSHNotEntitledAggregate(state.Resolution, state.Providers, recomputed) {
				return errors.New("inconsistent earnings resolution")
			}
			state.Resolution = recomputed
			symbols[symbol] = state
		}
		if state.Resolution.Status == rpc.EarningsStatusDate {
			if state.Resolution.Entry == nil || validateEarningsRowShape(symbol, *state.Resolution.Entry) != nil {
				return errors.New("invalid earnings resolution date")
			}
		} else if state.Resolution.Entry != nil {
			return errors.New("unresolved earnings state carries a date")
		}
		for provider, providerState := range state.Providers {
			if provider != NasdaqProvider && provider != WSHProvider {
				return errors.New("invalid earnings provider")
			}
			if err := validateEarningsProviderState(symbol, provider, providerState, now); err != nil {
				return err
			}
			if state.UpdatedAt.Before(providerState.LastAttempt.CompletedAt) {
				return errors.New("earnings resolution predates provider attempt")
			}
		}
		if state.Identity != nil {
			if err := validateEarningsIdentityState(*state.Identity, now); err != nil {
				return err
			}
			if state.UpdatedAt.Before(state.Identity.LastAttempt.CompletedAt) {
				return errors.New("earnings resolution predates identity attempt")
			}
		}
	}
	return nil
}

func legacyWSHNotEntitledAggregate(stored Resolution, providers map[string]ProviderState, recomputed Resolution) bool {
	observed, exact := earningsNasdaqObservedWithoutSecondOpinion(providers)
	return stored.Status == rpc.EarningsStatusTransportFailure && stored.Reason == rpc.EarningsStatusTransportFailure &&
		stored.Entry == nil && !stored.Stale && exact && recomputed.Status == observed &&
		(observed == rpc.EarningsStatusNoDatePublished || observed == rpc.EarningsStatusUnsupportedSecurity)
}

func validAggregateEarningsStatus(status string) bool {
	return validEarningsProviderStatus(status) || status == rpc.EarningsStatusConflictingSources || status == rpc.EarningsStatusNotApplicable
}

func sameEarningsResolution(a, b Resolution) bool {
	if a.Status != b.Status || a.Reason != b.Reason || a.Stale != b.Stale {
		return false
	}
	if a.Entry == nil || b.Entry == nil {
		return a.Entry == nil && b.Entry == nil
	}
	return *a.Entry == *b.Entry
}

func validateEarningsProviderState(symbol, provider string, state ProviderState, now time.Time) error {
	attempt := state.LastAttempt
	if !validEarningsProviderStatus(attempt.Status) || attempt.AttemptedAt.IsZero() || attempt.CompletedAt.IsZero() || attempt.CompletedAt.Before(attempt.AttemptedAt) || now.Before(attempt.CompletedAt) {
		return errors.New("invalid earnings provider attempt")
	}
	if provider == NasdaqProvider {
		if !validNasdaqParserContract(attempt.Status, attempt.ParserContractVersion) {
			return errors.New("invalid earnings Nasdaq parser contract")
		}
	} else if attempt.ParserContractVersion != 0 {
		return errors.New("unexpected earnings parser contract")
	}
	if attempt.NextAttempt == nil || attempt.NextAttempt.Before(attempt.CompletedAt) {
		return errors.New("invalid earnings provider retry")
	}
	if attempt.Status == rpc.EarningsStatusDate {
		if attempt.Entry == nil || validateEarningsRowShape(symbol, *attempt.Entry) != nil || attempt.LastFailure != nil {
			return errors.New("invalid earnings provider date")
		}
	} else if attempt.Entry != nil {
		return errors.New("unresolved earnings provider attempt carries a date")
	}
	if attempt.Status == rpc.EarningsStatusTransportFailure || attempt.Status == rpc.EarningsStatusFormatChange {
		if attempt.LastFailure == nil || !ValidSourceFailure(*attempt.LastFailure) || !attempt.LastFailure.FailedAt.Equal(attempt.CompletedAt) {
			return errors.New("invalid earnings provider failure")
		}
	} else if attempt.LastFailure != nil {
		return errors.New("semantic earnings provider outcome carries a failure")
	}
	if state.LastGood != nil {
		if err := validateEarningsRowShape(symbol, *state.LastGood); err != nil || now.Before(state.LastGood.ObservedAt) {
			return errors.New("invalid earnings provider last-good")
		}
	}
	return nil
}

func validNasdaqParserContract(status string, version int) bool {
	switch version {
	case 0:
		// Only migrated pre-version attempts may remain unlabelled, and an old
		// format failure must be identified so the corrected parser retries it.
		return status != rpc.EarningsStatusFormatChange
	case earningsNasdaqParserContractLegacy:
		return status == rpc.EarningsStatusFormatChange
	default:
		// Every exact contract labels its own outcomes coherently, so a
		// superseded one stays readable; a version this binary never wrote is
		// not a contract it can vouch for.
		return version >= earningsNasdaqParserContractFirstExact && version <= NasdaqParserContract
	}
}

func validateEarningsIdentityState(state earningsIdentityState, now time.Time) error {
	attempt := state.LastAttempt
	if attempt.ConID <= 0 || attempt.SecType != "STK" || !validEarningsIdentityOutcome(attempt.Outcome) ||
		attempt.AttemptedAt.IsZero() || attempt.CompletedAt.IsZero() || attempt.CompletedAt.Before(attempt.AttemptedAt) || now.Before(attempt.CompletedAt) {
		return errors.New("invalid earnings identity attempt")
	}
	if attempt.NextAttempt == nil {
		return errors.New("invalid earnings identity retry")
	}
	wantNext := attempt.CompletedAt.Add(FreshWindow)
	if attempt.LastFailure != nil {
		if attempt.Outcome != IdentityUnknown || !ValidSourceFailure(*attempt.LastFailure) ||
			!attempt.LastFailure.FailedAt.Equal(attempt.CompletedAt) {
			return errors.New("invalid earnings identity failure")
		}
		if attempt.LastFailure.Stage == rpc.SourceFailureStageWSHContractResolve {
			wantNext = attempt.CompletedAt.Add(ContractResolutionRetry)
		}
	} else if attempt.Outcome != IdentityNotApplicable && attempt.Outcome != IdentityIssuer && attempt.Outcome != IdentityUnknown {
		return errors.New("invalid earnings identity outcome")
	}
	if !attempt.NextAttempt.Equal(wantNext) {
		return errors.New("invalid earnings identity retry")
	}
	if state.LastNotApplicable != nil {
		proof := state.LastNotApplicable
		if proof.ConID != attempt.ConID || proof.SecType != "STK" || proof.ObservedAt.IsZero() ||
			now.Before(proof.ObservedAt) || proof.ObservedAt.After(attempt.CompletedAt) || proof.AuthorityRevision <= 0 ||
			!stateio.ValidSHA256Fingerprint(proof.AuthorityFingerprint) || proof.ObservationID <= 0 {
			return errors.New("invalid earnings identity proof")
		}
		if attempt.LastFailure != nil && (attempt.LastFailure.Stage != rpc.SourceFailureStageWSHContractResolve || !attempt.LastFailure.Retryable) {
			return errors.New("invalid earnings identity proof retention")
		}
		if attempt.LastFailure == nil && (attempt.Outcome != IdentityNotApplicable || !proof.ObservedAt.Equal(attempt.CompletedAt)) {
			return errors.New("invalid earnings identity proof")
		}
	} else if attempt.Outcome == IdentityNotApplicable && attempt.LastFailure == nil {
		return errors.New("missing earnings identity proof")
	}
	return nil
}

func validateEarningsRowShape(sym string, entry Entry) error {
	canonical := strings.ToUpper(strings.TrimSpace(sym))
	if canonical == "" || canonical != sym || nasdaqSymbol(canonical) == "" || entry.ObservedAt.IsZero() {
		return errors.New("invalid earnings row")
	}
	parsed, err := time.Parse(time.DateOnly, entry.Date)
	if err != nil || parsed.Format(time.DateOnly) != entry.Date {
		return errors.New("invalid earnings date")
	}
	switch entry.TimeOfDay {
	case "", "amc", "bmo":
		return nil
	default:
		return errors.New("invalid earnings session")
	}
}

// save writes only the sealed v1 JSON format used by the cutover importer.
func (s *earningsStore) save(entries map[string]Entry) error {
	if s.authority != nil {
		return errors.New("legacy earnings save unavailable after SQLite authority attachment")
	}
	env := earningsPersistEnvelopeV1{Version: earningsLegacyVersion, Entries: entries}
	return xdgcache.WriteJSONAtomic(filepath.Join(s.dir, earningsStoreFilename), env)
}

func migrateEarningsV1(entries map[string]Entry, now time.Time) map[string]SymbolState {
	symbols := make(map[string]SymbolState, len(entries))
	for symbol, entry := range entries {
		next := entry.ObservedAt.Add(FreshWindow)
		entryCopy := entry
		provider := ProviderState{
			LastAttempt: ProviderAttempt{
				Status: rpc.EarningsStatusDate, Entry: &entryCopy,
				AttemptedAt: entry.ObservedAt, CompletedAt: entry.ObservedAt, NextAttempt: &next,
			},
			LastGood: &entryCopy,
		}
		providers := map[string]ProviderState{NasdaqProvider: provider}
		symbols[symbol] = SymbolState{
			Resolution: resolveEarningsState(providers, nil, now), Providers: providers, UpdatedAt: now,
		}
	}
	return symbols
}

func resolvedEarningsEntries(symbols map[string]SymbolState, now time.Time) map[string]Entry {
	entries := map[string]Entry{}
	for symbol, state := range symbols {
		resolution := resolveEarningsState(state.Providers, state.Identity, now)
		if resolution.Status == rpc.EarningsStatusDate && resolution.Entry != nil {
			entries[symbol] = *resolution.Entry
		}
	}
	return entries
}

func cloneEarningsSymbols(in map[string]SymbolState) map[string]SymbolState {
	out := make(map[string]SymbolState, len(in))
	for symbol, state := range in {
		out[symbol] = cloneEarningsSymbolState(state)
	}
	return out
}

func cloneEarningsSymbolState(in SymbolState) SymbolState {
	out := in
	if in.Resolution.Entry != nil {
		entry := *in.Resolution.Entry
		out.Resolution.Entry = &entry
	}
	out.Providers = make(map[string]ProviderState, len(in.Providers))
	for provider, state := range in.Providers {
		copyState := state
		copyState.LastAttempt.Entry = cloneEarningsEntry(state.LastAttempt.Entry)
		copyState.LastAttempt.NextAttempt = CloneTimePointer(state.LastAttempt.NextAttempt)
		copyState.LastAttempt.LastFailure = cloneEarningsSourceFailure(state.LastAttempt.LastFailure)
		copyState.LastGood = cloneEarningsEntry(state.LastGood)
		out.Providers[provider] = copyState
	}
	if in.Identity != nil {
		identity := *in.Identity
		identity.LastAttempt.NextAttempt = CloneTimePointer(in.Identity.LastAttempt.NextAttempt)
		identity.LastAttempt.LastFailure = cloneEarningsSourceFailure(in.Identity.LastAttempt.LastFailure)
		if in.Identity.LastNotApplicable != nil {
			proof := *in.Identity.LastNotApplicable
			identity.LastNotApplicable = &proof
		}
		out.Identity = &identity
	}
	return out
}

func cloneEarningsEntry(entry *Entry) *Entry {
	if entry == nil {
		return nil
	}
	copyEntry := *entry
	return &copyEntry
}

// CloneTimePointer copies the time; nil stays nil.
func CloneTimePointer(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	copyValue := *value
	return &copyValue
}

func cloneEarningsSourceFailure(failure *rpc.SourceFailure) *rpc.SourceFailure {
	if failure == nil {
		return nil
	}
	copyFailure := *failure
	return &copyFailure
}
