// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package accountday

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

func equitySession(t *testing.T, date string) marketcal.Session {
	t.Helper()
	day, err := time.Parse(time.DateOnly, date)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := marketcal.New().SessionAt(marketcal.MarketUSEquity, day.Add(17*time.Hour))
	if err != nil || sess.State != marketcal.StateRegular || sess.Date != date {
		t.Fatalf("session %s = %+v, %v", date, sess, err)
	}
	return sess
}

func openTestStore(t *testing.T, path string) *corestore.Store {
	t.Helper()
	store, err := corestore.Open(t.Context(), corestore.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestAccountIntradayAuthorityKeepsOnePointPerBucketTwoSessionsAndSurvivesRestart(t *testing.T) {
	path := filepath.Join(privateTestDir(t), "daemon.db")
	store := openTestStore(t, path)
	first := Samples{}
	if err := first.Bind(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	key := SourceKey(ScopeSource(stateio.BrokerScope{Account: "U1234567", Mode: rpc.AccountModeLive}))
	thursday, friday := equitySession(t, "2026-10-22"), equitySession(t, "2026-10-23")
	add := func(sess marketcal.Session, offset time.Duration, value float64, currency string) bool {
		t.Helper()
		ok, err := first.Record(t.Context(), key, sess, currency, rpc.AccountIntradayPoint{At: sess.Open.Add(offset), Value: value}, sess.Open.Add(offset))
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !add(thursday, 10*time.Second, 100, "EUR") || !add(thursday, 6*time.Minute, 101, "EUR") {
		t.Fatal("first Thursday points refused")
	}
	if add(thursday, 7*time.Minute, 102, "EUR") {
		t.Fatal("a second point in a held bucket was admitted")
	}
	if !first.HasBucket(key, thursday, 1) || first.HasBucket(key, thursday, 2) {
		t.Fatal("bucket bookkeeping is wrong")
	}
	if add(thursday, 20*time.Minute, 103, "USD") {
		t.Fatal("a point in another currency joined the session")
	}
	if !add(friday, 40*time.Minute, 110, "EUR") {
		t.Fatal("the next session's first point was refused")
	}
	if add(thursday, 30*time.Minute, 104, "EUR") {
		t.Fatal("an older session reopened behind a newer one")
	}
	monday := equitySession(t, "2026-10-26")
	if !add(monday, 0, 120, "EUR") {
		t.Fatal("Monday's opening point was refused")
	}
	doc, ok, err := store.GetStateDocument(t.Context(), stateio.DaemonStateScope, samplesKind)
	if err != nil || !ok || bytes.Contains(doc.JSON, []byte("U1234567")) {
		t.Fatalf("persisted document missing or carries the account identity: ok=%v err=%v", ok, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := openTestStore(t, path)
	t.Cleanup(func() { _ = reopened.Close() })
	restarted := Samples{}
	if err := restarted.Bind(t.Context(), reopened); err != nil {
		t.Fatal(err)
	}
	got := Rows(restarted.SessionsFor(key))
	if len(got) != 2 || got[0].Date != "2026-10-26" || got[1].Date != "2026-10-23" {
		t.Fatalf("retained sessions = %+v, want Monday then Friday", got)
	}
	if got[0].OpeningValue == nil || *got[0].OpeningValue != 120 || got[0].IntervalSeconds != 300 {
		t.Fatalf("Monday opening = %+v", got[0])
	}
	if got[1].OpeningValue != nil || len(got[1].Points) != 1 {
		t.Fatalf("a late first point stood in for Friday's opening: %+v", got[1])
	}
}

func TestAccountIntradayAuthorityRejectsMalformedState(t *testing.T) {
	for name, doc := range map[string]samplesDocument{
		"version":  {Version: 2},
		"scope":    {Version: 1, Scopes: map[string]scopeSamples{"U1234567": {}}},
		"currency": {Version: 1, Scopes: map[string]scopeSamples{SourceKey("x"): {Sessions: []Session{{Date: "2026-10-23", Open: time.Unix(1, 0), Close: time.Unix(2, 0)}}}}},
		"value": {Version: 1, Scopes: map[string]scopeSamples{SourceKey("x"): {Sessions: []Session{{Date: "2026-10-23", Open: time.Unix(1, 0), Close: time.Unix(2, 0), BaseCurrency: "EUR",
			Points: []rpc.AccountIntradayPoint{{At: time.Unix(1, 0), Value: 0}}}}}}},
	} {
		if err := validateSamples(doc); err == nil {
			t.Errorf("%s: malformed state accepted", name)
		}
	}
}
