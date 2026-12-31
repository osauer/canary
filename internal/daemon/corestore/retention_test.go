// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSchemaV10ToV11AddsStateDocumentsKindIndex(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	v10Path := filepath.Join(dir, "daemon-v10.db")

	planV10, err := migrationPlanForTarget(10)
	if err != nil {
		t.Fatalf("plan v10: %v", err)
	}
	s10, err := openWithPlan(t.Context(), Options{Path: v10Path}, planV10)
	if err != nil {
		t.Fatalf("open v10 store: %v", err)
	}
	if _, err := s10.CompareAndSwapStateDocument(t.Context(), StateDocumentCAS{
		ScopeKey: "market/chart/SPY",
		Kind:     "market_chart_history.current.v1",
		JSON:     []byte(`{"bars":[]}`),
	}); err != nil {
		t.Fatalf("seed v10 state doc: %v", err)
	}
	if err := s10.Close(); err != nil {
		t.Fatalf("close v10 store: %v", err)
	}

	// Opening with the current plan must request an upgrade.
	if _, err := Open(t.Context(), Options{Path: v10Path}); err == nil {
		t.Fatal("expected UpgradeRequiredError opening a v10 store with a newer binary")
	}

	res, err := PrepareUpgrade(t.Context(), UpgradeOptions{
		SourcePath:    v10Path,
		BackupPath:    filepath.Join(dir, "backup-v10.db"),
		CandidatePath: filepath.Join(dir, "candidate-v11.db"),
		TargetVersion: 11,
	})
	if err != nil {
		t.Fatalf("PrepareUpgrade v10->v11: %v", err)
	}
	if res.Source.SchemaVersion != 10 || res.Candidate.SchemaVersion != 11 {
		t.Fatalf("unexpected upgrade versions: source=%d candidate=%d", res.Source.SchemaVersion, res.Candidate.SchemaVersion)
	}

	planV11, err := migrationPlanForTarget(11)
	if err != nil {
		t.Fatalf("plan v11: %v", err)
	}
	s11, err := openWithPlan(t.Context(), Options{Path: res.Candidate.Path}, planV11)
	if err != nil {
		t.Fatalf("open upgraded v11 store: %v", err)
	}
	defer func() { _ = s11.Close() }()

	// Verify SQLite uses the new state_documents_kind index for kind lookups.
	rows, err := s11.db.QueryContext(t.Context(), `EXPLAIN QUERY PLAN SELECT scope_key FROM state_documents WHERE kind=?`, "market_chart_history.current.v1")
	if err != nil {
		t.Fatalf("explain query plan: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var usedIndex bool
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan query plan: %v", err)
		}
		if strings.Contains(detail, "state_documents_kind") {
			usedIndex = true
		}
	}
	if !usedIndex {
		t.Fatal("expected query plan for state_documents WHERE kind=? to use state_documents_kind index")
	}
}

func TestPruneRetentionDeletesExpiredAndPreservesPermanentAndNewest(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "daemon.db")
	s, err := Open(t.Context(), Options{Path: dbPath})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = s.Close() }()

	now := time.Now().UTC()
	oldTime := now.Add(-60 * 24 * time.Hour)
	oldObsTime := now.Add(-200 * 24 * time.Hour)

	// Seed transient state docs (one expired, one fresh) and a permanent doc.
	for _, tc := range []struct {
		scope, kind string
	}{
		{"proposal-preparation:old", "prepared_proposal_v1"},
		{"proposal-preparation:fresh", "prepared_proposal_v1"},
		{"daemon", "permanent_doc"},
	} {
		if _, err := s.CompareAndSwapStateDocument(t.Context(), StateDocumentCAS{
			ScopeKey: tc.scope, Kind: tc.kind, JSON: []byte(`{"ok":true}`),
		}); err != nil {
			t.Fatalf("seed state doc %s: %v", tc.scope, err)
		}
	}
	// Backdate the old transient doc and permanent doc in state_documents.
	if _, err := s.db.ExecContext(t.Context(), `UPDATE state_documents SET updated_at=? WHERE scope_key IN ('proposal-preparation:old','daemon')`, formatTime(oldTime)); err != nil {
		t.Fatalf("backdate state docs: %v", err)
	}

	// Seed broker scope + two consumed preview tokens (one old, one fresh).
	scope := BrokerScope{ScopeKey: "paper:U1234567", Endpoint: "127.0.0.1:7496", ClientID: 15, Account: "U1234567", Mode: "paper"}
	oldToken := HashPreviewTokenID("old-token")
	stageWithToken(t, s, scope, "old-token", "evt-old", 101)
	stageWithToken(t, s, scope, "fresh-token", "evt-fresh", 102)
	if _, err := s.db.ExecContext(t.Context(), `DROP TRIGGER consumed_preview_tokens_no_update`); err != nil {
		t.Fatalf("drop update trigger: %v", err)
	}
	if _, err := s.db.ExecContext(t.Context(), `UPDATE consumed_preview_tokens SET consumed_at=? WHERE token_digest=?`, formatTime(oldTime), oldToken[:]); err != nil {
		t.Fatalf("backdate old token: %v", err)
	}
	if _, err := s.db.ExecContext(t.Context(), appendOnlyUpdateTrigger("consumed_preview_tokens")); err != nil {
		t.Fatalf("restore update trigger: %v", err)
	}

	// Aged observations, two of one (scope, kind): the pass must keep them all.
	for _, obs := range []ObservationInput{
		{ScopeKey: "daemon", Source: "test", Kind: "obs_pair", ObservedAt: oldObsTime.Add(-time.Hour), ContentType: "application/json", Payload: []byte(`{"n":1}`), DecisionEligible: true},
		{ScopeKey: "daemon", Source: "test", Kind: "obs_pair", ObservedAt: oldObsTime, ContentType: "application/json", Payload: []byte(`{"n":2}`), DecisionEligible: true},
		{ScopeKey: "daemon", Source: "test", Kind: "obs_sole", ObservedAt: oldObsTime, ContentType: "application/json", Payload: []byte(`{"n":3}`), DecisionEligible: true},
		// A recent observation: the evidence the clock check needs.
		{ScopeKey: "daemon", Source: "test", Kind: "obs_recent", ObservedAt: now.Add(-time.Hour), ContentType: "application/json", Payload: []byte(`{"n":4}`), DecisionEligible: true},
	} {
		if _, err := s.AppendObservation(t.Context(), obs); err != nil {
			t.Fatalf("seed observation: %v", err)
		}
	}

	opts := RetentionOptions{
		StateDocumentKinds:  []string{"prepared_proposal_v1"},
		StateDocumentBefore: now.Add(-30 * 24 * time.Hour),
		PreviewTokenBefore:  now.Add(-30 * 24 * time.Hour),
		ClockEvidenceAfter:  now.Add(-180 * 24 * time.Hour),
	}
	report, err := s.PruneRetention(t.Context(), opts)
	if err != nil {
		t.Fatalf("PruneRetention: %v", err)
	}
	if report.StateDocumentsDeleted != 1 || report.PreviewTokensDeleted != 1 {
		t.Fatalf("unexpected prune report: %+v", report)
	}

	// Verify permanent doc, fresh doc, fresh token, newest observations, and event_log survived.
	if _, ok, err := s.GetStateDocument(t.Context(), "proposal-preparation:old", "prepared_proposal_v1"); err != nil || ok {
		t.Fatalf("expected old transient doc pruned; ok=%v err=%v", ok, err)
	}
	if _, ok, err := s.GetStateDocument(t.Context(), "proposal-preparation:fresh", "prepared_proposal_v1"); err != nil || !ok {
		t.Fatalf("expected fresh transient doc kept; ok=%v err=%v", ok, err)
	}
	if _, ok, err := s.GetStateDocument(t.Context(), "daemon", "permanent_doc"); err != nil || !ok {
		t.Fatalf("expected permanent doc kept; ok=%v err=%v", ok, err)
	}
	if countRows(t, s, "event_log") != 2 {
		t.Fatalf("event_log must remain permanent; count=%d", countRows(t, s, "event_log"))
	}
	if countRows(t, s, "observations") != 4 {
		t.Fatalf("observations are never pruned, aged ones included; count=%d, want 4", countRows(t, s, "observations"))
	}

	// Append-only triggers must be re-armed.
	if _, err := s.db.ExecContext(t.Context(), `DELETE FROM observations`); err == nil {
		t.Fatal("expected observations_no_delete trigger to remain active")
	}
	if _, err := s.db.ExecContext(t.Context(), `DELETE FROM consumed_preview_tokens`); err == nil {
		t.Fatal("expected consumed_preview_tokens_no_delete trigger to remain active")
	}

	// Second sweep must be a no-op with zero head advance.
	headBefore, err := s.AuthorityHead(t.Context())
	if err != nil {
		t.Fatalf("read head: %v", err)
	}
	report2, err := s.PruneRetention(t.Context(), opts)
	if err != nil || report2.TotalDeleted() != 0 {
		t.Fatalf("expected idle second sweep: report=%+v err=%v", report2, err)
	}
	headAfter, err := s.AuthorityHead(t.Context())
	if err != nil {
		t.Fatalf("read head after: %v", err)
	}
	if headAfter != headBefore {
		t.Fatalf("idle retention sweep advanced head: %+v -> %+v", headBefore, headAfter)
	}

	// Closing and reopening must pass full schema manifest + integrity checks.
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	reopened, err := Open(t.Context(), Options{Path: dbPath})
	if err != nil {
		t.Fatalf("reopen store after retention prune: %v", err)
	}
	_ = reopened.Close()
}

func openRetentionStore(t *testing.T) *Store {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := Open(t.Context(), Options{Path: filepath.Join(dir, "daemon.db")})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func seedRetentionObservation(t *testing.T, s *Store, scope, kind string, observedAt time.Time) {
	t.Helper()
	if _, err := s.AppendObservation(t.Context(), ObservationInput{
		ScopeKey: scope, Source: "test", Kind: kind, ObservedAt: observedAt,
		ContentType: "application/json", Payload: []byte(`{"ok":true}`),
	}); err != nil {
		t.Fatalf("seed %s observation: %v", kind, err)
	}
}

// requireObservationDeleteGuard asserts the append-only delete trigger exists
// and still refuses a delete.
func requireObservationDeleteGuard(t *testing.T, s *Store) {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_master WHERE type='trigger' AND name='observations_no_delete'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("observations_no_delete trigger count = %d, want 1", n)
	}
	before := countRows(t, s, "observations")
	if _, err := s.db.ExecContext(t.Context(), `DELETE FROM observations`); err == nil {
		t.Fatal("expected observations_no_delete to refuse a delete")
	}
	if after := countRows(t, s, "observations"); after != before {
		t.Fatalf("observations changed under the delete guard: %d -> %d", before, after)
	}
}

// The ledger holds records that are read years back or by id (fill quotes,
// scorecard decisions, setup markouts, earnings identity proofs). A pass that
// deleted every aged row but the newest of its scope and kind would cost the
// scorecard its slippage history and refuse the daemon's start on a missing
// earnings proof.
func TestPruneRetentionNeverDeletesObservations(t *testing.T) {
	t.Parallel()
	s := openRetentionStore(t)
	now := time.Now().UTC()
	aged := now.Add(-200 * 24 * time.Hour)
	kinds := []string{"fill_quote", "earnings_dates.identity_outcome.v1", "scorecard.decision.v1", "reg_sho.snapshot.v1"}
	// Two aged rows per kind, so the older one is not the newest of its
	// scope and kind.
	for _, kind := range kinds {
		seedRetentionObservation(t, s, "daemon", kind, aged.Add(-time.Hour))
		seedRetentionObservation(t, s, "daemon", kind, aged)
	}
	seedRetentionObservation(t, s, "daemon", "fill_quote", now.Add(-time.Hour))
	headBefore, err := s.AuthorityHead(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	report, err := s.PruneRetention(t.Context(), RetentionOptions{
		StateDocumentKinds:  []string{"prepared_proposal_v1"},
		StateDocumentBefore: now.Add(-30 * 24 * time.Hour),
		PreviewTokenBefore:  now.Add(-30 * 24 * time.Hour),
		ClockEvidenceAfter:  now.Add(-180 * 24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("PruneRetention: %v", err)
	}
	if report.TotalDeleted() != 0 {
		t.Fatalf("deleted %+v, want nothing", report)
	}
	if got, want := countRows(t, s, "observations"), 2*len(kinds)+1; got != want {
		t.Fatalf("observations = %d, want all %d kept", got, want)
	}
	headAfter, err := s.AuthorityHead(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if headAfter != headBefore {
		t.Fatalf("a pass with nothing to prune advanced the head: %+v -> %+v", headBefore, headAfter)
	}
	requireObservationDeleteGuard(t, s)
}

func TestPruneRetentionRefusesWhenClockIsAheadOfEverythingStored(t *testing.T) {
	t.Parallel()
	s := openRetentionStore(t)
	now := time.Now().UTC()

	if _, err := s.CompareAndSwapStateDocument(t.Context(), StateDocumentCAS{
		ScopeKey: "proposal-preparation:live", Kind: "prepared_proposal_v1", JSON: []byte(`{"ok":true}`),
	}); err != nil {
		t.Fatalf("seed state doc: %v", err)
	}
	scope := BrokerScope{ScopeKey: "paper:U1234567", Endpoint: "127.0.0.1:7496", ClientID: 15, Account: "U1234567", Mode: "paper"}
	stageWithToken(t, s, scope, "live-token", "evt-live", 101)

	// A clock ten years ahead makes everything above look expired.
	future := now.Add(10 * 365 * 24 * time.Hour)
	opts := RetentionOptions{
		StateDocumentKinds:  []string{"prepared_proposal_v1"},
		StateDocumentBefore: future.Add(-30 * 24 * time.Hour),
		PreviewTokenBefore:  future.Add(-30 * 24 * time.Hour),
		ClockEvidenceAfter:  future.Add(-180 * 24 * time.Hour),
	}
	requireRefused := func(wantObservations int, wantErr error) {
		t.Helper()
		headBefore, err := s.AuthorityHead(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		report, err := s.PruneRetention(t.Context(), opts)
		if !errors.Is(err, wantErr) {
			t.Fatalf("PruneRetention err = %v, want %v", err, wantErr)
		}
		if report.TotalDeleted() != 0 {
			t.Fatalf("refused pass reported deletions: %+v", report)
		}
		if _, ok, err := s.GetStateDocument(t.Context(), "proposal-preparation:live", "prepared_proposal_v1"); err != nil || !ok {
			t.Fatalf("state document deleted under an untrusted clock: ok=%v err=%v", ok, err)
		}
		if got := countRows(t, s, "consumed_preview_tokens"); got != 1 {
			t.Fatalf("preview tokens = %d, want 1", got)
		}
		if got := countRows(t, s, "observations"); got != wantObservations {
			t.Fatalf("observations = %d, want %d", got, wantObservations)
		}
		headAfter, err := s.AuthorityHead(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if headAfter != headBefore {
			t.Fatalf("refused pass advanced the head: %+v -> %+v", headBefore, headAfter)
		}
	}

	// No observation at all: nothing to check the clock against, so nothing
	// is pruned, and a new install is not reported as a clock fault.
	requireRefused(0, nil)

	for _, kind := range []string{"fill_quote", "listed.snapshot.v1"} {
		seedRetentionObservation(t, s, "daemon", kind, now.Add(-2*time.Hour))
		seedRetentionObservation(t, s, "daemon", kind, now.Add(-time.Hour))
	}
	requireRefused(4, ErrRetentionClockUnverified)
	requireObservationDeleteGuard(t, s)

	// The same store under a sane clock is pruned normally.
	opts.StateDocumentBefore = now.Add(-30 * 24 * time.Hour)
	opts.PreviewTokenBefore = now.Add(-30 * 24 * time.Hour)
	opts.ClockEvidenceAfter = now.Add(-180 * 24 * time.Hour)
	if report, err := s.PruneRetention(t.Context(), opts); err != nil || report.TotalDeleted() != 0 {
		t.Fatalf("sane-clock pass: report=%+v err=%v, want nothing deleted and no error", report, err)
	}
}
