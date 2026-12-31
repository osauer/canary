// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"crypto/sha256"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// openMaintenanceAuthority opens an authority at version and, below the
// statement tables, fills it with rows each frozen repair removes beside
// rows it keeps.
func openMaintenanceAuthority(t *testing.T, version int) *Store {
	t.Helper()
	store, err := openWithPlan(t.Context(), Options{Path: filepath.Join(privateTempDir(t), "daemon.db")}, currentMigrationPlan()[:version])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if version >= edgeMetadataTestVersion {
		seedDuplicateStatementVersions(t, store)
		return store
	}
	stamp := formatTime(time.Date(2026, time.October, 1, 6, 0, 0, 0, time.UTC))
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := store.db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	observation := func(scope, source, kind string) {
		digest := sha256.Sum256([]byte(kind))
		exec(`INSERT INTO observations(scope_key,source,kind,observed_at,observed_at_ms,recorded_at,content_type,payload,payload_sha256,decision_eligible) VALUES(?,?,?,?,1,?,'application/json',?,?,0)`,
			scope, source, kind, stamp, stamp, []byte(kind), digest[:])
	}
	observation("market/contracts", "ibkr.tws.contract_details", "contract_cache.snapshot.v3")
	observation("market/fx", "synthetic", "fx_rates.snapshot.v1")
	observation("market/fx", "synthetic", "fx_rates.snapshot.v1")
	observation("market/other", "synthetic", "unknown.v1")
	event := func(seq int, kind, payload string) {
		digest := sha256.Sum256([]byte(payload))
		exec(`INSERT INTO event_log(event_seq,scope_key,event_key,event_type,action_kind,origin,occurred_at,occurred_at_ms,recorded_at,payload_json,payload_sha256) VALUES(?,'daemon',?,?,'test','test',?,1,?,?,?)`,
			seq, seq, kind, stamp, stamp, []byte(payload), digest[:])
	}
	event(1, "alert_episode_decision", `{"version":4,"decisions":[{"action":"held_stale"}]}`)
	event(2, "alert_episode_decision", `{"version":4,"decisions":[{"action":"opened"}]}`)
	event(3, "rule_transition", `{}`)
	exec(`INSERT INTO rule_transitions(event_seq,scope_key,rule_id,status) VALUES(3,'daemon','r','watch')`)
	event(4, "unknown_event", `{}`)
	for seq := 5; seq <= 7; seq++ {
		event(seq, "regime_decision", `{}`)
		exec(`INSERT INTO regime_decisions(event_seq,scope_key,decision_key,stage) VALUES(?,'daemon',?,'calm')`, seq, seq)
		exec(`INSERT INTO regime_indicators(decision_event_seq,indicator) VALUES(?,'a'),(?,'b')`, seq, seq)
	}
	return store
}

const edgeMetadataTestVersion = 8

type maintenanceAuthorityState struct {
	Head                                                  AuthorityHead
	Version, Ledger, Observations, Events, Rules, Regimes int
}

func readMaintenanceAuthorityState(t *testing.T, store *Store) maintenanceAuthorityState {
	t.Helper()
	var out maintenanceAuthorityState
	var err error
	if out.Head, err = readAuthorityHead(t.Context(), store.db); err != nil {
		t.Fatal(err)
	}
	for _, read := range []struct {
		query string
		out   *int
	}{
		{`PRAGMA user_version`, &out.Version},
		{`SELECT count(*) FROM schema_migrations`, &out.Ledger},
		{`SELECT count(*) FROM observations`, &out.Observations},
		{`SELECT count(*) FROM event_log`, &out.Events},
		{`SELECT count(*) FROM rule_transitions`, &out.Rules},
		{`SELECT count(*) FROM regime_decisions`, &out.Regimes},
	} {
		if err := store.db.QueryRowContext(t.Context(), read.query).Scan(read.out); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestPendingMigrationsReportEveryRepair(t *testing.T) {
	t.Parallel()
	store := openMaintenanceAuthority(t, 3)
	before := readMaintenanceAuthorityState(t, store)
	plan := currentMigrationPlan()
	got, err := migratePendingAtomicallyDetailed(t.Context(), store.db, plan, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	m := got.maintenance
	if len(m.Discards) != 1 || len(m.EventDiscards) != 1 || len(m.OperationalPrunes) != 1 || len(m.StatementVersionDedups) != 1 || !m.SourceBackupRetirementRequired || m.Compacted {
		t.Fatalf("maintenance = %+v", m)
	}
	prune := m.OperationalPrunes[0]
	counts := []int64{m.Discards[0].RemovedRows, m.EventDiscards[0].RemovedRows, prune.RemovedObservationRows, prune.RemovedEventRows,
		prune.RemovedRegimeDecisionRows, prune.RemovedRegimeIndicatorRows, prune.RemovedRuleTransitionRows, prune.RemovedStressTransitionRows}
	if want := []int64{1, 1, 2, 3, 1, 2, 1, 0}; !reflect.DeepEqual(counts, want) {
		t.Fatalf("removed rows = %v, want %v", counts, want)
	}
	want := before
	want.Head.HeadGeneration++
	want.Version, want.Ledger = len(plan), len(plan)
	want.Observations, want.Events, want.Rules, want.Regimes = 1, 3, 0, 2
	if after := readMaintenanceAuthorityState(t, store); after != want || got.before != before.Head || got.after != want.Head {
		t.Fatalf("state = %+v, want %+v; reported %+v to %+v", after, want, got.before, got.after)
	}
}

// A maintenance-only upgrade leaves the authority head alone, and one that
// removes nothing keeps the source backup.
func TestMaintenanceOnlyMigrationPreservesHead(t *testing.T) {
	t.Parallel()
	path, head := createStatementAuthority(t, 3, false)
	store, err := openWithPlan(t.Context(), Options{Path: path}, currentMigrationPlan()[:3])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	got, err := migratePendingAtomicallyDetailed(t.Context(), store.db, currentMigrationPlan()[:4], time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if got.before != head || got.after != head || got.headTransition != UpgradeHeadTransitionPreserve ||
		len(got.maintenance.Discards) != 1 || got.maintenance.SourceBackupRetirementRequired {
		t.Fatalf("execution = %+v", got)
	}
}

// A delete that removes another number of rows than was summarized ends the
// upgrade, and every migration of that upgrade is undone with it.
func TestPendingMigrationsRollBackOnACountMismatch(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, keep, want string
		version          int
	}{
		{"observation discard", `observations WHEN OLD.kind='contract_cache.snapshot.v3'`, "migration 4 discarded 0 observation rows after summarizing 1", 3},
		{"event discard", `event_log WHEN OLD.event_seq=1`, "migration 5 discarded 0 event rows after summarizing 1", 3},
		{"operational observations", `observations WHEN OLD.kind='fx_rates.snapshot.v1'`, "migration 6 operational prune removed 0 rows after summarizing 2", 3},
		{"regime indicators", `regime_indicators WHEN OLD.indicator='a'`, "migration 6 operational prune removed 1 rows after summarizing 2", 3},
		{"rule transitions", `rule_transitions WHEN 1`, "migration 6 operational prune removed 0 rows after summarizing 1", 3},
		{"statement versions", `statement_record_versions WHEN OLD.record_key='t1'`, "migration 9 statement dedup removed 1 rows after summarizing 3", edgeMetadataTestVersion},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := openMaintenanceAuthority(t, tt.version)
			// A temporary trigger stays outside the schema manifest the
			// upgrade checks first; it lives on this one connection.
			store.db.SetMaxOpenConns(1)
			if _, err := store.db.ExecContext(t.Context(), `CREATE TEMP TRIGGER keep_row BEFORE DELETE ON main.`+tt.keep+` BEGIN SELECT RAISE(IGNORE); END`); err != nil {
				t.Fatal(err)
			}
			before := readMaintenanceAuthorityState(t, store)
			got, err := migratePendingAtomicallyDetailed(t.Context(), store.db, currentMigrationPlan(), time.Now())
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %v, want %q", err, tt.want)
			}
			if !reflect.DeepEqual(got, pendingMigrationExecution{}) {
				t.Fatalf("a failed upgrade reported %+v", got)
			}
			if after := readMaintenanceAuthorityState(t, store); after != before {
				t.Fatalf("state = %+v, want it unchanged %+v", after, before)
			}
		})
	}
}

// TestStatementProjectionRefusals pins which defect a refused projection
// names and that a refusal writes nothing.
func TestStatementProjectionRefusals(t *testing.T) {
	t.Parallel()
	store, _ := openTestStore(t)
	at := time.Date(2026, time.October, 27, 15, 0, 0, 0, time.UTC)
	other := sha256.Sum256([]byte("other"))
	type offer struct {
		scope             string
		files             []StatementFileRecord
		days              []StatementEquityDayRecord
		records, versions []StatementRecord
	}
	before, err := readAuthorityHead(t.Context(), store.db)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, want string
		edit       func(o *offer)
	}{
		{"scope key", "scope key", func(o *offer) { o.scope = "" }},
		{"file scope before its digest", "statement file scope mismatch", func(o *offer) { o.files[0].ScopeKey, o.files[0].SHA256 = "x", [32]byte{} }},
		{"file digest", "statement file digest is required", func(o *offer) { o.files[0].SHA256 = [32]byte{} }},
		{"repeated file before a bad day", "duplicate statement file key", func(o *offer) { o.files = append(o.files, o.files[0]); o.days[0].ScopeKey = "x" }},
		{"day scope", "statement day scope mismatch", func(o *offer) { o.days[0].ScopeKey = "x" }},
		{"day value", "equity value", func(o *offer) { o.days[0].EquityBaseText = "" }},
		{"day file", "statement day references a file outside the complete inventory", func(o *offer) { o.days[0].StatementFileKey = "x" }},
		{"day digest", "statement day file digest does not match inventory", func(o *offer) { o.days[0].StatementFileSHA256 = other }},
		{"repeated day before a bad record", "duplicate current statement equity-day winner", func(o *offer) { o.days = append(o.days, o.days[0]); o.records[0].ScopeKey = "x" }},
		{"record scope", "statement record scope mismatch", func(o *offer) { o.records[0].ScopeKey = "x" }},
		{"record kind", "statement record kind is invalid", func(o *offer) { o.records[0].Kind = "x" }},
		{"record file", "statement record references a file outside the complete inventory", func(o *offer) { o.records[0].StatementFileKey = "x" }},
		{"record digest", "statement record file digest does not match inventory", func(o *offer) { o.records[0].StatementFileSHA256 = other }},
		{"repeated record before a bad version", "duplicate current statement record winner", func(o *offer) { o.records = append(o.records, o.records[0]); o.versions[0].ScopeKey = "x" }},
		{"version scope", "statement record-version scope mismatch", func(o *offer) { o.versions[0].ScopeKey = "x" }},
		{"version payload", "statement record payload must be valid JSON", func(o *offer) { o.versions[0].RawJSON = nil }},
		{"version file", "statement record version references a file outside the complete inventory", func(o *offer) { o.versions[0].StatementFileKey = "x" }},
		{"version digest", "statement record-version file digest does not match inventory", func(o *offer) { o.versions[0].StatementFileSHA256 = other }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			record := StatementRecord{Kind: StatementRecordTrade, RecordKey: "t1", AccountKey: "DUEDGE", EffectiveAt: at, StatementFileKey: "a.xml", GeneratedAt: at, RawJSON: []byte(`{}`)}
			o := offer{
				scope:   "statements",
				files:   []StatementFileRecord{{FileKey: "a.xml", SHA256: sha256.Sum256([]byte("a")), Status: "valid"}},
				days:    []StatementEquityDayRecord{{AccountKey: "DUEDGE", Day: "2026-10-27", EquityBaseText: "1", StatementFileKey: "a.xml", GeneratedAt: at, RawJSON: []byte(`{}`)}},
				records: []StatementRecord{record}, versions: []StatementRecord{record},
			}
			tt.edit(&o)
			err := store.ReplaceStatementProjection(t.Context(), o.scope, o.files, o.days, o.records, o.versions)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %v, want %q", err, tt.want)
			}
			after, err := readAuthorityHead(t.Context(), store.db)
			if err != nil {
				t.Fatal(err)
			}
			if after != before {
				t.Fatalf("a refused projection moved the authority head to %+v", after)
			}
		})
	}
}
