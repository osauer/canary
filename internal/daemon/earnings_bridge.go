// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"time"

	"github.com/osauer/canary/v4/internal/daemon/earnings"
	"github.com/osauer/canary/v4/internal/rpc"
)

const (
	sourceRefusalRetry                   = earnings.SourceRefusalRetry
	sourceRefusalRetryMax                = earnings.SourceRefusalRetryMax
	earningsHealthSourceID               = earnings.HealthSourceID
	earningsAuthorityScope               = earnings.AuthorityScope
	earningsTerminalStateKind            = earnings.TerminalStateKind
	earningsNasdaqProvider               = earnings.NasdaqProvider
	earningsWSHProvider                  = earnings.WSHProvider
	earningsNasdaqParserContract         = earnings.NasdaqParserContract
	earningsFreshWindow                  = earnings.FreshWindow
	earningsFetchTimeout                 = earnings.FetchTimeout
	earningsContractResolutionRetry      = earnings.ContractResolutionRetry
	earningsNonRetryableFailureRetry     = earnings.NonRetryableFailureRetry
	earningsReasonSingleSource           = earnings.ReasonSingleSource
	earningsReasonConflicting            = earnings.ReasonConflicting
	earningsReasonBrokerNonIssuer        = earnings.ReasonBrokerNonIssuer
	earningsReasonReported               = earnings.ReasonReported
	earningsReasonDateWithdrawn          = earnings.ReasonDateWithdrawn
	earningsIdentityNotApplicable        = earnings.IdentityNotApplicable
	earningsIdentityIssuer               = earnings.IdentityIssuer
	earningsIdentityUnknown              = earnings.IdentityUnknown
	earningsSecondaryUnknown             = earnings.SecondaryUnknown
	earningsSecondaryEntitled            = earnings.SecondaryEntitled
	earningsSecondaryNotEntitled         = earnings.SecondaryNotEntitled
	earningsTerminalClassEquityCancelled = earnings.TerminalClassEquityCancelled
	earningsTerminalClassIssuerDissolved = earnings.TerminalClassIssuerDissolved
	earningsTerminalReasonSourceConflict = earnings.TerminalReasonSourceConflict
)

type (
	earningsCache               = earnings.Cache
	earningsTerminalStore       = earnings.TerminalStore
	earningsTerminalRecord      = earnings.TerminalRecord
	earningsTerminalContract    = earnings.TerminalContract
	earningsTerminalReference   = earnings.TerminalReference
	earningsEntry               = earnings.Entry
	earningsEvent               = earnings.Event
	earningsSymbolState         = earnings.SymbolState
	earningsResolution          = earnings.Resolution
	earningsResolutionView      = earnings.ResolutionView
	earningsProviderState       = earnings.ProviderState
	earningsProviderAttempt     = earnings.ProviderAttempt
	earningsProviderFetchResult = earnings.ProviderFetchResult
	earningsIdentityFetchResult = earnings.IdentityFetchResult
	earningsSecondaryAccess     = earnings.SecondaryAccess
	earningsRefreshTarget       = earnings.RefreshTarget
)

func newEarningsCacheCold(path string, logf, debugf func(string, ...any)) *earningsCache {
	return earnings.NewCacheCold(path, logf, debugf)
}

func newEarningsCacheMemory(logf, debugf func(string, ...any)) *earningsCache {
	return earnings.NewCacheMemory(logf, debugf)
}

func newEarningsTerminalStore(importPath string) *earningsTerminalStore {
	return earnings.NewTerminalStore(importPath)
}

func earningsDataHealth(cache *earningsCache, now time.Time) rpc.DataSourceHealth {
	return earnings.DataHealth(cache, now)
}

func earningsCalendarDate(now time.Time) string { return earnings.CalendarDate(now) }

func earningsProviderUnentitled(status string, failure *rpc.SourceFailure) bool {
	return earnings.ProviderUnentitled(status, failure)
}

func transportFailureResult(status, code string, retryable bool, now time.Time) earningsProviderFetchResult {
	return earnings.TransportFailureResult(status, code, retryable, now)
}

func validEarningsSourceFailure(f rpc.SourceFailure) bool {
	return earnings.ValidSourceFailure(f)
}

func validOpaqueEarningsIdentityObservationID(id string) bool {
	return earnings.ValidOpaqueIdentityObservationID(id)
}

func cloneTimePointer(t *time.Time) *time.Time { return earnings.CloneTimePointer(t) }

func sourceRefusalBackoff(previousWait time.Duration) time.Duration {
	return earnings.SourceRefusalBackoff(previousWait)
}

func newTerminalStoreForTest(revision int64, reviewedAt time.Time, records ...earningsTerminalRecord) *earningsTerminalStore {
	return earnings.NewTerminalStoreForTest(revision, reviewedAt, records...)
}
