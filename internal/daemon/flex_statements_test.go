// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/flexstmt"
)

func TestRetainedFlexReadersShareParsingWithoutSharingAcceptance(t *testing.T) {
	s, scope, now := flexCashSourceTestServer(t)
	raw := syntheticFlexCashSourceXML(scope.Account, "20260930", "20260930", "20261001;003000", "11000")
	// Real statements carry large sections irrelevant to a given reader. All
	// readers must avoid decoding these again once their exact bytes are known.
	extra := "<Unused>" + strings.Repeat(`<Row value="fixture"/>`, 1000) + "</Unused>"
	raw = []byte(strings.Replace(string(raw), "</FlexStatement>", extra+"</FlexStatement>", 1))
	path := acceptSyntheticFlexCash(t, s, raw)
	read := func() {
		t.Helper()
		if got, problems, err := s.loadActiveRetainedFlexStatementsContext(t.Context(), nil); err != nil || len(problems) != 0 || len(got) != 1 {
			t.Fatalf("reconciliation reader: problems=%v err=%v", problems, err)
		}
		if got, err := s.fxStatements(t.Context()); err != nil || len(got) != 1 {
			t.Fatalf("FX reader: %v", err)
		}
		if got, err := s.flexSettledCashBaseline(scope, now); err != nil || got.Currencies["EUR"].EndingSettledCash == nil || *got.Currencies["EUR"].EndingSettledCash != 11000 {
			t.Fatalf("cash reader: %v", err)
		}
	}
	read()
	cold := testing.AllocsPerRun(1, func() {
		if _, err := flexstmt.ParseContext(t.Context(), raw); err != nil {
			t.Fatal(err)
		}
	})
	warm := testing.AllocsPerRun(3, read)
	if warm >= cold/10 {
		t.Fatalf("recurring readers still parse accepted XML: warm %.0f, full parse %.0f allocations", warm, cold)
	}
	t.Logf("all recurring readers: warm %.0f, full parse %.0f allocations", warm, cold)
	// Reconciliation may read a replacement before ingestion accepts it. Even
	// if that populated the shared parse cache, neither cash nor FX may use it.
	changed := []byte(strings.Replace(string(raw), `endingSettledCash="11000"`, `endingSettledCash="12000"`, 1))
	if err := os.WriteFile(path, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, problems, err := s.loadActiveRetainedFlexStatementsContext(t.Context(), nil); err != nil || len(problems) != 0 || len(got) != 1 {
		t.Fatalf("changed raw evidence: problems=%v err=%v", problems, err)
	}
	if _, err := s.fxStatements(t.Context()); !errors.Is(err, flexstatements.ErrInventoryChanged) {
		t.Fatalf("unaccepted cached bytes certified FX: %v", err)
	}
	if _, err := s.flexSettledCashBaseline(scope, now); err == nil {
		t.Fatal("unaccepted cached bytes certified settled cash")
	}
}

// A backfill fetch compares the incoming report's generation with what is
// already retained. That comparison must reuse the parsed statements: on a
// live store of 496 files and 392 MB it parsed every retained file twice per
// fetch, about a minute of CPU each, for every day the backfill asked for
// after a restart.
func TestHistoricalFetchDoesNotReparseRetainedStatements(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	srv := &Server{cfg: &config.Resolved{Flex: config.Flex{Enabled: true, QueryID: "synthetic-query"}}}
	var body strings.Builder
	body.WriteString("<CashTransactions>")
	for i := range 1000 {
		fmt.Fprintf(&body, `<CashTransaction transactionID="fixture-%d" type="Dividends" currency="EUR" fxRateToBase="1" amount="1" dateTime="20260102;120000"/>`, i)
	}
	body.WriteString("</CashTransactions>")
	retained := fmt.Sprintf("flex-%s-20260103-120000.000000000-aaaaaaaaaaaa.xml", srv.configuredFlexQueryFingerprint())
	writeFlexFixtureForAccount(t, retained, "REDACTED", "20260103;120000", "20260101", "20260102", body.String())
	day := time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)
	srv.testSeams.flexRawDateRangeLockedFn = func(context.Context, time.Time, time.Time, int, string, string) ([]byte, error) {
		return reportingFlexFixture("20260820", "20260820"), nil
	}
	fetch := func() {
		t.Helper()
		if _, err := srv.fetchFXStatement(t.Context(), day, day); err != nil {
			t.Fatalf("historical fetch: %v", err)
		}
	}
	fetch() // retains the day's report and parses the retained set once
	parse := testing.AllocsPerRun(1, func() {
		if got, problems, err := loadRetainedFlexStatementsContextSelected(t.Context(), nil, srv.flexEvidenceSelection()); err != nil || len(problems) != 0 || len(got) != 2 {
			t.Fatalf("retained statements=%d problems=%v err=%v", len(got), problems, err)
		}
	})
	again := testing.AllocsPerRun(3, fetch)
	if again >= parse/10 {
		t.Fatalf("a repeated historical fetch allocates like a parse of the retained statements: %.0f against %.0f for one full parse", again, parse)
	}
	t.Logf("repeated historical fetch: %.0f allocations, one full parse %.0f", again, parse)

	// The generation rule still holds on the cached statements: an older
	// generation of a retained daily report is refused.
	srv.testSeams.flexRawDateRangeLockedFn = func(context.Context, time.Time, time.Time, int, string, string) ([]byte, error) {
		return []byte(strings.Replace(string(reportingFlexFixture("20260820", "20260820")), `whenGenerated="20260824;120000"`, `whenGenerated="20260823;120000"`, 1)), nil
	}
	if _, err := srv.fetchFXStatement(t.Context(), day, day); err == nil {
		t.Fatal("an older generation of a retained daily report was accepted")
	}
}
