// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/flexstore"
	"github.com/osauer/canary/v5/internal/flexstmt"
)

// retainReport judges raw against every report the selection holds.
func retainReport(ctx context.Context, raw []byte, selection flexstore.Selection, historical bool) (flexFetchOutcome, error) {
	return retainFlexStatementAgainst(ctx, raw, selection, historical, func(ctx context.Context) ([]flexstmt.Statement, []string, error) {
		return (&flexstore.Cache{}).Load(ctx, nil, selection)
	})
}

// emptyReport is a complete report without activity, generated on 24 August.
func emptyReport(from, to string) []byte {
	return []byte(`<?xml version="1.0" encoding="UTF-8"?>
<FlexQueryResponse><FlexStatements count="1"><FlexStatement accountId="REDACTED" fromDate="` + from + `" toDate="` + to + `" whenGenerated="20260824;120000">
<Trades></Trades>
<SecuritiesInfo></SecuritiesInfo>
<OpenPositions></OpenPositions>
<OptionEAE></OptionEAE>
<CorporateActions></CorporateActions>
<Transfers></Transfers>
<CashTransactions></CashTransactions>
<EquitySummaryInBase><EquitySummaryByReportDateInBase reportDate="20260824" total="100"/></EquitySummaryInBase>
</FlexStatement></FlexStatements></FlexQueryResponse>`)
}

// IBKR re-serves a report it generated earlier when it is asked again soon
// after. A copy Canary already holds is that report, not stale evidence, even
// when newer reports of other ranges arrived since: a manual refresh once got
// back the morning's daily report, was refused as older than the FX
// backfill's single-day reports fetched two minutes after it, and turned a
// current statement status into a half-hourly retry saying the report was
// not published. A different, older generation is still refused.
func TestFlexRetentionAcceptsAReservedHeldCopy(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	selection := flexstore.Selection{ActiveQueryFingerprint: flexstore.QueryFingerprint("synthetic-query")}
	daily := []byte(strings.ReplaceAll(string(emptyReport("20260720", "20260824")), "20260824;120000", "20260825;023400"))
	first, err := retainReport(t.Context(), daily, selection, false)
	if err != nil {
		t.Fatal(err)
	}
	single := []byte(strings.ReplaceAll(string(emptyReport("20260820", "20260820")), "20260824;120000", "20260825;023600"))
	if _, err := retainReport(t.Context(), single, selection, true); err != nil {
		t.Fatal(err)
	}
	again, err := retainReport(t.Context(), daily, selection, false)
	if err != nil {
		t.Fatalf("a re-served copy of a held daily report was refused: %v", err)
	}
	if again.Path != first.Path {
		t.Fatalf("re-served copy stored again: %s, held %s", again.Path, first.Path)
	}
	older := []byte(strings.ReplaceAll(string(daily), "20260825;023400", "20260825;013400"))
	if _, err := retainReport(t.Context(), older, selection, false); err == nil {
		t.Fatal("an older generation not held was accepted")
	}
}

func TestFXHistoricalRetentionScopesGeneration(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	selection := flexstore.Selection{ActiveQueryFingerprint: flexstore.QueryFingerprint("synthetic-query")}
	annual := emptyReport("20260101", "20260824")
	if _, err := retainReport(t.Context(), annual, selection, false); err != nil {
		t.Fatal(err)
	}
	cached := []byte(strings.ReplaceAll(string(emptyReport("20260820", "20260820")), "20260824;120000", "20260821;120000"))
	if _, err := retainReport(t.Context(), cached, selection, false); err == nil {
		t.Fatal("ordinary freshness guard bypassed")
	}
	if _, err := retainReport(t.Context(), cached, selection, true); err != nil {
		t.Fatal("cached historic day refused", err)
	}
	older := []byte(strings.ReplaceAll(string(cached), "20260821;120000", "20260820;120000"))
	if _, err := retainReport(t.Context(), older, selection, true); err == nil {
		t.Fatal("older generation of same daily scope accepted")
	}
	otherQuery := flexstore.Selection{ActiveQueryFingerprint: flexstore.QueryFingerprint("other-synthetic-query")}
	if _, err := retainReport(t.Context(), older, otherQuery, true); err != nil {
		t.Fatal("other query's generation contaminated scope", err)
	}
}
