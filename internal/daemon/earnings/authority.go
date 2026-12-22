// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import (
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/rpc"
)

func unknownDataSource(id, name, provider, kind string, affects ...string) rpc.DataSourceHealth {
	return rpc.DataSourceHealth{ID: id, Name: name, Provider: provider, Kind: kind, Required: true, State: "unknown", Receiving: "Not checked", Affects: affects, Action: "Awaiting producer observation"}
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
		identity.AuthorityRevision <= 0 || !stateio.ValidSHA256Fingerprint(identity.AuthorityFingerprint) ||
		!ValidOpaqueIdentityObservationID(identity.ObservationID) ||
		!stateio.ValidSHA256Fingerprint(identity.AuthorityBinding) ||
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
	case IdentityNotApplicable:
		return identity.LastFailure == nil && !proofObservedAt.Before(attemptedAt) &&
			nextAttempt.Equal(proofObservedAt.Add(FreshWindow))
	case IdentityUnknown:
		failure := identity.LastFailure
		if failure == nil || !failure.Retryable || failure.Stage != rpc.SourceFailureStageWSHContractResolve ||
			!ValidSourceFailure(*failure) {
			return false
		}
		switch failure.Code {
		case rpc.SourceFailureContractUnavailable, rpc.SourceFailureTimeout, rpc.SourceFailureGatewayUnavailable:
		default:
			return false
		}
		failedAt := failure.FailedAt.UTC()
		return !failedAt.IsZero() && !failedAt.After(asOf) && !failedAt.Before(attemptedAt) &&
			!proofObservedAt.After(attemptedAt) && nextAttempt.Equal(failedAt.Add(ContractResolutionRetry))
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
		!stateio.ValidSHA256Fingerprint(terminal.AuthorityFingerprint) ||
		!stateio.ValidSHA256Fingerprint(terminal.AuthorityBinding) ||
		terminal.AuthorityBinding != rpc.BuildEarningsTerminalAuthorityBinding(info.Symbol, *terminal) {
		return false
	}
	if terminal.Classification != TerminalClassEquityCancelled && terminal.Classification != TerminalClassIssuerDissolved {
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

// SetDebugLog installs the debug logger.
func (c *Cache) SetDebugLog(debugf func(format string, args ...any)) {
	c.mu.Lock()
	c.debugf = debugf
	c.mu.Unlock()
}

// SetFetchURL points the Nasdaq provider at another endpoint.
func (c *Cache) SetFetchURL(u string) {
	c.mu.Lock()
	c.fetchURL = u
	c.mu.Unlock()
}

// HasSecondaryProvider reports whether a second provider is configured.
func (c *Cache) HasSecondaryProvider() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.secondaryFetch != nil || c.secondaryProvider != ""
}

// SecondaryProvider names the second provider, or is empty.
func (c *Cache) SecondaryProvider() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.secondaryProvider
}

// Revision is the revision of the evidence set in force.
func (s *TerminalStore) Revision() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.revision
}

// ConIDCount is the number of contracts with terminal evidence.
func (s *TerminalStore) ConIDCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.byConID)
}
