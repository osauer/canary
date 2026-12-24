// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"fmt"
	"strings"
	"time"
)

// BrokerError is one view of the errors that carry an IBKR code, so a caller
// can use errors.As(err, &be) instead of switching on each type. It covers
// [HistoricalRequestError], [ContractDetailsRequestError],
// [ContractDetailsRejection] (alone or inside a [BondLookupError]), [WSHError]
// when it has a code, and [MarketDataAbsenceError]. BrokerError.Err holds the
// original.
//
// It does not cover every refusal by the broker. An order rejection is not an
// error of the call that sent the order: it arrives later as an
// [OrderLifecycleEvent] with ErrorCode, and [RunTWSOrderControl] reports its
// code in [TWSOrderControlReceipt]. A [SubscriptionRejection] is a value on a
// subscription's channel. A contract lookup outside the types above reports
// [ErrContractNoDefinition], a [ContractResolutionMissError] that matches it,
// or an error that names the code in its text only.
type BrokerError struct {
	Code       int
	Message    string
	Category   string
	RetryAfter time.Duration
	Err        error
}

// Error returns a concise description of the broker rejection.
func (e *BrokerError) Error() string {
	if e == nil {
		return "ibkr broker error"
	}
	if e.Message != "" {
		if e.Code != 0 {
			return fmt.Sprintf("IBKR %d: %s", e.Code, e.Message)
		}
		return e.Message
	}
	if e.Category != "" && e.Code != 0 {
		return fmt.Sprintf("IBKR %d (%s)", e.Code, e.Category)
	}
	if e.Code != 0 {
		return fmt.Sprintf("IBKR error %d", e.Code)
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "ibkr broker error"
}

// Unwrap returns the underlying sentinel or transport cause, if any.
func (e *BrokerError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Is maps well-known IBKR codes onto exported package sentinels.
func (e *BrokerError) Is(target error) bool {
	if e == nil {
		return false
	}
	switch target {
	case ErrClientIDInUse:
		return e.Code == 326
	case ErrContractNoDefinition:
		return e.Code == 200 || (e.Code == 162 && strings.Contains(strings.ToUpper(e.Message), "UNKNOWN CONTRACT"))
	default:
		return false
	}
}
