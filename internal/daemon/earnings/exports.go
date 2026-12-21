// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
)

const dataHealthObservationValidity = time.Minute

func unknownDataSource(id, name, provider, kind string, affects ...string) rpc.DataSourceHealth {
	return rpc.DataSourceHealth{ID: id, Name: name, Provider: provider, Kind: kind, Required: true, State: "unknown", Receiving: "Not checked", Affects: affects, Action: "Awaiting producer observation"}
}

func validAlertRegistryFingerprint(value string) bool {
	if len(value) != len("sha256:")+sha256.Size*2 || !strings.HasPrefix(value, "sha256:") {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(value, "sha256:"))
	return err == nil && value == strings.ToLower(value)
}

func decodeStrictMarketEventJSON(raw []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("multiple JSON values")
		}
		return err
	}
	return nil
}

func expandUserPath(path string) string {
	if path == "" || path[0] != '~' {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(home, path[2:])
	}
	return path
}

// Exported backoff helpers shared with regime series caching.
const (
	SourceRefusalRetry    = sourceRefusalRetry
	SourceRefusalRetryMax = sourceRefusalRetryMax
)

// SourceRefusalBackoff returns the wait after a refusal whose predecessor waited previousWait.
func SourceRefusalBackoff(previousWait time.Duration) time.Duration {
	return sourceRefusalBackoff(previousWait)
}

// Exported constants for daemon integration.
const (
	HealthSourceID               = earningsHealthSourceID
	AuthorityScope               = earningsAuthorityScope
	TerminalStateKind            = earningsTerminalStateKind
	NasdaqProvider               = earningsNasdaqProvider
	WSHProvider                  = earningsWSHProvider
	NasdaqParserContract         = earningsNasdaqParserContract
	FreshWindow                  = earningsFreshWindow
	FetchTimeout                 = earningsFetchTimeout
	ContractResolutionRetry      = earningsContractResolutionRetry
	NonRetryableFailureRetry     = earningsNonRetryableFailureRetry
	ReasonSingleSource           = earningsReasonSingleSource
	ReasonConflicting            = earningsReasonConflicting
	ReasonBrokerNonIssuer        = earningsReasonBrokerNonIssuer
	ReasonReported               = earningsReasonReported
	ReasonDateWithdrawn          = earningsReasonDateWithdrawn
	IdentityNotApplicable        = earningsIdentityNotApplicable
	IdentityIssuer               = earningsIdentityIssuer
	IdentityUnknown              = earningsIdentityUnknown
	SecondaryUnknown             = earningsSecondaryUnknown
	SecondaryEntitled            = earningsSecondaryEntitled
	SecondaryNotEntitled         = earningsSecondaryNotEntitled
	TerminalClassEquityCancelled = earningsTerminalClassEquityCancelled
	TerminalClassIssuerDissolved = earningsTerminalClassIssuerDissolved
	TerminalReasonSourceConflict = earningsTerminalReasonSourceConflict
)

// Exported types for daemon integration.
type (
	Cache               = earningsCache
	TerminalStore       = earningsTerminalStore
	TerminalMatch       = terminalEarningsMatch
	TerminalRecord      = earningsTerminalRecord
	TerminalContract    = earningsTerminalContract
	TerminalReference   = earningsTerminalReference
	Entry               = earningsEntry
	Event               = earningsEvent
	SymbolState         = earningsSymbolState
	Resolution          = earningsResolution
	ResolutionView      = earningsResolutionView
	ProviderState       = earningsProviderState
	ProviderAttempt     = earningsProviderAttempt
	ProviderFetchResult = earningsProviderFetchResult
	ProviderFetcher     = earningsProviderFetcher
	IdentityFetchResult = earningsIdentityFetchResult
	IdentityFetcher     = earningsIdentityFetcher
	SecondaryAccess     = earningsSecondaryAccess
	SecondaryProbe      = earningsSecondaryProbe
	RefreshTarget       = earningsRefreshTarget
)

func NewCacheCold(path string, logf, debugf func(string, ...any)) *Cache {
	return newEarningsCacheCold(path, logf, debugf)
}

func NewCacheMemory(logf, debugf func(string, ...any)) *Cache {
	return newEarningsCacheMemory(logf, debugf)
}

func NewTerminalStore(importPath string) *TerminalStore {
	return newEarningsTerminalStore(importPath)
}

func DataHealth(cache *Cache, now time.Time) rpc.DataSourceHealth {
	return earningsDataHealth(cache, now)
}

func CalendarDate(now time.Time) string { return earningsCalendarDate(now) }

func ProviderUnentitled(status string, failure *rpc.SourceFailure) bool {
	return earningsProviderUnentitled(status, failure)
}

func TransportFailureResult(status, code string, retryable bool, now time.Time) ProviderFetchResult {
	return transportFailureResult(status, code, retryable, now)
}

func ValidSourceFailure(f rpc.SourceFailure) bool { return validEarningsSourceFailure(f) }

func ValidOpaqueIdentityObservationID(id string) bool {
	return validOpaqueEarningsIdentityObservationID(id)
}

func CloneTimePointer(t *time.Time) *time.Time { return cloneTimePointer(t) }

func TerminalRecordFingerprint(record TerminalRecord) string {
	return earningsTerminalRecordFingerprint(record)
}

// NonIssuerSecurityType reports whether a security type represents a non-issuer
// instrument that does not publish corporate earnings.
func NonIssuerSecurityType(secType string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(secType)) {
	case rpc.SecTypeIndex, "IND":
		return rpc.SecTypeIndex, true
	case rpc.SecTypeFuture, "FUT":
		return rpc.SecTypeFuture, true
	case "FUND", "BOND", "BILL", "CASH", "CMDTY":
		return strings.ToUpper(strings.TrimSpace(secType)), true
	default:
		return "", false
	}
}

// ValidBrokerEarningsAuthority validates a broker contract-details non-issuer
// earnings proof emitted by Cache.
func ValidBrokerEarningsAuthority(info rpc.EarningsInfo, asOf time.Time) bool {
	identity := info.Identity
	if strings.TrimSpace(info.Symbol) == "" || strings.TrimSpace(info.Symbol) != info.Symbol || info.Stale ||
		info.Source != "broker_identity" || info.Status != rpc.EarningsStatusNotApplicable || identity == nil ||
		!identity.NotApplicable || identity.ProofOutcome != rpc.EarningsStatusNotApplicable ||
		identity.AuthorityRevision <= 0 || !validAlertRegistryFingerprint(identity.AuthorityFingerprint) ||
		!validOpaqueEarningsIdentityObservationID(identity.ObservationID) ||
		!validAlertRegistryFingerprint(identity.AuthorityBinding) ||
		identity.AuthorityBinding != rpc.BuildEarningsIdentityAuthorityBinding(info.Symbol, *identity) || asOf.IsZero() {
		return false
	}
	attemptedAt := identity.AttemptedAt.UTC()
	proofObservedAt := identity.ProofObservedAt.UTC()
	if attemptedAt.IsZero() || proofObservedAt.IsZero() || attemptedAt.After(asOf) || proofObservedAt.After(asOf) || identity.NextAttempt == nil {
		return false
	}
	nextAttempt := identity.NextAttempt.UTC()
	switch identity.Outcome {
	case earningsIdentityNotApplicable:
		return identity.LastFailure == nil && !proofObservedAt.Before(attemptedAt) &&
			nextAttempt.Equal(proofObservedAt.Add(earningsFreshWindow))
	case earningsIdentityUnknown:
		failure := identity.LastFailure
		if failure == nil || !failure.Retryable || failure.Stage != rpc.SourceFailureStageWSHContractResolve ||
			!validEarningsSourceFailure(*failure) {
			return false
		}
		switch failure.Code {
		case rpc.SourceFailureContractUnavailable, rpc.SourceFailureTimeout, rpc.SourceFailureGatewayUnavailable:
		default:
			return false
		}
		failedAt := failure.FailedAt.UTC()
		return !failedAt.IsZero() && !failedAt.After(asOf) && !failedAt.Before(attemptedAt) &&
			!proofObservedAt.After(attemptedAt) && nextAttempt.Equal(failedAt.Add(earningsContractResolutionRetry))
	default:
		return false
	}
}

// ValidTerminalEarningsAuthority validates a current terminal non-reporting
// earnings projection whose safe digest binds the symbol to the contract and authority.
func ValidTerminalEarningsAuthority(info rpc.EarningsInfo, asOf time.Time) bool {
	terminal := info.Terminal
	if strings.TrimSpace(info.Symbol) == "" || strings.TrimSpace(info.Symbol) != info.Symbol || info.Stale || asOf.IsZero() ||
		info.Source != "verified_terminal" || info.Status != rpc.EarningsStatusTerminalNonReporting || terminal == nil ||
		terminal.ContractConID <= 0 || terminal.AuthorityRevision <= 0 ||
		!validAlertRegistryFingerprint(terminal.AuthorityFingerprint) ||
		!validAlertRegistryFingerprint(terminal.AuthorityBinding) ||
		terminal.AuthorityBinding != rpc.BuildEarningsTerminalAuthorityBinding(info.Symbol, *terminal) {
		return false
	}
	if terminal.Classification != earningsTerminalClassEquityCancelled && terminal.Classification != earningsTerminalClassIssuerDissolved {
		return false
	}
	effective, err := time.Parse(time.DateOnly, terminal.EffectiveDate)
	if err != nil {
		return false
	}
	verifiedAt := terminal.VerifiedAt.UTC()
	reviewedAt := terminal.AuthorityReviewedAt.UTC()
	revalidateAfter := terminal.RevalidateAfter.UTC()
	return !verifiedAt.IsZero() && !reviewedAt.IsZero() && !revalidateAfter.IsZero() &&
		!effective.After(verifiedAt) && !verifiedAt.After(reviewedAt) && !reviewedAt.After(asOf) &&
		revalidateAfter.After(asOf) && revalidateAfter.After(verifiedAt) &&
		revalidateAfter.Sub(verifiedAt) <= 366*24*time.Hour
}

// Exported methods on Cache.
func (c *earningsCache) SetDebugLog(debugf func(format string, args ...any)) {
	c.mu.Lock()
	c.debugf = debugf
	c.mu.Unlock()
}

func (c *earningsCache) SetFetchURL(u string) {
	c.mu.Lock()
	c.fetchURL = u
	c.mu.Unlock()
}

func (c *earningsCache) HasSecondaryProvider() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.secondaryFetch != nil || c.secondaryProvider != ""
}

func (c *earningsCache) SecondaryProvider() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.secondaryProvider
}

func (c *earningsCache) SetSecondaryEntitlementProbe(probe SecondaryProbe) {
	c.setSecondaryEntitlementProbe(probe)
}

func (c *earningsCache) SetSecondaryProvider(provider string, fetch ProviderFetcher) error {
	return c.setSecondaryProvider(provider, fetch)
}

func (c *earningsCache) SetIdentityFetcher(fetch IdentityFetcher) error {
	return c.setIdentityFetcher(fetch)
}

func (c *earningsCache) Resolution(sym string) (ResolutionView, bool) {
	return c.resolution(sym)
}

func (c *earningsCache) ResolutionForIdentity(sym string, conID int, secType string) (ResolutionView, bool) {
	return c.resolutionForIdentity(sym, conID, secType)
}

func (c *earningsCache) KickRefreshTargets(ctx context.Context, targets []RefreshTarget) {
	c.kickRefreshTargets(ctx, targets)
}

func (c *earningsCache) RefreshTarget(ctx context.Context, target RefreshTarget) {
	c.refreshTarget(ctx, target)
}

// Test helpers on Cache.
func (c *earningsCache) SetClockForTest(clock func() time.Time) {
	c.mu.Lock()
	c.clock = clock
	c.mu.Unlock()
}

func (c *earningsCache) SetFetchURLForTest(u string) {
	c.mu.Lock()
	c.fetchURL = u
	c.mu.Unlock()
}

func (c *earningsCache) SetSymbolStateForTest(sym string, state SymbolState) {
	c.mu.Lock()
	c.symbols[sym] = state
	c.mu.Unlock()
}

func (c *earningsCache) SymbolStateForTest(sym string) (SymbolState, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, ok := c.symbols[sym]
	return st, ok
}

func (c *earningsCache) SetEventsForTest(sym string, evs []Event) {
	c.mu.Lock()
	c.events[sym] = evs
	c.mu.Unlock()
}

// Exported methods on TerminalStore.
func (s *earningsTerminalStore) ImportStatus() rpc.TerminalEvidenceStatus {
	return s.importStatus()
}

func (s *earningsTerminalStore) Revision() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.revision
}

func (s *earningsTerminalStore) ConIDCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.byConID)
}

func (s *earningsTerminalStore) TerminalEarningsFor(name risk.NameInput, now time.Time) (TerminalMatch, bool) {
	return s.terminalEarningsFor(name, now)
}

// NewTerminalStoreForTest constructs an in-memory TerminalStore seeded with records.
func NewTerminalStoreForTest(revision int64, reviewedAt time.Time, records ...TerminalRecord) *TerminalStore {
	byConID := make(map[int]earningsTerminalStored, len(records))
	for _, r := range records {
		byConID[r.Contract.ConID] = earningsTerminalStored{
			record:      r,
			fingerprint: earningsTerminalRecordFingerprint(r),
		}
	}
	return &earningsTerminalStore{
		revision:   revision,
		reviewedAt: reviewedAt,
		byConID:    byConID,
	}
}

func (s *earningsTerminalStore) DeleteConIDForTest(conID int) {
	s.mu.Lock()
	delete(s.byConID, conID)
	s.mu.Unlock()
}

func (s *earningsTerminalStore) ClearRecordsForTest() map[int]TerminalRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := make(map[int]TerminalRecord, len(s.byConID))
	for id, st := range s.byConID {
		prev[id] = st.record
	}
	s.byConID = nil
	return prev
}

func (s *earningsTerminalStore) RestoreRecordsForTest(records map[int]TerminalRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byConID = make(map[int]earningsTerminalStored, len(records))
	for id, r := range records {
		s.byConID[id] = earningsTerminalStored{
			record:      r,
			fingerprint: earningsTerminalRecordFingerprint(r),
		}
	}
}

func (s *earningsTerminalStore) BumpRevisionForTest() {
	s.mu.Lock()
	s.revision++
	s.mu.Unlock()
}
