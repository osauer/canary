// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"crypto/sha256"
	"fmt"
	"testing"
	"time"
)

// Every refresh restamps the ingest time of all inventory rows. The update
// named the file digest too, unchanged, and SQLite then searched every row
// that references the file: 10 s under the writer lock for each new report on
// 452 files. Restamping must cost far less than storing the projection did,
// and must still land on every file.
func TestStatementProjectionRestampDoesNotSearchReferencingRows(t *testing.T) {
	t.Parallel()
	store, _ := openTestStore(t)
	ctx := t.Context()
	base := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	const files, perFile = 300, 40
	build := func(ingested time.Time) ([]StatementFileRecord, []StatementRecord) {
		inventory := make([]StatementFileRecord, 0, files)
		records := make([]StatementRecord, 0, files*perFile)
		for f := range files {
			file := StatementFileRecord{FileKey: fmt.Sprintf("flex-%04d.xml", f), SHA256: sha256.Sum256(fmt.Appendf(nil, "file-%d", f)), Status: "valid", IngestedAt: &ingested}
			inventory = append(inventory, file)
			for r := range perFile {
				id := f*perFile + r
				records = append(records, StatementRecord{
					Kind: StatementRecordTrade, RecordKey: fmt.Sprintf("trade_%06d", id), AccountKey: "DUEDGE",
					EffectiveAt: base.Add(time.Duration(id) * time.Minute), StatementFileKey: file.FileKey, StatementFileSHA256: file.SHA256,
					GeneratedAt: base, RawJSON: fmt.Appendf(nil, `{"price":%d}`, id),
				})
			}
		}
		return inventory, records
	}
	replace := func(ingested time.Time) time.Duration {
		inventory, records := build(ingested)
		start := time.Now()
		if err := store.ReplaceStatementProjection(ctx, "statements", inventory, nil, records, records); err != nil {
			t.Fatal(err)
		}
		return time.Since(start)
	}
	stored := replace(base)
	restamped := replace(base.Add(time.Hour))
	held, err := store.LoadStatementFiles(ctx, "statements")
	if err != nil || len(held) != files {
		t.Fatalf("inventory=%d err=%v", len(held), err)
	}
	for _, file := range held {
		if file.IngestedAt == nil || !file.IngestedAt.Equal(base.Add(time.Hour)) {
			t.Fatalf("%s ingest time %v, want %v", file.FileKey, file.IngestedAt, base.Add(time.Hour))
		}
	}
	t.Logf("stored %d rows in %v, restamped %d files in %v", files*perFile, stored, files, restamped)
	if restamped > stored/2 {
		t.Fatalf("restamping %d inventory rows took %v, against %v to store the %d rows that reference them", files, restamped, stored, files*perFile)
	}
}
