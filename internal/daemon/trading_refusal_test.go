// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"errors"
	"fmt"
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Every refused broker write keeps the code trading_disabled and says by what
// it was refused: a gate's blockers, or a typed cause. The text decides
// nothing.
func TestARefusalNamesItsReason(t *testing.T) {
	gates := []rpc.TradingBlocker{{Code: "account_mismatch", Message: "the connected account is not the pinned one"}, {Code: "client_id_mismatch", Message: "client id"}}
	frozen := []rpc.TradingBlocker{{Code: tradingFrozenBlockerCode, Message: tradingFrozenBlockerMessage}}
	for _, tc := range []struct {
		name     string
		err      error
		code     string
		reason   string
		blockers int
	}{
		{"gates", tradingBlockersError(gates), rpc.CodeTradingDisabled, "account_mismatch", 2},
		{"gates, wrapped", fmt.Errorf("place: %w", tradingBlockersError(gates)), rpc.CodeTradingDisabled, "account_mismatch", 2},
		{"freeze", tradingBlockersError(frozen), rpc.CodeTradingDisabled, tradingFrozenBlockerCode, 1},
		{"freeze during admission", tradingBlockersError([]rpc.TradingBlocker{{Code: tradingControlsChangedBlockerCode, Message: "controls changed"}, frozen[0]}), rpc.CodeTradingDisabled, tradingFrozenBlockerCode, 2},
		{"freeze at the wire", fmt.Errorf("%w: %w", ErrTradingDisabled, errTradingFrozen), rpc.CodeTradingDisabled, tradingFrozenBlockerCode, 0},
		{"session changed", brokerSessionChangedError("during contract resolution"), rpc.CodeTradingDisabled, "broker_session_changed", 0},
		{"session changed in the library", keepSessionChange(fmt.Errorf("%w: exact contract resolution failed", ErrTradingDisabled), fmt.Errorf("%w before contract resolution", ibkrlib.ErrSessionChanged)), rpc.CodeTradingDisabled, "broker_session_changed", 0},
		{"expired token", fmt.Errorf("%w: %w at 10:00", ErrTradingDisabled, errPreviewTokenExpired), rpc.CodeTradingDisabled, "preview_token_expired", 0},
		{"a build without trading", ErrTradingDisabled, rpc.CodeTradingDisabled, "trading_disabled", 0},
		{"any other refusal", fmt.Errorf("%w: order changed after modify staging; the session expired", ErrTradingDisabled), rpc.CodeTradingDisabled, "order_refused", 0},
		{"a typed preview refusal", refusePreviewCode(previewQuoteStaleCode, errBadRequest("stale quote")), rpc.CodeBadRequest, previewQuoteStaleCode, 1},
		{"not a refusal", errors.New("disk full"), rpc.CodeInternal, "", 0},
	} {
		got := failureOf(tc.err)
		if got.Code != tc.code || got.Reason != tc.reason || len(got.Blockers) != tc.blockers || got.Message != tc.err.Error() {
			t.Errorf("%s: %+v, want code %s reason %q with %d blockers", tc.name, got, tc.code, tc.reason, tc.blockers)
		}
	}
	if !errors.Is(tradingBlockersError(frozen), errTradingFrozen) || !errors.Is(tradingBlockersError(gates), ErrTradingDisabled) {
		t.Error("a refusal lost its typed cause")
	}
}

// Only a daemon that keeps no order journal has provably sent nothing. A
// refusal for any other reason leaves working conversions and fills unknown.
func TestOnlyAMissingJournalProvesNothingWasSent(t *testing.T) {
	_, err := (&Server{}).loadOrderViewList()
	if !errors.Is(err, errOrderJournalAbsent) || !errors.Is(err, ErrTradingDisabled) {
		t.Fatalf("no journal: %v, want errOrderJournalAbsent as a trading refusal", err)
	}
	for _, other := range []error{ErrTradingDisabled, tradingBlockersError(nil), brokerWriteTransactionDriftError(), brokerSessionChangedError("during a read")} {
		if errors.Is(other, errOrderJournalAbsent) {
			t.Errorf("%v reads as a daemon without an order journal", other)
		}
	}
}
