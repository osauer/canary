// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/flexstmt"
)

// A year-to-date report repeats every earlier row. The rebuild once made a
// full record of each repeat, about a million on a year of daily reports, and
// the daemon's memory jumped by gigabytes whenever a statement arrived. The
// store keeps a row's content once, from the earliest report that showed it,
// so that copy is the only one worth offering.
func TestStatementProjectionOffersARepeatedRowOnce(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	const reports, trades = 20, 30
	// Files arrive newest first. Trade 7 is corrected in reports 5 to 9 and
	// then restored.
	var files []statementProjectionFile
	for report := reports - 1; report >= 0; report-- {
		statement := flexstmt.Statement{AccountID: "U", FromDate: start, ToDate: start.AddDate(0, 0, report), WhenGenerated: start.AddDate(0, 0, report+1), ManifestVersion: flexstmt.ManifestVersion}
		for i := range trades {
			price := 10.0
			if i == 7 && report >= 5 && report < 10 {
				price = 11
			}
			statement.Trades = append(statement.Trades, &flexstmt.Trade{RecordID: fmt.Sprintf("t%d", i), AccountID: "U", ConID: 1, ExecutedAt: start, Price: &price})
		}
		name := fmt.Sprintf("flex-%02d.xml", report)
		files = append(files, statementProjectionFile{name: name, size: 1, digest: sha256.Sum256([]byte(name)), statements: []flexstmt.Statement{statement}})
	}
	_, _, current, versions, err := buildStatementProjection(files, start, "")
	if err != nil {
		t.Fatal(err)
	}
	offered := filterStatementRecords(versions, corestore.StatementRecordTrade)
	if len(offered) != trades+1 {
		t.Fatalf("%d reports of %d trades offer %d versions, want each content once (%d)", reports, trades, len(offered), trades+1)
	}
	corrected := statementProjectionRecordKey("U", "t7")
	for _, version := range offered {
		want := "flex-00.xml"
		if version.RecordKey == corrected && version.StatementFileKey != want {
			want = "flex-05.xml"
		}
		if version.StatementFileKey != want {
			t.Errorf("version of %s is offered from %s, want the earliest report %s", version.RecordKey, version.StatementFileKey, want)
		}
	}
	// The current row is on the first report of the latest unbroken run.
	for _, row := range filterStatementRecords(current, corestore.StatementRecordTrade) {
		want := "flex-00.xml"
		if row.RecordKey == corrected {
			want = "flex-10.xml"
		}
		if row.StatementFileKey != want {
			t.Errorf("current %s is on %s, want %s", row.RecordKey, row.StatementFileKey, want)
		}
	}
	// Two accounts state the same conversion rate row; each keeps its own.
	rate := &flexstmt.FXRate{RecordID: "fx", Date: start, FromCurrency: "USD", ToCurrency: "EUR", Rate: new(0.9)}
	pair := []statementProjectionFile{{name: "a.xml", size: 1, digest: sha256.Sum256([]byte("a")), statements: []flexstmt.Statement{
		{AccountID: "U", ToDate: start, WhenGenerated: start, FXRates: []*flexstmt.FXRate{rate}},
		{AccountID: "V", ToDate: start, WhenGenerated: start, FXRates: []*flexstmt.FXRate{rate}},
	}}}
	_, _, current, _, err = buildStatementProjection(pair, start, "")
	if err != nil || len(filterStatementRecords(current, corestore.StatementRecordFXRate)) != 2 {
		t.Fatalf("a rate two accounts state left %d current rows, want one each (err %v)", len(filterStatementRecords(current, corestore.StatementRecordFXRate)), err)
	}
}
