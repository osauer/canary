// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"crypto/sha256"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestEdgeProjectedEvidenceUsesTheSQLiteRestatementWinner(t *testing.T) {
	store, err := corestore.Open(t.Context(), corestore.Options{Path: privateStorePath(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	generated := time.Date(2026, time.August, 24, 12, 0, 0, 0, time.UTC)
	from, to := generated.AddDate(0, 0, -30), generated.AddDate(0, 0, -1)
	statement := func(price float64) flexstmt.Statement {
		return flexstmt.Statement{
			AccountID: "UEDGE1", FromDate: from, ToDate: to, WhenGenerated: generated, ManifestVersion: flexstmt.ManifestVersion,
			Trades: []*flexstmt.Trade{{RecordID: "same-record", AccountID: "UEDGE1", ConID: 123, ExecutedAt: from.Add(time.Hour), Price: new(price)}},
		}
	}
	lowDigest, highDigest := [sha256.Size]byte{1}, [sha256.Size]byte{2}
	files := []statementProjectionFile{
		{name: "lexically-larger-payload.xml", size: 1, digest: lowDigest, statements: []flexstmt.Statement{statement(999)}},
		{name: "authoritative-digest-winner.xml", size: 1, digest: highDigest, statements: []flexstmt.Statement{statement(1)}},
	}
	fileRows, days, records, versions, err := buildStatementProjection(files, generated, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReplaceStatementProjection(t.Context(), statementProjectionScope, fileRows, days, records, versions); err != nil {
		t.Fatal(err)
	}
	scope := stateio.BrokerScope{Account: "UEDGE1", Mode: rpc.AccountModeLive}
	evidence, err := loadStatementEvidence(t.Context(), store, statementProjectionScope, scope, "scope_synthetic")
	if err != nil {
		t.Fatal(err)
	}
	if len(evidence.Statements) != 1 || len(evidence.Statements[0].Trades) != 1 || evidence.Statements[0].Trades[0].Price == nil || *evidence.Statements[0].Trades[0].Price != 1 {
		t.Fatalf("Edge did not consume the current SQLite winner: %+v", evidence.Statements)
	}
	if !strings.HasPrefix(evidence.Fingerprint, "evidence_") {
		t.Fatalf("projection fingerprint=%q", evidence.Fingerprint)
	}
}

func TestInferEdgeBaseCurrencyUsesBrokerConversionEvidence(t *testing.T) {
	one := 1.0
	pointNine := .9
	if got := inferEdgeBaseCurrency([]flexstmt.Statement{{FXRates: []*flexstmt.FXRate{{ToCurrency: "EUR", Rate: &pointNine}}}}); got != "EUR" {
		t.Fatalf("conversion target base=%q", got)
	}
	if got := inferEdgeBaseCurrency([]flexstmt.Statement{{Trades: []*flexstmt.Trade{{Currency: "USD", FXRateToBase: &one}}}}); got != "USD" {
		t.Fatalf("identity-rate base=%q", got)
	}
	if got := inferEdgeBaseCurrency([]flexstmt.Statement{{Trades: []*flexstmt.Trade{{Currency: "USD", FXRateToBase: &one}, {Currency: "CAD", FXRateToBase: &one}}}}); got != "" {
		t.Fatalf("ambiguous identity-rate base=%q", got)
	}
}
