// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestDelayedCloseSuppliesDisplayAndRecoveryStatus(t *testing.T) {
	received := time.Date(2026, 9, 15, 5, 34, 0, 0, time.UTC)
	md := &ibkr.MarketData{Close: 100, CloseAt: received, FeedType: 4}
	snapshot := ibkr.DisplaySnapshot{Quotes: map[string]*ibkr.MarketData{"key": md}, DataTypes: map[string]int{"key": 4}}
	holds := []displayHold{{item: displayInstrument{contract: ibkr.Contract{Symbol: "SYNTH", SecType: "IND", Currency: "USD"}}, cacheKey: "key"}}
	out := projectDisplay(snapshot, holds, rpc.AccountDataScope{}, nil)
	q := out.Quotes[0]
	if q.Price == nil || *q.Price != 100 || q.PriceSource != "prev_close" || q.DataType != rpc.MarketDataDelayedFrozen || !q.TradeAt.IsZero() || q.PriceReceivedAt != received {
		t.Fatalf("bad delayed display: %+v", q)
	}
	rows := statusMarketDataAccess([]ibkr.MarketDataAbsenceError{{Key: "SYNTH|IND|NASDAQ", Code: 354, FallbackDataType: 4, FallbackReceivedAt: received}})
	if len(rows) != 1 || rows[0].FallbackDataType != rpc.MarketDataDelayedFrozen || rows[0].FallbackReceivedAt != received {
		t.Fatalf("bad recovery status: %+v", rows)
	}
}
