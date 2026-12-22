// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package state

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/rpc"
)

// alertLedgerFixture builds a ledger through the store's own transitions: one
// occurrence delivered on its second attempt under scope A, archived when the
// authority moved to scope B, and one live occurrence under scope B.
func alertLedgerFixture(t *testing.T) (*Store, []byte) {
	t.Helper()
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	enableTestAlertDelivery(t, store)
	source := rpc.AlertSourceStress
	sources := []rpc.AlertSource{source}
	base := time.Date(2026, 7, 20, 16, 0, 0, 0, time.UTC)
	first := testAlertCandidate(t, source, rpc.AlertKindPortfolioRisk, "ledger-first", "open-1", base)
	if _, err := store.ObserveAlertSnapshot(testAlertSnapshot(base, sources, sources, rpc.AlertCoverageCurrent, first)); err != nil {
		t.Fatal(err)
	}
	target := AlertDeliveryTargetRef("ledger-device", "ledger-subscription")
	at := base.Add(time.Second)
	for _, outcome := range []AlertDeliveryCompletion{AlertDeliveryCompletionRetryable, AlertDeliveryCompletionAccepted} {
		reservation, send, err := store.BeginAlertDelivery(first.OccurrenceKey, target, at)
		if err != nil || !send {
			t.Fatalf("reservation send=%v err=%v", send, err)
		}
		if _, confirmed, err := store.ConfirmAlertTransport(reservation.AttemptID, at); err != nil || !confirmed {
			t.Fatalf("confirmation confirmed=%v err=%v", confirmed, err)
		}
		done, err := store.CompleteAlertDelivery(reservation.AttemptID, outcome, at)
		if err != nil {
			t.Fatal(err)
		}
		at = done.RetryAt
	}
	scopeB, err := rpc.BuildAlertAuthorityScope("LEDGER-B", "live")
	if err != nil {
		t.Fatal(err)
	}
	movedAt := base.Add(10 * time.Minute)
	second := testAlertCandidate(t, source, rpc.AlertKindPortfolioRisk, "ledger-second", "open-2", movedAt)
	moved := testAlertSnapshot(movedAt, sources, sources, rpc.AlertCoverageCurrent, second)
	moved.AuthorityScope = scopeB
	if _, err := store.ObserveAlertSnapshot(moved); err != nil {
		t.Fatal(err)
	}
	data := store.data.AlertDelivery
	if len(data.Occurrences) != 2 || len(data.Episodes) != 2 || len(data.PreviousContexts) != 1 || len(data.Attempts) != 2 || len(data.Receipts) != 1 {
		t.Fatalf("fixture shape: %+v", data)
	}
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return store, raw
}

type alertLedgerDefect struct {
	name   string
	damage func(*alertDeliveryData)
	want   string
}

// alertLedgerDefects lists one or more defects for every section of a
// persisted ledger, in the order the sections are checked.
func alertLedgerDefects() []alertLedgerDefect {
	past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	late := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	return []alertLedgerDefect{
		{"generation", func(d *alertDeliveryData) { d.Generation = 0 }, "invalid alert delivery version or generation"},
		{"scoped watermarks missing", func(d *alertDeliveryData) { d.SourceWatermarksByScope = nil }, "missing scoped alert delivery watermarks"},
		{"baselines missing", func(d *alertDeliveryData) { d.Baselines = nil }, "missing alert delivery baselines"},
		{"health", func(d *alertDeliveryData) { d.Health.UpdatedAt = time.Time{} }, "invalid alert delivery health"},
		{"episode scope", func(d *alertDeliveryData) { d.Episodes[0].AuthorityScope = "x" }, "invalid alert delivery episode scope"},
		{"episode duplicate", func(d *alertDeliveryData) { d.Episodes = append(d.Episodes, d.Episodes[0]) }, "invalid alert delivery episode"},
		{"occurrence scope", func(d *alertDeliveryData) { d.Occurrences[0].AuthorityScope = "x" }, "invalid alert delivery occurrence scope"},
		{"occurrence display", func(d *alertDeliveryData) { d.Occurrences[0].DisplayID = "x" }, "invalid alert delivery occurrence metadata"},
		{"occurrence disposition", func(d *alertDeliveryData) { d.Occurrences[0].Disposition = "x" }, "invalid alert delivery occurrence metadata"},
		{"occurrence interval", func(d *alertDeliveryData) { d.Occurrences[0].FirstSeenAt = late }, "invalid alert delivery occurrence observation interval"},
		{"occurrence end state", func(d *alertDeliveryData) { d.Occurrences[0].EndReason = AlertDeliveryEndRecovered }, "invalid alert delivery occurrence end state"},
		{"occurrence end time", func(d *alertDeliveryData) { d.Occurrences[0].EndedAt = past }, "invalid alert delivery occurrence end time"},
		{"occurrence end reason", func(d *alertDeliveryData) {
			d.Occurrences[0].EndedAt, d.Occurrences[0].EndReason = late, AlertDeliveryEndRecovered
		}, "invalid alert delivery occurrence end reason"},
		{"occurrence duplicate", func(d *alertDeliveryData) { d.Occurrences = append(d.Occurrences, d.Occurrences[0]) }, "duplicate alert delivery occurrence"},
		{"attention above high water", func(d *alertDeliveryData) { d.Occurrences[1].AttentionSeq = 99 }, "alert delivery attention exceeds high-water"},
		{"attention duplicate", func(d *alertDeliveryData) { d.Occurrences[1].AttentionSeq = d.Occurrences[0].AttentionSeq }, "duplicate alert delivery attention sequence"},
		{"context scope", func(d *alertDeliveryData) { d.PreviousContexts[0].AuthorityScope = "x" }, "invalid previous alert context scope"},
		{"context origin", func(d *alertDeliveryData) { d.PreviousContexts[0].PriorDisplayID = "x" }, "previous alert context origin mismatch"},
		{"context lifecycle", func(d *alertDeliveryData) { d.PreviousContexts[0].EndReason = "x" }, "invalid previous alert context lifecycle"},
		{"context duplicate", func(d *alertDeliveryData) { d.PreviousContexts = append(d.PreviousContexts, d.PreviousContexts[0]) }, "duplicate previous alert context sequence"},
		{"context disposition", func(d *alertDeliveryData) { d.PreviousContexts[0].Disposition = "x" }, "invalid previous alert context disposition"},
		{"dormant without context", func(d *alertDeliveryData) { d.PreviousContexts = nil }, "dormant alert occurrence lacks previous-context projection"},
		{"attention cursor", func(d *alertDeliveryData) { d.AttentionHighWaterSeq++ }, "invalid alert delivery attention cursor"},
		{"episode occurrence", func(d *alertDeliveryData) { d.Episodes[0].CurrentOccurrenceKey = "x" }, "alert delivery episode current state mismatch"},
		{"attempt scope", func(d *alertDeliveryData) { d.Attempts[0].AuthorityScope = "x" }, "invalid alert delivery attempt scope"},
		{"attempt class", func(d *alertDeliveryData) { d.Attempts[0].Class = "x" }, "invalid alert delivery attempt"},
		{"attempt sequence", func(d *alertDeliveryData) { d.Attempts[0].AttemptNumber = 2 }, "invalid alert delivery attempt sequence or identity"},
		{"attempt lifecycle", func(d *alertDeliveryData) { d.Attempts[0].RetryAt = late }, "invalid alert delivery attempt lifecycle"},
		{"attempt retirement", func(d *alertDeliveryData) { d.Attempts[1].RetiredAt = late }, "alert delivery attempt retirement mismatches target tombstone"},
		{"attempt transition", func(d *alertDeliveryData) {
			d.Attempts[0].Class, d.Attempts[0].Disposition, d.Attempts[0].RetryAt = AlertDeliveryAttemptRejected, AlertDeliveryCompletionApplied, time.Time{}
		}, "invalid alert delivery attempt transition chain"},
		{"receipt scope", func(d *alertDeliveryData) { d.Receipts[0].AuthorityScope = "x" }, "invalid alert delivery receipt scope"},
		{"receipt key", func(d *alertDeliveryData) { d.Receipts[0].ReceiptKey = "x" }, "invalid alert delivery receipt"},
		{"receipt duplicate", func(d *alertDeliveryData) { d.Receipts = append(d.Receipts, d.Receipts[0]) }, "duplicate alert delivery receipt"},
		{"receipt acceptance", func(d *alertDeliveryData) { d.Receipts[0].AcceptedAt = late }, "alert delivery receipt lacks matching latest acceptance"},
		{"receipt retirement", func(d *alertDeliveryData) { d.Receipts[0].RetiredAt = late }, "alert delivery receipt retirement mismatches latest acceptance"},
		{"acceptance without receipt", func(d *alertDeliveryData) { d.Receipts = nil }, "accepted alert delivery attempt lacks receipt"},
		{"retired target", func(d *alertDeliveryData) { d.RetiredTargets["x"] = late }, "invalid alert delivery retired target"},
		{"baseline", func(d *alertDeliveryData) { d.Baselines["x"] = alertDeliveryBaseline{} }, "invalid alert delivery baseline"},
		{"watermark", func(d *alertDeliveryData) { d.SourceWatermarks["x"] = late }, "invalid alert delivery source watermark"},
		{"scoped watermarks", func(d *alertDeliveryData) { d.SourceWatermarksByScope["x"] = nil }, "invalid scoped alert delivery watermarks"},
		{"scoped watermark", func(d *alertDeliveryData) {
			d.SourceWatermarksByScope[d.Snapshot.AuthorityScope][rpc.AlertSourceStress] = time.Time{}
		}, "invalid scoped alert delivery source watermark"},
		{"current watermarks", func(d *alertDeliveryData) { d.SourceWatermarks[rpc.AlertSourceStress] = late }, "current alert delivery watermarks mismatch authority scope"},
	}
}

func validateAlertLedger(t *testing.T, store *Store, raw []byte, damage ...func(*alertDeliveryData)) error {
	t.Helper()
	var data alertDeliveryData
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	for _, f := range damage {
		f(&data)
	}
	store.data.AlertDelivery = &data
	return store.validateAlertDeliveryState()
}

// A persisted ledger is refused with the reason of its first defect: the
// quarantine record names that reason, and a later section never masks it.
func TestAlertLedgerValidationNamesTheFirstDefect(t *testing.T) {
	store, raw := alertLedgerFixture(t)
	if err := validateAlertLedger(t, store, raw); err != nil {
		t.Fatalf("valid ledger refused: %v", err)
	}
	if err := validateAlertLedger(t, store, raw, func(d *alertDeliveryData) { d.RetiredTargets = nil }); err != nil {
		t.Fatalf("a ledger written before retired targets existed was refused: %v", err)
	}
	last := func(d *alertDeliveryData) { d.SourceWatermarks[rpc.AlertSourceStress] = time.Time{} }
	for _, tc := range alertLedgerDefects() {
		t.Run(tc.name, func(t *testing.T) {
			want := ErrInvalidPersistedState.Error() + ": " + tc.want
			err := validateAlertLedger(t, store, raw, tc.damage)
			if !errors.Is(err, ErrInvalidPersistedState) || err.Error() != want {
				t.Fatalf("err = %v, want %s", err, want)
			}
			if tc.name == "scoped watermarks" || tc.name == "scoped watermark" || tc.name == "current watermarks" {
				return
			}
			if err := validateAlertLedger(t, store, raw, tc.damage, last); err == nil || err.Error() != want {
				t.Fatalf("with a later defect too: err = %v, want %s", err, want)
			}
		})
	}
}

func TestAlertAttemptLifecycleByClass(t *testing.T) {
	reserved := time.Date(2026, 7, 20, 16, 0, 0, 0, time.UTC)
	done := reserved.Add(time.Second)
	retry := done.Add(time.Minute)
	applied, inactive, retiredBy := AlertDeliveryCompletionApplied, AlertDeliveryCompletionInactive, AlertDeliveryCompletionRetired
	none := time.Time{}
	for _, tc := range []struct {
		name                        string
		class                       string
		number                      int
		completed, retryAt, retired time.Time
		disposition                 AlertDeliveryCompletionDisposition
		want                        bool
	}{
		{"reserved", AlertDeliveryAttemptReserved, 1, none, none, none, "", true},
		{"reserved but completed", AlertDeliveryAttemptReserved, 1, done, none, none, "", false},
		{"completed before reserved", AlertDeliveryAttemptAccepted, 1, reserved.Add(-1), none, none, applied, false},
		{"confirmed", AlertDeliveryAttemptConfirmed, 1, none, none, none, "", true},
		{"confirmed then retired", AlertDeliveryAttemptConfirmed, 1, none, none, done, retiredBy, true},
		{"confirmed, retirement unnamed", AlertDeliveryAttemptConfirmed, 1, none, none, done, "", false},
		{"accepted", AlertDeliveryAttemptAccepted, 1, done, none, none, applied, true},
		{"accepted, later retired", AlertDeliveryAttemptAccepted, 1, done, none, done, applied, true},
		{"accepted, retired without stamp", AlertDeliveryAttemptAccepted, 1, done, none, none, retiredBy, false},
		{"accepted without disposition", AlertDeliveryAttemptAccepted, 1, done, none, none, "", false},
		{"rejected with retry", AlertDeliveryAttemptRejected, 1, done, retry, none, applied, false},
		{"retry on schedule", AlertDeliveryAttemptRetry, 1, done, retry, none, applied, true},
		{"retry off schedule", AlertDeliveryAttemptRetry, 2, done, retry, none, applied, false},
		{"retry past the last delay", AlertDeliveryAttemptRetry, 4, done, retry, none, applied, false},
		{"retry inactive", AlertDeliveryAttemptRetry, 1, done, none, none, inactive, true},
		{"retry inactive but scheduled", AlertDeliveryAttemptRetry, 1, done, retry, none, inactive, false},
		{"retry retired", AlertDeliveryAttemptRetry, 1, done, none, done, retiredBy, true},
		{"interrupted on schedule", AlertDeliveryAttemptInterrupted, 1, done, retry, none, "", true},
		{"interrupted unscheduled", AlertDeliveryAttemptInterrupted, 1, done, none, none, "", false},
		{"interrupted last attempt", AlertDeliveryAttemptInterrupted, 4, done, none, none, "", true},
		{"interrupted inactive, retired later", AlertDeliveryAttemptInterrupted, 1, done, none, done, inactive, true},
		{"interrupted applied", AlertDeliveryAttemptInterrupted, 1, done, retry, none, applied, false},
		{"retired", AlertDeliveryAttemptRetired, 1, done, none, done, retiredBy, true},
		{"inactive", AlertDeliveryAttemptInactive, 1, done, none, none, inactive, true},
		{"exhausted", AlertDeliveryAttemptExhausted, 4, done, none, none, applied, true},
		{"exhausted early", AlertDeliveryAttemptExhausted, 3, done, none, none, applied, false},
		{"mode suppressed", AlertDeliveryAttemptModeSuppressed, 1, done, none, none, "", true},
		{"unknown", "x", 1, done, none, none, "", false},
	} {
		got := validAlertDeliveryAttemptLifecycle(alertDeliveryAttempt{
			Class: tc.class, AttemptNumber: tc.number, ReservedAt: reserved,
			CompletedAt: tc.completed, RetryAt: tc.retryAt, RetiredAt: tc.retired, Disposition: tc.disposition,
		})
		if got != tc.want {
			t.Errorf("%s: valid = %v, want %v", tc.name, got, tc.want)
		}
	}
}
