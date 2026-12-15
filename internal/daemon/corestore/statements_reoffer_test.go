// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"crypto/sha256"
	"fmt"
	"testing"
	"time"
)

// Every statement fetch re-offers the rows of all retained files, and a
// year-to-date report repeats every unchanged row. Each offered row was one
// statement inside the single writer transaction, so a refresh that added one
// file took as long as the first projection: 20 to 40 s on 463 files, 14
// times between 2026-12-02 and 12-05, with alert commits and the order
// journal waiting on the writer lock. Offering rows the store already holds
// must cost far less than storing them did.
func TestStatementProjectionReofferOfHeldRowsIsCheap(t *testing.T) {
	store, _ := openTestStore(t)
	ctx := t.Context()
	base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	const files, perFile = 120, 500
	build := func(n int) ([]StatementFileRecord, []StatementRecord, []StatementRecord) {
		inventory := make([]StatementFileRecord, 0, n)
		versions := make([]StatementRecord, 0, n*perFile)
		winners := map[string]StatementRecord{}
		for f := range n {
			file := StatementFileRecord{FileKey: fmt.Sprintf("flex-%04d.xml", f), SHA256: sha256.Sum256(fmt.Appendf(nil, "file-%d", f)), Status: "valid"}
			inventory = append(inventory, file)
			for r := range perFile {
				// Year-to-date: file f repeats most of file f-1's rows.
				id := f*5 + r
				record := StatementRecord{
					Kind: StatementRecordTrade, RecordKey: fmt.Sprintf("trade_%06d", id), AccountKey: "DUEDGE",
					EffectiveAt: base.Add(time.Duration(id) * time.Minute), StatementFileKey: file.FileKey, StatementFileSHA256: file.SHA256,
					GeneratedAt: base.Add(time.Duration(f) * 24 * time.Hour), RawJSON: fmt.Appendf(nil, `{"price":%d}`, id),
				}
				versions = append(versions, record)
				if _, seen := winners[record.RecordKey]; !seen {
					winners[record.RecordKey] = record
				}
			}
		}
		current := make([]StatementRecord, 0, len(winners))
		for _, winner := range winners {
			current = append(current, winner)
		}
		return inventory, current, versions
	}
	replace := func(n int) time.Duration {
		inventory, current, versions := build(n)
		start := time.Now()
		if err := store.ReplaceStatementProjection(ctx, "statements", inventory, nil, current, versions); err != nil {
			t.Fatal(err)
		}
		return time.Since(start)
	}
	countVersions := func() (n int) {
		if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM statement_record_versions WHERE scope_key='statements'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// What one stored row costs on this machine: a file of distinct rows.
	const distinct = 3000
	calibrationFile := StatementFileRecord{FileKey: "calibrate.xml", SHA256: sha256.Sum256([]byte("calibrate")), Status: "valid"}
	calibration := make([]StatementRecord, 0, distinct)
	for id := range distinct {
		calibration = append(calibration, StatementRecord{
			Kind: StatementRecordTrade, RecordKey: fmt.Sprintf("trade_%06d", id), AccountKey: "DUEDGE",
			EffectiveAt: base.Add(time.Duration(id) * time.Minute), StatementFileKey: calibrationFile.FileKey, StatementFileSHA256: calibrationFile.SHA256,
			GeneratedAt: base, RawJSON: fmt.Appendf(nil, `{"price":%d}`, id),
		})
	}
	start := time.Now()
	if err := store.ReplaceStatementProjection(ctx, "calibrate", []StatementFileRecord{calibrationFile}, nil, calibration, calibration); err != nil {
		t.Fatal(err)
	}
	perStoredRow := time.Since(start) / distinct

	replace(files)
	stored := countVersions()
	if want := (files-1)*5 + perFile; stored != want {
		t.Fatalf("stored versions = %d, want the %d distinct rows", stored, want)
	}
	again := replace(files)
	if got := countVersions(); got != stored {
		t.Fatalf("re-offering held rows stored %d more versions", got-stored)
	}
	oneMore := replace(files + 1)
	if got, want := countVersions(), stored+5; got != want {
		t.Fatalf("one more file stored %d versions, want its 5 new rows", got-stored)
	}
	// A held row must cost well under a stored one: a quarter leaves room
	// for a loaded machine and fails by a wide margin when each offered row
	// is a statement of its own.
	limit := perStoredRow * files * perFile / 4
	t.Logf("stored row %s; %d held rows re-offered in %s and %s; limit %s", perStoredRow, files*perFile, again.Round(time.Millisecond), oneMore.Round(time.Millisecond), limit.Round(time.Millisecond))
	for label, took := range map[string]time.Duration{"an unchanged inventory": again, "one more file": oneMore} {
		if took > limit {
			t.Errorf("re-offering %d held rows with %s took %s, over %s (a quarter of storing as many)", files*perFile, label, took.Round(time.Millisecond), limit.Round(time.Millisecond))
		}
	}
}
