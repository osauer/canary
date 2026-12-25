// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/datahealth"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestDataHealthInstrumentAbsenceDoesNotCreateOrDegradeSource(t *testing.T) {
	now := time.Now()
	s := &Server{now: func() time.Time { return now }}
	live := &rpc.Quote{Price: new(100.0), DataType: rpc.MarketDataLive, ReceivedAt: now}
	s.observeQuoteHealth(rpc.ContractParams{Symbol: "SYNTHETIC_LIVE"}, live, nil, nil, broker.SessionBinding{})
	before := s.marketCaches.dataHealth.Feed(datahealth.QuoteSource, now, s.historicalBarFarmOutage)
	for i := range 100 {
		contract := rpc.ContractParams{Symbol: fmt.Sprintf("SYNTHETIC_INACTIVE_%d", i)}
		s.observeQuoteHealth(contract, nil, ibkr.ErrSymbolInactive, nil, broker.SessionBinding{})
		s.observeQuoteHealth(contract, nil, nil, nil, broker.SessionBinding{})
		s.charts().Follow(rpc.MarketHistoryParams{Contract: rpc.ContractParams{Symbol: contract.Symbol, SecType: "STK", Exchange: "SMART", Currency: "USD"}, Range: "1Y"})
	}
	if after := s.marketCaches.dataHealth.Feed(datahealth.QuoteSource, now, s.historicalBarFarmOutage); !reflect.DeepEqual(before, after) || after.State != "current" {
		t.Fatalf("instrument absence changed source: %+v", after)
	}
	rows, _ := s.collectDataHealth(now)
	for _, row := range rows {
		if strings.HasPrefix(row.ID, "quote:") || strings.HasPrefix(row.ID, "history:") || row.ID == "portfolio_scope" {
			t.Fatal("instrument requirement entered source catalogue")
		}
	}
	raw, _ := json.Marshal(rows)
	if strings.Contains(string(raw), "SYNTHETIC_") {
		t.Fatal("instrument identity escaped into health report")
	}
	if !s.charts().Waiting(now) {
		t.Fatal("source fix removed the actual chart owner's interests")
	}
}

func TestDataHealthCatalogueUsesProducerSourceIdentity(t *testing.T) {
	now := time.Now()
	s := &Server{now: func() time.Time { return now }}
	s.marketCaches.dataHealth.RecordEvents(rpc.MarketEventsResult{AsOf: now, SourceHealth: []rpc.SourceHealth{{Source: "borrow_fee", Status: rpc.SourceStatusOK, AsOf: now, RefreshState: rpc.SourceRefreshNotDue}}}, nil, broker.SessionBinding{}, s.orderNow)
	rows, _ := s.collectDataHealth(now)
	matched := 0
	for _, row := range rows {
		if row.ID == "events:borrow_fees" {
			t.Fatal("catalogue invented a different producer identity")
		}
		if row.ID == "events:borrow_fee" {
			matched++
			if row.State != "not_due" || row.Name != "Borrow fees" || row.Provider != "IBKR" {
				t.Fatalf("producer state or source identity lost: %+v", row)
			}
		}
	}
	if matched != 1 {
		t.Fatal("source omitted or duplicated")
	}
}
