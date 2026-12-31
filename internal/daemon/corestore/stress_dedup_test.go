// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

type stressRow struct {
	at       string
	account  string
	action   string
	severity string
	health   string
	version  int
	note     string
}

func (r stressRow) event(t *testing.T, i int) EventInput {
	t.Helper()
	at, err := time.Parse("15:04", r.at)
	if err != nil {
		t.Fatal(err)
	}
	at = at.AddDate(2026, 11, 22)
	payload, err := json.Marshal(map[string]any{
		"v": r.version, "account": r.account, "action": r.action, "severity": r.severity, "input_health": r.health,
		"market": map[string]any{"regime_posture": map[string]any{"stage": "calm"}}, "summary": r.note,
	})
	if err != nil {
		t.Fatal(err)
	}
	return EventInput{
		ScopeKey: "daemon", EventKey: fmt.Sprintf("stress-%d", i), Type: "stress_decision", Action: "record", Origin: "daemon",
		OccurredAt: at, PayloadJSON: payload,
		Projection: EventProjection{StressTransition: &StressTransitionProjection{Action: r.action, Severity: r.severity, InputHealth: r.health}},
	}
}

func stressNotes(t *testing.T, store *Store) []string {
	t.Helper()
	rows, err := store.db.QueryContext(t.Context(), `SELECT json_extract(payload_json,'$.summary') FROM event_log WHERE event_type='stress_decision' ORDER BY event_seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var notes []string
	for rows.Next() {
		var note string
		if err := rows.Scan(&note); err != nil {
			t.Fatal(err)
		}
		notes = append(notes, note)
	}
	return notes
}

func upgradeStressStore(t *testing.T, version int, events []EventInput) (UpgradeResult, UpgradeMaintenanceResult, *Store) {
	t.Helper()
	path, _ := createStatementAuthority(t, version, false)
	store, err := openWithPlan(t.Context(), Options{Path: path}, currentMigrationPlan()[:version])
	if err != nil {
		t.Fatal(err)
	}
	if len(events) > 0 {
		if _, err := store.AppendEvents(t.Context(), events); err != nil {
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

// The upgrade drops a stress decision only when it repeats the one just before
// it inside an hour. Every change of verdict, the first row of each hour,
// another account and a payload this build does not know stay.
func TestStressDecisionDedupKeepsEveryChangeAndEachHour(t *testing.T) {
	t.Parallel()
	row := func(at, action, note string) stressRow {
		return stressRow{at: at, account: "DU1", action: action, severity: "watch", health: "ok", version: 1, note: note}
	}
	other, future, degraded := row("11:04", "watch", "other account"), row("11:06", "watch", "future payload"), row("11:20", "watch", "health changed")
	other.account, future.version, degraded.health = "DU2", 2, "degraded"
	rows := []stressRow{
		row("10:00", "watch", "first"), row("10:04", "watch", "drop 1"), row("10:08", "act", "change"),
		row("10:12", "watch", "change back"), row("10:59", "watch", "drop 2"), row("11:00", "watch", "next hour"),
		other, row("11:05", "watch", "account back"), future, row("11:10", "watch", "after future"),
		row("11:15", "watch", "drop 3"), degraded,
	}
	var events []EventInput
	for i, r := range rows {
		events = append(events, r.event(t, i))
	}
	near := rows[1].event(t, 100)
	near.Type, near.EventKey = "policy_event", "near-match"
	near.Projection = EventProjection{}
	events = append(events, near)

	result, recomputed, candidate := upgradeStressStore(t, stressDecisionDedupMigrationVersion-1, events)
	want := []string{"first", "change", "change back", "next hour", "other account", "account back", "future payload", "after future", "health changed"}
	if got := stressNotes(t, candidate); !slices.Equal(got, want) {
		t.Fatalf("kept %q, want %q", got, want)
	}
	if len(result.Maintenance.StressDecisionDedups) != 1 {
		t.Fatalf("maintenance=%+v", result.Maintenance)
	}
	summary := result.Maintenance.StressDecisionDedups[0]
	if summary.RemovedEventRows != 3 || summary.RemovedTransitionRows != 3 || summary.RemovedPayloadBytes <= 0 ||
		!result.Maintenance.Compacted || !result.Maintenance.SourceBackupRetirementRequired {
		t.Fatalf("summary=%+v maintenance=%+v", summary, result.Maintenance)
	}
	if len(recomputed.StressDecisionDedups) != 1 || recomputed.StressDecisionDedups[0] != summary {
		t.Fatalf("recomputed=%+v, want %+v", recomputed.StressDecisionDedups, summary)
	}
	var transitions, others int
	if err := candidate.db.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM stress_transitions), (SELECT count(*) FROM event_log WHERE event_type='policy_event')`).Scan(&transitions, &others); err != nil {
		t.Fatal(err)
	}
	if transitions != len(want) || others != 1 {
		t.Fatalf("transitions=%d other events=%d, want %d and 1", transitions, others, len(want))
	}
	for _, table := range []string{"event_log", "stress_transitions"} {
		if _, err := candidate.db.ExecContext(t.Context(), `DELETE FROM `+table); err == nil {
			t.Fatalf("%s accepted a delete after the upgrade", table)
		}
	}
}

// A store with nothing to remove, and one from before migration 6 (which
// removes every stress decision itself), upgrade with an empty summary that
// the backup proof reproduces.
func TestStressDecisionDedupOnEmptyAndOldStores(t *testing.T) {
	t.Parallel()
	repeat := func() []EventInput {
		r := stressRow{at: "10:00", account: "DU1", action: "watch", severity: "watch", health: "ok", version: 1, note: "old"}
		first := r.event(t, 0)
		r.at = "10:04"
		return []EventInput{first, r.event(t, 1)}
	}
	for _, tc := range []struct {
		version int
		events  []EventInput
	}{{stressDecisionDedupMigrationVersion - 1, nil}, {5, repeat()}, {5, nil}} {
		result, recomputed, _ := upgradeStressStore(t, tc.version, tc.events)
		if len(result.Maintenance.StressDecisionDedups) != 1 || len(recomputed.StressDecisionDedups) != 1 {
			t.Fatalf("v%d maintenance=%+v recomputed=%+v", tc.version, result.Maintenance, recomputed)
		}
		summary := result.Maintenance.StressDecisionDedups[0]
		if summary.RemovedEventRows != 0 || summary.RemovedPayloadBytes != 0 || recomputed.StressDecisionDedups[0] != summary {
			t.Fatalf("v%d summary=%+v recomputed=%+v", tc.version, summary, recomputed.StressDecisionDedups[0])
		}
	}
}

// A page of one type's events is an index read: nothing is sorted and no other
// type's events are visited.
func TestEventPagesOfOneTypeUseTheTypeIndex(t *testing.T) {
	t.Parallel()
	_, _, store := upgradeStressStore(t, stressDecisionDedupMigrationVersion-1, nil)
	query, args := eventRowsSQL(EventQuery{ScopeKey: "daemon", Type: "stress_decision", AfterEventSeq: 5}, 100)
	rows, err := store.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	text := strings.Join(plan, "\n")
	if !strings.Contains(text, "event_log_scope_type_seq (scope_key=? AND event_type=? AND event_seq>?)") || strings.Contains(text, "TEMP B-TREE") {
		t.Fatalf("plan:\n%s", text)
	}
}
