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
