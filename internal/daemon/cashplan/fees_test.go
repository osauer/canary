// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
)

// An implausible rate is never stored, and one found in the document is
// dropped on load rather than ranking bills.
func TestCashSweepFeeRateRefusesImplausibleValues(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	core, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(dir, "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	var m FeeMemory
	if err := m.Bind(t.Context(), core); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 10, 23, 15, 0, 0, 0, time.UTC)
	for _, bad := range []FeeRate{{PerFace: -0.001, ObservedAt: at}, {PerFace: math.NaN(), ObservedAt: at}, {PerFace: math.Inf(1), ObservedAt: at}, {PerFace: 0.001}} {
		if err := m.Note(t.Context(), "USD|us_tbill", bad); err != nil {
			t.Fatal(err)
		}
	}
	if got := m.Snapshot(); len(got) != 0 {
		t.Fatalf("implausible rates kept: %v", got)
	}
	if err := m.Note(t.Context(), "EUR|de_bubill", FeeRate{PerFace: 0.0004, ObservedAt: at}); err != nil {
		t.Fatal(err)
	}
	doc, _, err := core.GetStateDocument(t.Context(), stateio.DaemonStateScope, feeRatesKind)
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"EUR|de_bubill":{"fee_per_face":0.0004,"observed_at":"2026-10-23T15:00:00Z"},"USD|us_tbill":{"fee_per_face":-1,"observed_at":"2026-10-23T15:00:00Z"}}`)
	if _, err := core.CompareAndSwapStateDocument(t.Context(), corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: feeRatesKind, ExpectedRevision: doc.Revision, JSON: raw}); err != nil {
		t.Fatal(err)
	}
	var reloaded FeeMemory
	if err := reloaded.Bind(t.Context(), core); err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Snapshot(); len(got) != 1 || got["EUR|de_bubill"] != 0.0004 {
		t.Fatalf("reloaded rates %v, want only the plausible EUR rate", got)
	}
}
