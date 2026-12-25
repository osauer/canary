// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package lendingmarket

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestLendingContractVerdictIsTheBrokersAnswerOnly(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{fmt.Errorf("chart: %w", ibkrlib.ErrContractNoDefinition), true},
		{ibkrlib.ErrSymbolInactive, true},
		{&ibkrlib.HistoricalRequestError{Code: 162, Message: "Historical Market Data Service error message:Unknown contract"}, true},
		{&ibkrlib.HistoricalRequestError{Code: 162, Message: "Historical Market Data Service error message:HMDS query returned no data"}, false},
		{&ibkrlib.HistoricalRequestError{Code: 162, Message: "historical data pacing violation"}, false},
		{context.DeadlineExceeded, false},
		{nil, false},
	} {
		if got := ContractUnknown(tc.err); got != tc.want {
			t.Errorf("lendingContractVerdict(%v) = %t, want %t", tc.err, got, tc.want)
		}
	}
}

type lendingFakeIdentity struct {
	current   bool
	ready     bool
	result    ibkrlib.ResolvedOrderContract
	err       error
	requested ibkrlib.Contract
}

func (f *lendingFakeIdentity) CaptureSession() (ibkrlib.ConnectorSessionBinding, bool) {
	return ibkrlib.ConnectorSessionBinding{}, f.ready
}

func (f *lendingFakeIdentity) SessionCurrent(ibkrlib.ConnectorSessionBinding) bool { return f.current }

func (f *lendingFakeIdentity) ResolveOrderContractForSession(_ context.Context, _ ibkrlib.ConnectorSessionBinding, c ibkrlib.Contract, _ time.Duration) (ibkrlib.ResolvedOrderContract, error) {
	f.requested = c
	return f.result, f.err
}

func TestLendingExactDisplayedIdentityResolution(t *testing.T) {
	source := rpc.ContractParams{Symbol: "SYNTH", SecType: "STK", Currency: "USD", Exchange: "SMART"}
	good := ibkrlib.ResolvedOrderContract{Contract: ibkrlib.Contract{Symbol: "SYNTH", SecType: "STK", Currency: "USD", ConID: 91001, Exchange: "SMART", PrimaryExch: "NASDAQ", LocalSymbol: "SYNTH"}}
	f := &lendingFakeIdentity{ready: true, current: true, result: good}
	got, err := ResolveIdentity(t.Context(), source, f)
	if err != nil || got.ConID != 91001 || f.requested.Symbol != "SYNTH" || f.requested.SecType != "STK" {
		t.Fatalf("exact fallback: %+v %v", got, err)
	}
	cases := []func(){func() { f.current = false }, func() { f.err = errors.New("contract details are ambiguous") }, func() { f.result.Contract.SecType = "WAR" }, func() { f.result.Contract.Symbol = "SYNTHCOMMON" }, func() { f.result.Contract.Currency = "EUR" }, func() { f.result.Contract.ConID = 0 }}
	for _, mutate := range cases {
		*f = lendingFakeIdentity{ready: true, current: true, result: good}
		mutate()
		if _, err := ResolveIdentity(t.Context(), source, f); err == nil {
			t.Fatal("ambiguous, changed-session or wrong-type identity accepted")
		}
	}
}
