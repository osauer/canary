// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/flexfetch"
	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestFXAcquisitionRequiresRequestedRangeAndSharedLane(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	day := time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)
	srv := &Server{cfg: &config.Resolved{Flex: config.Flex{Enabled: true, QueryID: "synthetic-query"}}}
	srv.testSeams.flexRawDateRangeLockedFn = func(_ context.Context, from, to time.Time, _ int, query, token string) ([]byte, error) {
		requireFlexLaneHeld(t, srv, "historical fetch outside shared lane")
		return reportingFlexFixture("20260819", "20260819"), nil
	}
	if _, err := srv.fetchFXStatement(t.Context(), day, day); err == nil {
		t.Fatal("off-day broker report retained as requested day")
	}
}

// fxWorkerHarness is a Flex-enabled daemon whose retained statements are
// projected into SQLite. The historical fetch lane is a probe: reaching it
// proves the worker accepted its evidence read, and it holds the lane until
// the worker stops so nothing after that read is logged before the test looks.
type fxWorkerHarness struct {
	s       *Server
	log     *lockedBuffer
	dir     string
	fetched chan struct{}
}

func newFXWorkerHarness(t *testing.T) *fxWorkerHarness {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir, err := flexstatements.Dir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	h := &fxWorkerHarness{log: &lockedBuffer{}, dir: dir, fetched: make(chan struct{}, 1)}
	h.save(t, "20260824-043346", reportingFlexFixture("20260801", "20260824"))
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 8, 25, 4, 33, 50, 0, time.UTC)
	h.s = &Server{
		cfg:       &config.Resolved{Flex: config.Flex{Enabled: true, QueryID: "123"}, Gateway: config.Gateway{Account: "DU-SYNTHETIC", Port: new(7497)}},
		coreStore: store,
		now:       func() time.Time { return now },
		logger:    NewLogger(h.log, "info"),
	}
	if err := h.s.refreshStatementProjection(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.s.testSeams.flexRawDateRangeLockedFn = func(ctx context.Context, _, _ time.Time, _ int, _, _ string) ([]byte, error) {
		select {
		case h.fetched <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return h
}

// save writes a retained report the way the daily Flex check does, without
// refreshing the SQLite projection.
func (h *fxWorkerHarness) save(t *testing.T, stamp string, raw []byte) {
	t.Helper()
	name := "flex-" + flexstatements.QueryFingerprint("123") + "-" + stamp + ".xml"
	if err := os.WriteFile(filepath.Join(h.dir, name), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// firstTick starts the worker and returns once its first evidence read has
// settled: it either reached the fetch lane or recorded a failure.
func (h *fxWorkerHarness) firstTick(t *testing.T) (reachedFetch bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() {
		cancel()
		stopped := make(chan struct{})
		go func() { h.s.bgWG.Wait(); close(stopped) }()
		select {
		case <-stopped:
		case <-time.After(10 * time.Second):
			t.Error("FX worker did not stop")
		}
	})
	h.s.startFXWorker(ctx)
	deadline := time.After(10 * time.Second)
	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case <-h.fetched:
			return true
		case <-poll.C:
			if _, reason := h.s.flex.fxBackfill.Progress(); reason != "" {
				return false
			}
		case <-deadline:
			t.Fatal("FX worker did not settle its first evidence read")
		}
	}
}

// The daily Flex check saves its report under the shared lane, releases it
// and only then refreshes the SQLite projection. An FX tick in that window
// sees saved files the projection does not list yet; that is the projection
// catching up, not a backfill failure.
func TestFXBackfillWaitsOutProjectionCatchUp(t *testing.T) {
	h := newFXWorkerHarness(t)
	h.save(t, "20260825-043346", reportingFlexFixture("20260802", "20260825"))
	reached := h.firstTick(t)
	if out := h.log.String(); strings.Contains(out, "level=WARN") {
		t.Fatalf("projection catch-up warned: %q", out)
	}
	result, err := h.s.handleFX(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result.Backfill.Reason != "" || !reached {
		t.Fatalf("backfill reason=%q reached fetch=%v; want the tick to proceed", result.Backfill.Reason, reached)
	}
}

// A retained report that does not parse is left out of the projection, so
// files and SQLite stay apart after the reconcile and the backfill refuses to
// build on them. The warnings name the file and never quote broker values from
// the parse error.
func TestFXBackfillWarnsWhenProjectionStaysBehind(t *testing.T) {
	h := newFXWorkerHarness(t)
	const sentinel = "U1234567"
	corrupt := []byte(strings.Replace(string(reportingFlexFixture("20260802", "20260825")),
		"<Trades></Trades>", `<Trades><Trade conid="`+sentinel+`"/></Trades>`, 1))
	if _, err := flexstmt.Parse(corrupt); err == nil || !strings.Contains(err.Error(), sentinel) {
		t.Fatalf("fixture must fail to parse with the raw value quoted: %v", err)
	}
	h.save(t, "20260825-043346", corrupt)
	if h.firstTick(t) {
		t.Fatal("worker accepted evidence the projection does not hold")
	}
	out := h.log.String()
	if strings.Count(out, "level=WARN") != 2 || strings.Count(out, "20260825-043346.xml cannot be read and is left out") != 1 || strings.Count(out, "FX backfill: ") != 1 {
		t.Fatalf("the unreadable report must be named once and the backfill warn once: %q", out)
	}
	if strings.Contains(out, sentinel) {
		t.Fatalf("warning quoted a broker value: %q", out)
	}
	result, err := h.s.handleFX(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result.Backfill.Reason == "" {
		t.Fatal("persistent mismatch left no backfill reason")
	}
}

// The worker itself asks once with an expired token, says so, and still
// answers the owner's own backfill.
func TestFXWorkerParksOnAnExpiredToken(t *testing.T) {
	h := newFXWorkerHarness(t)
	h.s.testSeams.flexRawDateRangeLockedFn = func(context.Context, time.Time, time.Time, int, string, string) ([]byte, error) {
		h.fetched <- struct{}{}
		return nil, &flexfetch.Failure{Reason: rpc.ReconReportReasonTokenExpired, BrokerCode: "1012", Detail: "IBKR Flex token has expired"}
	}
	h.firstTick(t)
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(h.log.String(), "stopped until the reporting setup is fixed") {
		if time.Now().After(deadline) {
			t.Fatalf("no parked line: %q", h.log.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.s.startFXWorker(t.Context())
	select {
	case <-h.fetched:
	case <-time.After(10 * time.Second):
		t.Fatal("the owner's backfill did not wake a parked worker")
	}
}
