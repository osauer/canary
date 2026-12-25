// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/datahealth"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestDataHealthUnknownCoverageAndPassiveRead(t *testing.T) {
	now := time.Date(2026, 9, 15, 6, 0, 0, 0, time.UTC)
	s := &Server{now: func() time.Time { return now }}
	r, err := s.handleDataHealth(rpc.DataHealthParams{})
	if err != nil {
		t.Fatal(err)
	}
	if r.Summary.Unverified < 11 || r.Summary.Current != 6 || r.ScopeState != "unknown" {
		t.Fatalf("cold coverage: %+v", r.Summary)
	}
	if r.Summary.Problems != 2 {
		t.Fatalf("connection and reporting causes should remain distinct: %+v", r.Summary)
	}
	if _, err := s.requestDataHealthCheck(); err == nil || s.connector != nil || s.charts().Waiting(time.Now()) {
		t.Fatal("passive report started acquisition")
	}
	first := r
	now = now.Add(10 * time.Second)
	for r.NextOffset != nil {
		r, err = s.handleDataHealth(rpc.DataHealthParams{Offset: *r.NextOffset, Revision: first.Revision, Limit: 3})
		if err != nil {
			t.Fatal(err)
		}
		if r.Revision != first.Revision || r.AsOf != first.AsOf || r.Summary != first.Summary {
			t.Fatal("mixed report revisions")
		}
	}
	_, err = s.handleDataHealth(rpc.DataHealthParams{Revision: "missing", Offset: 2})
	if err == nil {
		t.Fatal("unknown revision accepted")
	}
	now = now.Add(3 * time.Minute)
	if _, err := s.handleDataHealth(rpc.DataHealthParams{Revision: first.Revision}); err == nil {
		t.Fatal("expired revision accepted without an intervening fresh report")
	}
	if result := s.runDataHealthCheck(context.Background()); result.Checked != 0 || result.Deferred != 1 {
		t.Fatalf("offline check: %+v", result)
	}
}

func TestDataHealthHistoryRestoresNoCurrentAccess(t *testing.T) {
	s, now := storedServer(t), time.Date(2026, 9, 11, 21, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	row := rpc.DataSourceHealth{ID: datahealth.QuoteSource, Name: "IBKR quote feed", State: "limited", DataType: "delayed-frozen", CheckedAt: now, ReceivedAt: now, ValidUntil: now.Add(time.Minute), Access: &rpc.DataAccessObservation{Code: 354, Reason: "not_subscribed", ObservedAt: now}}
	s.marketCaches.dataHealth.RecordRetained(&row, s.orderNow())
	s.marketCaches.dataHealth.RecordRetained(&rpc.DataSourceHealth{ID: "account", Name: "Account fields", Required: true, State: "current", CheckedAt: now}, s.orderNow())
	s.marketCaches.dataHealth.PersistHistory(t.Context(), s.coreStore, s.orderNow)
	restarted := &Server{coreStore: s.coreStore, now: func() time.Time { return now.Add(time.Minute) }}
	restarted.loadDataHealthHistory()
	recovered, ok := restarted.marketCaches.dataHealth.Observed(row.ID, now.Add(time.Minute))
	if !ok || recovered.State != "unknown" || recovered.DataType != "" || recovered.Access != nil || recovered.LastSuccess != now || len(recovered.History) != 2 || recovered.History[1].Reason != "daemon_restart_observation_gap" {
		t.Fatalf("historical access restored as authority: %+v", recovered)
	}
	if recovered.History[0].Reason != "not_subscribed" || recovered.History[0].DataType != "delayed-frozen" {
		t.Fatal("diagnostic history lost the denied live attempt alongside successful delayed data")
	}
	rows, _ := restarted.collectDataHealth(now.Add(time.Minute))
	for _, source := range rows {
		if source.ID == "account" && (!source.Required || source.State != "unknown") {
			t.Fatal("restored chronology removed a required account capability from coverage")
		}
	}
}
