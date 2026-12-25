// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkrpoll

import (
	"errors"
	"strings"
	"time"

	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// What refused an option line, as ClassifyLegFailure reads it.
const (
	LegFailureContractMissing      = "contract_missing"
	LegFailureTimeout              = "timeout"
	LegFailurePacing               = "pacing"
	LegFailureFarm                 = "farm"
	LegFailureEntitlement          = "entitlement"
	legFailureSubscriptionRejected = "subscription_reject"
)

// ClassifyLegFailure names what refused an option line, one of the LegFailure
// values. Empty for a nil error.
func ClassifyLegFailure(err error) string {
	if err == nil {
		return ""
	}
	if rej, ok := errors.AsType[*SubscriptionRejectedError](err); ok {
		return classifyRejectionCode(rej.Rejection.Code, rej.Rejection.Message)
	}
	if rejection, ok := errors.AsType[*ibkrlib.ContractDetailsRequestError](err); ok {
		return classifyRejectionCode(rejection.Code, "")
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "contract details unavailable"), strings.Contains(msg, "no security definition"):
		return LegFailureContractMissing
	case strings.Contains(msg, "returned zero contract details"):
		return LegFailureContractMissing
	case strings.Contains(msg, "354"), strings.Contains(msg, "entitlement"), strings.Contains(msg, "not subscribed"):
		return LegFailureEntitlement
	case strings.Contains(msg, "pacing"), strings.Contains(msg, "rate"):
		return LegFailurePacing
	case strings.Contains(msg, "farm"):
		return LegFailureFarm
	case strings.Contains(msg, "timeout"), strings.Contains(msg, "deadline"):
		return LegFailureTimeout
	default:
		return legFailureSubscriptionRejected
	}
}

func classifyRejectionCode(code int, message string) string {
	msg := strings.ToLower(message)
	switch code {
	case 200, 320, 321, 322:
		return LegFailureContractMissing
	case 354, 10197:
		return LegFailureEntitlement
	}
	switch {
	case strings.Contains(msg, "pacing"), strings.Contains(msg, "rate"):
		return LegFailurePacing
	case strings.Contains(msg, "farm"):
		return LegFailureFarm
	case strings.Contains(msg, "timeout"), strings.Contains(msg, "deadline"):
		return LegFailureTimeout
	default:
		return legFailureSubscriptionRejected
	}
}

// PrewarmFailureBlocksFallback reports whether a failed bulk resolution also
// rules out resolving that expiry's contracts one by one: the per-leg resolver
// would only wait out the same refusal again for every leg.
func PrewarmFailureBlocksFallback(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline") {
		return true
	}
	// A broker rejection closes fallback like the timeout it now replaces: the
	// per-leg resolver retries the same routes without observing rejections,
	// so each uncached leg would wait out every route timeout.
	if _, ok := errors.AsType[*ibkrlib.ContractDetailsRequestError](err); ok {
		return true
	}
	if ClassifyLegFailure(err) != LegFailureContractMissing {
		return false
	}
	return strings.Contains(lower, "returned zero contract details")
}

// ExpiriesFetchTimeout bounds the reqSecDefOptParams round trip.
// The SPX classed response (~36 dates × SPX+SPXW × thousands of
// strikes) streams in over tens of seconds under a sluggish sec-def
// farm — measured pre-market: 30.3 s end to end via `ibkr
// chain SPX`, which runs the same call under MethodChainExpiries' 50 s
// unary budget and succeeded while the gamma path's previous 30 s
// timeout expired ~0.3 s short and reported "SPX skipped" for the
// session. 45 s keeps headroom inside the compute while staying under
// the chain handler's budget; a genuinely dead farm now falls back to
// the persisted expiry grid instead of burning the wait every retry.
const ExpiriesFetchTimeout = 45 * time.Second
