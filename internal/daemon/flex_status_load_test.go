// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestFlexStatusUsesCommittedProjectionUnderPollingLoad(t *testing.T) {
	now := berlinTestTime(t, 2026, 9, 19, 7, 7)
	s, _ := newFlexScheduleTestServer(t, &now)
	name := "flex-" + flexstatements.QueryFingerprint("daily-report") + "-friday.xml"
	writeFlexFixture(t, name, "20260919;070700", "20250919", "20260918", "")
	persistFlexScheduleTestState(t, s, flexCheckDocument{
		Stage: rpc.ReconReportStateCurrent, LastAttempt: now, LastSuccess: now,
		TargetDate: utcDate(2026, 9, 18), CoverageTo: utcDate(2026, 9, 18),
	})
	// Status describes committed evidence. It must neither parse mutable input
	// nor acquire the parser's resource slot on each poll.
	dir, _ := flexstatements.Dir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("incomplete incoming XML"), 0600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 160 {
		wg.Go(func() {
			status := s.flexFetchStatusAt(now)
			if status.State != rpc.ReconReportStateCurrent || !status.CoverageTo.Equal(utcDate(2026, 9, 18)) {
				t.Errorf("status lost committed evidence: %+v", status)
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("health polling did not complete promptly")
	}
	// A report that no longer parses is set aside and named, and what it
	// stated is retracted with it.
	if err := s.refreshStatementProjection(t.Context()); err != nil {
		t.Fatal(err)
	}
	if sub, ok := s.statementsSubsystemHealth(); !ok || !strings.Contains(sub.Message, name) {
		t.Fatalf("unreadable report: %+v, want it named", sub)
	}
	if reporting, err := s.handleReportingStatus(t.Context()); err != nil || reporting.Evidence.State != rpc.ReportingEvidenceDegraded {
		t.Fatalf("reporting status beside an unreadable report: %+v, %v; want degraded evidence", reporting, err)
	}
	if err := os.Remove(filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
	if err := s.refreshStatementProjection(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := s.flexFetchStatusAt(now); !got.CoverageTo.IsZero() || got.State == rpc.ReconReportStateCurrent {
		t.Fatalf("removed projection remains current: %+v", got)
	}
}
