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
)

func TestDailyPnLCloseCaptureAuthorityPersistsAcrossRestart(t *testing.T) {
	databasePath := filepath.Join(privateTestDir(t), "daemon.db")
	store, err := corestore.Open(t.Context(), corestore.Options{Path: databasePath})
	if err != nil {
		t.Fatal(err)
	}
	first := Closes{}
	if err := first.Bind(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	source := "paper|DU123"
	capture := Capture{
		SessionKey: "2026-07-31", DailyPnL: -433.7, BaseCurrency: "EUR",
		SessionClose: time.Date(2026, 7, 31, 20, 0, 0, 0, time.UTC),
		CapturedAt:   time.Date(2026, 7, 31, 20, 0, 9, 0, time.UTC),
	}
	if err := first.Keep(t.Context(), source, capture); err != nil {
		t.Fatal(err)
	}
	doc, ok, err := store.GetStateDocument(t.Context(), stateio.DaemonStateScope, closesKind)
	if err != nil || !ok {
		t.Fatalf("persisted capture document missing: ok=%v err=%v", ok, err)
	}
	if bytes.Contains(doc.JSON, []byte("DU123")) {
		t.Fatalf("persisted capture exposed account identity: %s", doc.JSON)
	}

	drifted := capture
	drifted.DailyPnL = -500
	if err := first.Keep(t.Context(), source, drifted); err != nil {
		t.Fatal(err)
	}
	if got, _ := first.CaptureFor(source); got.DailyPnL != capture.DailyPnL {
		t.Fatalf("same-session recapture overwrote the close print: %+v", got)
	}

	liveCapture := capture
	liveCapture.DailyPnL = 12
	if err := first.Keep(t.Context(), "live|U999", liveCapture); err != nil {
		t.Fatal(err)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	restartedStore, err := corestore.Open(t.Context(), corestore.Options{Path: databasePath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restartedStore.Close() })
	restarted := Closes{}
	if err := restarted.Bind(t.Context(), restartedStore); err != nil {
		t.Fatal(err)
	}
	got, ok := restarted.CaptureFor(source)
	if !ok || got != capture {
		t.Fatalf("restarted capture = %+v ok=%v, want %+v", got, ok, capture)
	}
	if live, ok := restarted.CaptureFor("live|U999"); !ok || live.DailyPnL != 12 {
		t.Fatalf("second scope capture = %+v ok=%v", live, ok)
	}

	next := capture
	next.SessionKey = "2026-08-03"
	next.DailyPnL = 88.25
	if err := restarted.Keep(t.Context(), source, next); err != nil {
		t.Fatal(err)
	}
	if got, _ := restarted.CaptureFor(source); got.SessionKey != "2026-08-03" || got.DailyPnL != 88.25 {
		t.Fatalf("newer session did not replace retained capture: %+v", got)
	}
}
