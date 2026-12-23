// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

func recoveryStore(t *testing.T) (*riskcapital.Store, *risk.Constitution, *time.Time) {
	t.Helper()
	now := time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	core, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Close() })
	raw, err := json.Marshal(riskcapital.SQLiteDocument{Version: riskcapital.SQLiteDocVer, State: riskcapital.StateFileV1{Version: riskcapital.StateVer}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := core.CompareAndSwapStateDocument(t.Context(), corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: stateio.StateKindRiskCapital, JSON: raw}); err != nil {
		t.Fatal(err)
	}
	st := riskcapital.NewStore(func() time.Time { return now }, nil)
	if err := st.BindCore(t.Context(), core); err != nil {
		t.Fatal(err)
	}
	c := testConstitutionV3()
	c.Drawdown.Release = risk.DrawdownReleaseAutomatic
	if _, err := st.ApplyCapitalEventForPolicyScope(rpc.CapitalEventParams{Type: "reconcile"}, rpc.OrderOriginHumanTTY, c, testLiveObserveScope); err != nil {
		t.Fatal(err)
	}
	st.Observe(260000, now, c, testLiveObserveScope, true)
	now = now.Add(time.Minute)
	st.Observe(240000, now, c, testLiveObserveScope, true)
	if !st.StateForTest().BlockLatched {
		t.Fatal("fixture did not breach")
	}
	return st, c, &now
}

func recoveryEvents(t *testing.T, st *riskcapital.Store) int {
	t.Helper()
	events, err := riskcapital.LoadCoreEventsForScope(t.Context(), st.CoreStoreForTest(), st.ScopeKeyForTest(), stateio.CoreEventRiskPolicy)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, event := range events {
		var row map[string]any
		if err := json.Unmarshal(event.PayloadJSON, &row); err != nil {
			t.Fatal(err)
		}
		if row["kind"] == "drawdown_latch_recovered" {
			n++
		}
	}
	return n
}
