// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package lendingmarket

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/charthistory"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// ContractUnknown reports the broker's answer that it does not know a
// contract, which holds for the broker session: no security definition or an
// inactive symbol for the exact conID, or the historical service's "Unknown
// contract" (code 162) for one that did resolve.
func ContractUnknown(err error) bool {
	if charthistory.IsRefusal(err) {
		return true
	}
	hErr, ok := errors.AsType[*ibkrlib.HistoricalRequestError](err)
	return ok && hErr.Code == 162 && strings.Contains(strings.ToUpper(hErr.Message), "UNKNOWN CONTRACT")
}

func UnknownContractRow(c rpc.ContractParams, now, until time.Time) rpc.LendingMarketRow {
	return rpc.LendingMarketRow{Symbol: c.Symbol, Contract: c, Status: "unavailable", CheckedAt: now, ValidUntil: until, Detail: "IBKR does not recognise this contract."}
}

type IdentityResolver interface {
	CaptureSession() (ibkrlib.ConnectorSessionBinding, bool)
	SessionCurrent(ibkrlib.ConnectorSessionBinding) bool
	ResolveOrderContractForSession(context.Context, ibkrlib.ConnectorSessionBinding, ibkrlib.Contract, time.Duration) (ibkrlib.ResolvedOrderContract, error)
}

func ResolveIdentity(ctx context.Context, source rpc.ContractParams, c IdentityResolver) (rpc.ContractParams, error) {
	if c == nil {
		return source, errors.New("gateway unavailable")
	}
	binding, ok := c.CaptureSession()
	if !ok {
		return source, errors.New("gateway unavailable")
	}
	resolved, err := c.ResolveOrderContractForSession(ctx, binding, ibkrlib.Contract{Symbol: source.Symbol, SecType: "STK", Exchange: "SMART", Currency: "USD"}, 4*time.Second)
	if err != nil {
		return source, err
	}
	r := resolved.Contract
	if !c.SessionCurrent(binding) || r.ConID <= 0 || r.Symbol != source.Symbol || r.SecType != "STK" || r.Currency != "USD" {
		return source, errors.New("exact stock identity unavailable")
	}
	out := rpc.ContractParams{Symbol: r.Symbol, ConID: r.ConID, SecType: r.SecType, Currency: r.Currency, Exchange: r.Exchange, PrimaryExch: r.PrimaryExch, LocalSymbol: r.LocalSymbol, TradingClass: r.TradingClass}
	if !charthistory.USCalendar(out) {
		return source, errors.New("unsupported stock calendar")
	}
	return out, nil
}

func UnresolvedRow(c rpc.ContractParams, now time.Time) rpc.LendingMarketRow {
	return rpc.LendingMarketRow{Symbol: c.Symbol, Contract: c, Status: "unavailable", CheckedAt: now, ValidUntil: now.Add(Lifetime), Detail: "Exact USD stock identity could not be resolved."}
}
