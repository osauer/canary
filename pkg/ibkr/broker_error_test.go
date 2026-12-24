// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"errors"
	"testing"
	"time"
)

func TestBrokerErrorProjectionAcrossSubsystemErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		err      error
		wantCode int
		wantSent error
	}{
		{
			name:     "historical request error",
			err:      &HistoricalRequestError{Code: 200, Message: "No security definition", Category: "no_definition", RetryAfter: 5 * time.Second},
			wantCode: 200,
			wantSent: ErrContractNoDefinition,
		},
		{
			name:     "contract details request error",
			err:      &ContractDetailsRequestError{Code: 200},
			wantCode: 200,
			wantSent: ErrContractNoDefinition,
		},
		{
			name:     "bond contract details rejection",
			err:      &ContractDetailsRejection{Code: 200, Message: "No security definition has been found"},
			wantCode: 200,
			wantSent: ErrContractNoDefinition,
		},
		{
			name:     "wsh error with code",
			err:      &WSHError{Kind: WSHErrorEventTypeUnavailable, Operation: "event_data", Code: 10276},
			wantCode: 10276,
		},
		{
			name:     "suppressed market data request",
			err:      &MarketDataAbsenceError{Key: "SYNX", Code: 354, Message: "Requested market data is not subscribed"},
			wantCode: 354,
		},
		{
			name:     "bond lookup with a rejected form",
			err:      &BondLookupError{Request: "isin", Attempts: []BondLookupAttempt{{Form: "isin"}, {Form: "cusip", Code: 200, Message: "No security definition has been found"}}},
			wantCode: 200,
			wantSent: ErrContractNoDefinition,
		},
		{
			name:     "direct broker error client id in use",
			err:      &BrokerError{Code: 326, Message: "client id in use"},
			wantCode: 326,
			wantSent: ErrClientIDInUse,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			be, ok := errors.AsType[*BrokerError](tc.err)
			if !ok {
				t.Fatalf("errors.AsType[*BrokerError](%T) = false", tc.err)
			}
			if be.Code != tc.wantCode {
				t.Fatalf("BrokerError.Code = %d, want %d", be.Code, tc.wantCode)
			}
			if tc.wantSent != nil && !errors.Is(be, tc.wantSent) {
				t.Fatalf("errors.Is(BrokerError, %v) = false", tc.wantSent)
			}
		})
	}

	if be, ok := errors.AsType[*BrokerError](&WSHError{Kind: WSHErrorTimeout, Operation: "metadata"}); ok {
		t.Fatalf("WSHError without broker code should not match *BrokerError, got %+v", be)
	}
}
