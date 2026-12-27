// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/dial"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestRevisionsSubscribeStreamsBaselineAndCoalescedMutations(t *testing.T) {
	dir := shortTempDir(t)
	t.Setenv("XDG_STATE_HOME", dir)
	sockPath := filepath.Join(dir, "rev.sock")
	tlsFalse := false
	cfg := &config.Resolved{
		Gateway: config.Gateway{Host: "127.0.0.1", Port: new(4002), ClientID: new(99), TLS: &tlsFalse},
	}
	cfg.Daemon.SetIdleTimeout(0)
	srv := New(Options{
		Config:              cfg,
		SocketPath:          sockPath,
		Version:             "test",
		Logger:              NewLogger(&bytes.Buffer{}, "error"),
		StateDatabasePath:   filepath.Join(dir, "daemon.db"),
		DisableMacroSources: true,
	})
	srv.orders.orderJournal = orderbook.NewOrderJournalStore(filepath.Join(dir, "order-journal.jsonl"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		srv.Stop()
		<-errCh
	})

	var conn *dial.Conn
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var err error
		conn, err = dial.Connect(sockPath)
		if err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if conn == nil {
		t.Fatal("daemon socket did not open")
	}
	defer conn.Close()

	frames := make(chan rpc.SurfaceRevisionFrame, 4)
	streamCtx, streamCancel := context.WithTimeout(ctx, 5*time.Second)
	defer streamCancel()
	done := make(chan error, 1)
	go func() {
		done <- conn.Stream(streamCtx, rpc.MethodRevisionsSubscribe, nil, func(raw json.RawMessage) error {
			var frame rpc.SurfaceRevisionFrame
			if err := json.Unmarshal(raw, &frame); err != nil {
				return err
			}
			frames <- frame
			return nil
		})
	}()

	var first rpc.SurfaceRevisionFrame
	select {
	case first = <-frames:
	case <-time.After(2 * time.Second):
		t.Fatal("did not receive initial baseline revision frame")
	}
	if first.Version != 1 || first.Sequence != 1 || first.Surfaces["watchlist"] == 0 || len(first.Changed) != 0 {
		t.Fatalf("unexpected initial revision frame: %+v", first)
	}

	srv.noteMethodRevision(rpc.MethodWatchlistReplace)
	var second rpc.SurfaceRevisionFrame
	select {
	case second = <-frames:
	case <-time.After(2 * time.Second):
		t.Fatal("did not receive coalesced revision frame after mutation")
	}
	if second.Sequence != 2 || second.Generation != first.Generation ||
		second.Surfaces["watchlist"] <= first.Surfaces["watchlist"] ||
		!slices.Contains(second.Changed, "watchlist") || !slices.Contains(second.Changed, "opportunities") {
		t.Fatalf("unexpected mutation revision frame: %+v", second)
	}

	streamCancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not exit on cancellation")
	}
}

// The proposal engine refreshes about twice a minute with nothing traded.
// Subscribers re-read every surface a frame names, the brief among them, so a
// refresh may name only what it changed.
func TestProposalRefreshAnnouncesOnlyWhatItChanged(t *testing.T) {
	engine := &proposalEngine{}
	srv := &Server{}
	srv.engines.tradeProposals = engine
	serve := func(asOf time.Time, actionable int) {
		engine.mu.Lock()
		defer engine.mu.Unlock()
		engine.snapshot.AsOf, engine.snapshot.Counts.Actionable = asOf, actionable
		// A refresh allocates the money sums again, with the same values.
		engine.snapshot.Counts.ThetaPerDayBase = new(12.5)
	}
	at := time.Date(2026, 9, 1, 14, 0, 0, 0, time.UTC)
	serve(at, 1)
	before := srv.currentBookRevision()
	if changed := srv.currentBookRevision().changedSince(before); len(changed) != 0 {
		t.Fatalf("nothing happened, announced %v", changed)
	}
	serve(at.Add(30*time.Second), 1)
	refreshed := srv.currentBookRevision()
	if changed := refreshed.changedSince(before); !slices.Equal(changed, []string{"proposals"}) {
		t.Fatalf("a refresh with the same counts announced %v", changed)
	}
	serve(at.Add(time.Minute), 2)
	recounted := srv.currentBookRevision()
	if changed := recounted.changedSince(refreshed); !slices.Equal(changed, []string{"proposals", "brief"}) {
		t.Fatalf("new proposal counts announced %v", changed)
	}
	moved := recounted
	moved.book = "another book"
	for _, surface := range []string{"account", "positions", "orders", "proposals", "rules", "brief"} {
		if !slices.Contains(moved.changedSince(recounted), surface) {
			t.Errorf("a changed book did not announce %s", surface)
		}
	}
}
