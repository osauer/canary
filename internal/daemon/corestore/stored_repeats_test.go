// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

var repeatStart = time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)

// orderMessage is one stored order event; note names it in the results and is
// not part of what the broker said.
func orderMessage(t *testing.T, ref string, i int, at time.Duration, kind string, terms map[string]any) OrderEventRecord {
	t.Helper()
	payload := map[string]any{"version": 1, "at": repeatStart.Add(at).Format(time.RFC3339Nano), "type": kind, "order_ref": ref}
	maps.Copy(payload, terms)
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	status, _ := terms["status"].(string)
	return OrderEventRecord{
		Scope: testScope("repeat"), EventKey: fmt.Sprintf("order-%s-%d", ref, i), AtMS: repeatStart.Add(at).UnixMilli(), Type: kind,
		Action: ActionPlace, Origin: OriginDaemon, OrderRef: ref, ReservedOrderID: 7, Status: status, RawJSON: raw,
	}
}

func upgradeOrderStore(t *testing.T, version int, events []OrderEventRecord) (UpgradeResult, UpgradeMaintenanceResult, *Store) {
	t.Helper()
	path, _ := createStatementAuthority(t, version, version >= 8)
	store, err := openWithPlan(t.Context(), Options{Path: path}, currentMigrationPlan()[:version])
	if err != nil {
		t.Fatal(err)
	}
	if len(events) > 0 {
		if _, err := store.AppendOrderEvents(t.Context(), events); err != nil {
			t.Fatal(err)
		}
	}
	head, err := readAuthorityHead(t.Context(), store.db)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	result := prepareStatementDedupCandidate(t, path)
	recomputed, err := RecomputeUpgradeMaintenance(t.Context(), RecomputeUpgradeMaintenanceOptions{
		SourcePath: result.Backup.Path, ExpectedSchemaVersion: version, ExpectedHead: head,
	})
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := Open(t.Context(), Options{Path: result.Candidate.Path})
	if err != nil {
		t.Fatalf("open candidate: %v", err)
	}
	t.Cleanup(func() { _ = candidate.Close() })
	return result, recomputed, candidate
}

func storedOrderKeys(t *testing.T, store *Store) []string {
	t.Helper()
	events, err := store.LoadOrderEvents(t.Context(), OrderQuery{Limit: 10_000})
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, ev := range events {
		keys = append(keys, strings.TrimPrefix(ev.EventKey, "order-"))
	}
	return keys
}

// The upgrade drops a broker answer only whole, only when it repeats the one
// just before it, and only inside the same five minutes.
func TestStoredRepeatPruneKeepsEveryChangeAndEachFiveMinutes(t *testing.T) {
	t.Parallel()
	var events []OrderEventRecord
	add := func(ref string, at time.Duration, kind string, terms map[string]any) {
		events = append(events, orderMessage(t, ref, len(events), at, kind, terms))
	}
	waiting := map[string]any{"status": "PreSubmitted", "quantity": 10}
	answer := func(ref string, at time.Duration, terms map[string]any) {
		add(ref, at, "broker-acknowledged", terms)
		add(ref, at+500*time.Millisecond, "status-updated", terms)
	}
	add("a", 0, "send-attempted", nil)                                                  // 0
	answer("a", time.Second, waiting)                                                   // 1 2
	answer("a", time.Minute, waiting)                                                   // 3 4 repeat
	answer("b", 61*time.Second, waiting)                                                // 5 6 another order between
	answer("a", 2*time.Minute, waiting)                                                 // 7 8 repeat
	answer("a", 3*time.Minute, map[string]any{"status": "PreSubmitted", "quantity": 9}) // 9 10 changed
	answer("a", 4*time.Minute, waiting)                                                 // 11 12 changed back
	answer("a", 299*time.Second+800*time.Millisecond, waiting)                          // 13 14 repeat across the boundary
	answer("a", 5*time.Minute+time.Second, waiting)                                     // 15 16 next five minutes
	add("a", 6*time.Minute, "cancel-requested", nil)                                    // 17
	answer("a", 7*time.Minute, waiting)                                                 // 18 19 after another event
	add("a", 8*time.Minute, "broker-acknowledged", waiting)                             // 20 without its status
	answer("a", 9*time.Minute, waiting)                                                 // 21 22 after half an answer
	answer("c", 10*time.Minute, map[string]any{"status": "Submitted", "filled": 1})     // 23 24
	answer("c", 11*time.Minute, map[string]any{"status": "Submitted", "filled": 1})     // 25 26 filled: never dropped

	result, recomputed, candidate := upgradeOrderStore(t, storedRepeatPruneMigrationVersion-1, events)
	want := []string{"a-0", "a-1", "a-2", "b-5", "b-6", "a-9", "a-10", "a-11", "a-12", "a-15", "a-16", "a-17", "a-18", "a-19", "a-20", "a-21", "a-22", "c-23", "c-24", "c-25", "c-26"}
	if got := storedOrderKeys(t, candidate); !slices.Equal(got, want) {
		t.Fatalf("kept\n%q, want\n%q", got, want)
	}
	if len(result.Maintenance.StoredRepeatPrunes) != 1 || len(recomputed.StoredRepeatPrunes) != 1 {
		t.Fatalf("maintenance=%+v recomputed=%+v", result.Maintenance, recomputed)
	}
	summary := result.Maintenance.StoredRepeatPrunes[0]
	if summary.RemovedEventRows != 6 || summary.RemovedOrderEventRows != 6 || summary.RemovedPayloadBytes <= 0 || !result.Maintenance.SourceBackupRetirementRequired {
		t.Fatalf("summary=%+v", summary)
	}
	if recomputed.StoredRepeatPrunes[0] != summary {
		t.Fatalf("recomputed=%+v, want %+v", recomputed.StoredRepeatPrunes[0], summary)
	}
	for _, table := range []string{"event_log", "order_events", "statement_record_versions"} {
		if _, err := candidate.db.ExecContext(t.Context(), `DELETE FROM `+table); err == nil {
			t.Fatalf("%s accepted a delete after the upgrade", table)
		}
	}
}

// Over random histories a second run finds nothing, which the upgrade itself
// insists on: a store it left matching could never start.
func TestStoredRepeatPruneIsCompleteInOnePass(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(3, 4))
	var events []OrderEventRecord
	at := time.Duration(0)
	for i := range 300 {
		at += time.Duration(rng.IntN(1500)) * time.Millisecond * time.Duration(1+rng.IntN(4))
		kind := []string{"broker-acknowledged", "status-updated", "broker-acknowledged", "status-updated", "cancel-requested"}[min(i%2+2*rng.IntN(2)+rng.IntN(12)/11, 4)]
		events = append(events, orderMessage(t, []string{"a", "b"}[rng.IntN(20)/19], i, at-time.Duration(rng.IntN(40)/39)*time.Hour, kind,
			map[string]any{"status": []string{"PreSubmitted", "Submitted"}[rng.IntN(15)/14], "quantity": rng.IntN(10) / 9}))
	}
	result, recomputed, candidate := upgradeOrderStore(t, storedRepeatPruneMigrationVersion-1, events)
	summary := result.Maintenance.StoredRepeatPrunes[0]
	if summary.RemovedEventRows == 0 || summary.RemovedEventRows%2 != 0 || recomputed.StoredRepeatPrunes[0] != summary {
		t.Fatalf("summary=%+v recomputed=%+v", summary, recomputed.StoredRepeatPrunes)
	}
	if err := verifyStoredRepeatPruneAbsent(t.Context(), candidate.db, storedRepeatPruneSelector); err != nil {
		t.Fatal(err)
	}
}

// A store from any earlier version upgrades in one run with a summary its
// backup reproduces.
func TestStoredRepeatPruneFromOlderStores(t *testing.T) {
	t.Parallel()
	terms := map[string]any{"status": "PreSubmitted"}
	for _, version := range []int{1, 5, 6, 8, 11, 13} {
		var events []OrderEventRecord
		for i := range 3 {
			at := time.Duration(i) * time.Minute
			events = append(events, orderMessage(t, "a", 2*i, at, "broker-acknowledged", terms), orderMessage(t, "a", 2*i+1, at+time.Second, "status-updated", terms))
		}
		result, recomputed, candidate := upgradeOrderStore(t, version, events)
		if got := storedOrderKeys(t, candidate); !slices.Equal(got, []string{"a-0", "a-1"}) {
			t.Errorf("v%d kept %q", version, got)
		}
		if summary := result.Maintenance.StoredRepeatPrunes[0]; summary.RemovedEventRows != 4 || recomputed.StoredRepeatPrunes[0] != summary {
			t.Errorf("v%d summary=%+v recomputed=%+v", version, summary, recomputed.StoredRepeatPrunes)
		}
	}
}

// An instrument's details are a new version only when they change, not each
// time a later report lists them; the upgrade removes the copies stored before.
func TestInstrumentDetailsAreStoredOncePerChange(t *testing.T) {
	t.Parallel()
	day := func(n int) time.Time { return repeatStart.AddDate(0, 0, n) }
	load := func(t *testing.T, store *Store, n int, details string) {
		t.Helper()
		file := StatementFileRecord{FileKey: fmt.Sprintf("flex-%d.xml", n), SHA256: sha256.Sum256(fmt.Append(nil, n)), Status: "valid"}
		record := func(kind, key, raw string) StatementRecord {
			return StatementRecord{Kind: kind, RecordKey: key, AccountKey: "DU1", EffectiveAt: day(n), StatementFileKey: file.FileKey,
				StatementFileSHA256: file.SHA256, GeneratedAt: day(n), RawJSON: []byte(raw)}
		}
		if err := store.ReplaceStatementProjection(t.Context(), "statements", []StatementFileRecord{file}, nil,
			[]StatementRecord{record(StatementRecordInstrument, "con-1", details), record(StatementRecordFXRate, "eur", `{"rate":1}`)}, nil); err != nil {
			t.Fatal(err)
		}
	}
	versions := func(t *testing.T, store *Store, kind string) (n int) {
		t.Helper()
		if err := store.db.QueryRowContext(t.Context(), `SELECT count(*) FROM statement_record_versions WHERE record_kind=?`, kind).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	store, _ := openTestStore(t)
	for n, details := range []string{`{"name":"A"}`, `{"name":"A"}`, `{"name":"B"}`, `{"name":"B"}`} {
		load(t, store, n, details)
	}
	if a, b := versions(t, store, StatementRecordInstrument), versions(t, store, StatementRecordFXRate); a != 2 || b != 4 {
		t.Fatalf("%d instrument and %d rate versions, want 2 and 4: a rate's date is content", a, b)
	}

	path, _ := createStatementAuthority(t, storedRepeatPruneMigrationVersion-1, false)
	old, err := openWithPlan(t.Context(), Options{Path: path}, currentMigrationPlan()[:storedRepeatPruneMigrationVersion-1])
	if err != nil {
		t.Fatal(err)
	}
	load(t, old, 0, `{"name":"A"}`)
	for n := 1; n < 4; n++ {
		if _, err := old.db.ExecContext(t.Context(), `INSERT INTO statement_record_versions
(scope_key,record_kind,record_key,account_key,effective_at,statement_file_key,statement_file_sha256,generated_at,raw_json,raw_sha256,recorded_at)
SELECT scope_key,record_kind,record_key,account_key,?1,statement_file_key,statement_file_sha256,?1,raw_json,raw_sha256,recorded_at
  FROM statement_record_versions WHERE record_version_id=(SELECT min(record_version_id) FROM statement_record_versions WHERE record_kind='instrument')`, formatTime(day(n))); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	result := prepareStatementDedupCandidate(t, path)
	candidate, err := Open(t.Context(), Options{Path: result.Candidate.Path})
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Close()
	if n, removed := versions(t, candidate, StatementRecordInstrument), result.Maintenance.StoredRepeatPrunes[0].RemovedInstrumentRows; n != 1 || removed != 3 {
		t.Fatalf("the upgrade kept %d instrument versions and removed %d, want 1 and 3", n, removed)
	}
	load(t, candidate, 9, `{"name":"A"}`)
	if n := versions(t, candidate, StatementRecordInstrument); n != 1 {
		t.Fatalf("the next report stored the same details again: %d versions", n)
	}
}
