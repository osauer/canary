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
// year-to-date report repeats every unchanged row. Re-offering rows the store
// already holds must be a no-op on statement_record_versions, and adding one
// new file must store only its new rows.
func TestStatementProjectionReofferOfHeldRowsIsCheap(t *testing.T) {
	t.Parallel()
	store, _ := openTestStore(t)
	ctx := t.Context()
	base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	const files, perFile = 15, 40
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
	replace := func(n int) {
		inventory, current, versions := build(n)
		if err := store.ReplaceStatementProjection(ctx, "statements", inventory, nil, current, versions); err != nil {
			t.Fatal(err)
		}
	}
	countVersions := func() (n int) {
		if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM statement_record_versions WHERE scope_key='statements'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	replace(files)
	stored := countVersions()
	if want := (files-1)*5 + perFile; stored != want {
		t.Fatalf("stored versions = %d, want the %d distinct rows", stored, want)
	}
	replace(files)
	if got := countVersions(); got != stored {
		t.Fatalf("re-offering held rows stored %d more versions", got-stored)
	}
	replace(files + 1)
	if got, want := countVersions(), stored+5; got != want {
		t.Fatalf("one more file stored %d versions, want its 5 new rows", got-stored)
	}
}
