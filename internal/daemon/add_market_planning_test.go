// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

func TestAddCallPlanRejectsClosedOrUnknownCalendarBeforePreview(t *testing.T) {
	for _, at := range []time.Time{time.Date(2026, 10, 22, 23, 0, 0, 0, time.UTC), time.Date(2029, 1, 2, 16, 0, 0, 0, time.UTC)} {
		t.Run(at.Format(time.RFC3339), func(t *testing.T) {
			s := newTestServer(t)
			s.now = func() time.Time { return at }
			raw, _ := json.Marshal(rpc.AddCallPlanParams{Contract: rpc.ContractParams{ConID: 10110, Symbol: "SYNTH", SecType: "OPT", Expiry: time.Now().AddDate(0, 0, 30).Format("20060102"), Strike: 110, Right: "C", Multiplier: 100, Currency: "USD", Exchange: "SMART", TradingClass: "SYNTH"}, Budget: 5000, LimitPrice: 1.01})
			got, err := s.handleAddCallPlan(t.Context(), &rpc.Request{Params: raw})
			if got != nil || err == nil || !strings.Contains(err.Error(), "Options session must be open to plan a call") {
				t.Fatalf("closed or unknown calendar reached preview authority: got=%+v err=%v", got, err)
			}
		})
	}
}
