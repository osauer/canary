// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package coreupgrade

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/daemon/stateio"
)

// newFakeAdvancingSchemaAuthority is an authority one additive migration
// behind, whose upgrade advances the authority head.
func newFakeAdvancingSchemaAuthority(t *testing.T) (string, fakeSchemaFile) {
	t.Helper()
	root := t.TempDir()
	mustTestNoError(t, os.Chmod(root, 0o700))
	path := filepath.Join(root, "daemon.db")
	source := fakeSchemaFile{
		Version: 1, TargetVersion: 2, Evidence: "state",
		Head: corestore.AuthorityHead{AuthorityEpoch: "ffeeddccbbaa99887766554433221100", HeadGeneration: 12, LastEventSeq: 91, SignerGeneration: 4},
	}
	writeFakeSchemaFile(t, path, source)
	mustTestNoError(t, stateio.WriteAuthorityWatermark(path+".head", source.Head))
	return path, source
}

func stopSchemaUpgradeAfter(phase string) coreSchemaUpgradeOps {
	ops := fakeCoreSchemaUpgradeOps()
	ops.after = func(reached string) error {
		if reached == phase {
			return errors.New("injected crash")
		}
		return nil
	}
	return ops
}

func interruptSchemaUpgrade(t *testing.T, path string, minimum corestore.AuthorityHead, phase string) coreSchemaUpgradeArtifacts {
	t.Helper()
	if _, err := ensureCoreStoreSchemaCurrentWithOps(t.Context(), path, &minimum, time.Now(), stopSchemaUpgradeAfter(phase)); err == nil {
		t.Fatalf("upgrade did not stop after %s", phase)
	}
	manifest, exists, err := loadCoreSchemaUpgradeManifest(path)
	if err != nil || !exists {
		t.Fatalf("manifest after %s: exists=%v err=%v", phase, exists, err)
	}
	return mustTestValue(t, func() (coreSchemaUpgradeArtifacts, error) { return coreSchemaUpgradeArtifactPaths(path, manifest) })
}

func TestCoreSchemaAdvancingUpgradeResumesEveryDurableBoundary(t *testing.T) {
	for _, phase := range []string{
		coreSchemaPhaseIntent, coreSchemaPhaseCandidate, coreSchemaPhaseWatermark, coreSchemaPhaseQuiesced,
		coreSchemaPhaseRenamed, coreSchemaPhaseSynced, coreSchemaPhaseVerified,
	} {
		t.Run(phase, func(t *testing.T) {
			path, source := newFakeAdvancingSchemaAuthority(t)
			advanced := source.Head
			advanced.HeadGeneration++
			artifacts := interruptSchemaUpgrade(t, path, source.Head, phase)
			watermark, err := stateio.LoadAuthorityWatermark(path + ".head")
			if err != nil || watermark == nil {
				t.Fatalf("watermark=%v err=%v", watermark, err)
			}
			armed := phase != coreSchemaPhaseIntent && phase != coreSchemaPhaseCandidate
			if want := map[bool]corestore.AuthorityHead{false: source.Head, true: advanced}[armed]; *watermark != want {
				t.Fatalf("watermark after %s = %+v, want %+v", phase, *watermark, want)
			}
			head, err := ensureCoreStoreSchemaCurrentWithOps(t.Context(), path, watermark, time.Now(), fakeCoreSchemaUpgradeOps())
			if err != nil || head == nil || *head != advanced {
				t.Fatalf("resumed head=%+v err=%v, want %+v", head, err, advanced)
			}
			if published := readFakeSchemaFile(t, path); published.Version != 2 || published.Head != advanced || published.Evidence != source.Evidence {
				t.Fatalf("published = %+v", published)
			}
			if kept := readFakeSchemaFile(t, artifacts.backup); kept != source {
				t.Fatalf("source backup = %+v, want %+v", kept, source)
			}
			if pending, err := Pending(path); err != nil || pending {
				t.Fatalf("manifest pending=%v err=%v", pending, err)
			}
		})
	}
}

// The order of inspections, builds and durable boundaries is what makes a
// crash at any point resumable.
func TestCoreSchemaUpgradeOperationOrder(t *testing.T) {
	path, source := newFakeAdvancingSchemaAuthority(t)
	var steps []string
	ops := fakeCoreSchemaUpgradeOps()
	label := func(p string) string {
		switch {
		case p == path:
			return "live"
		case strings.Contains(p, "candidate"):
			return "candidate"
		default:
			return "backup"
		}
	}
	inspect, prepare, quiesce := ops.inspect, ops.prepare, ops.quiesce
	ops.inspect = func(ctx context.Context, o corestore.InspectOptions) (corestore.Inspection, error) {
		steps = append(steps, "inspect "+label(o.Path))
		return inspect(ctx, o)
	}
	ops.prepare = func(ctx context.Context, o corestore.UpgradeOptions) (corestore.UpgradeResult, error) {
		steps = append(steps, "prepare")
		if !o.ResetUnboundArtifacts || !o.ReplaceCandidate || o.TargetVersion != 2 {
			t.Errorf("prepare options = %+v", o)
		}
		return prepare(ctx, o)
	}
	ops.quiesce = func(ctx context.Context, o corestore.QuiesceOptions) (corestore.Inspection, error) {
		steps = append(steps, "quiesce")
		return quiesce(ctx, o)
	}
	ops.after = func(phase string) error { steps = append(steps, phase); return nil }
	if _, err := ensureCoreStoreSchemaCurrentWithOps(t.Context(), path, &source.Head, time.Now(), ops); err != nil {
		t.Fatal(err)
	}
	artifacts := []string{"inspect backup", "inspect candidate"}
	want := slices.Concat(
		[]string{"inspect live", coreSchemaPhaseIntent, "inspect live", "prepare", coreSchemaPhaseCandidate}, artifacts,
		[]string{coreSchemaPhaseWatermark}, artifacts, []string{"quiesce", coreSchemaPhaseQuiesced}, artifacts,
		[]string{coreSchemaPhaseRenamed, coreSchemaPhaseSynced, "inspect live", coreSchemaPhaseVerified, "inspect backup"})
	if !slices.Equal(steps, want) {
		t.Fatalf("steps =\n%s\nwant\n%s", strings.Join(steps, "\n"), strings.Join(want, "\n"))
	}
}

func TestCoreSchemaUpgradeSynchronizesALaggingWatermark(t *testing.T) {
	path, source := newFakeAdvancingSchemaAuthority(t)
	lagging := source.Head
	lagging.HeadGeneration--
	lagging.LastEventSeq--
	mustTestNoError(t, stateio.WriteAuthorityWatermark(path+".head", lagging))
	interruptSchemaUpgrade(t, path, lagging, coreSchemaPhaseIntent)
	watermark, err := stateio.LoadAuthorityWatermark(path + ".head")
	if err != nil || watermark == nil || *watermark != source.Head {
		t.Fatalf("watermark=%+v err=%v, want the live head before the intent is durable", watermark, err)
	}
}

func TestCoreSchemaUpgradeLeavesACurrentAuthorityAlone(t *testing.T) {
	path, source := newFakeAdvancingSchemaAuthority(t)
	source.TargetVersion = source.Version
	writeFakeSchemaFile(t, path, source)
	lagging := source.Head
	lagging.HeadGeneration--
	head, err := ensureCoreStoreSchemaCurrentWithOps(t.Context(), path, &lagging, time.Now(), stopSchemaUpgradeAfter(coreSchemaPhaseIntent))
	if err != nil || head == nil || *head != source.Head {
		t.Fatalf("head=%+v err=%v", head, err)
	}
	if pending, err := Pending(path); err != nil || pending {
		t.Fatalf("manifest pending=%v err=%v", pending, err)
	}
}

// Only a candidate lost before the watermark was armed, in an upgrade that
// advances the head, is rebuilt; every other changed artifact ends the upgrade.
func TestCoreSchemaUpgradeArtifactRecovery(t *testing.T) {
	remove := func(t *testing.T, path string) { mustTestNoError(t, os.Remove(path)) }
	damage := func(t *testing.T, path string) {
		file := readFakeSchemaFile(t, path)
		file.Evidence = "changed"
		writeFakeSchemaFile(t, path, file)
	}
	for _, tt := range []struct {
		name, phase string
		preserving  bool
		lose        func(t *testing.T, artifacts coreSchemaUpgradeArtifacts)
		want        string
	}{
		{"lost candidate", coreSchemaPhaseCandidate, false, func(t *testing.T, a coreSchemaUpgradeArtifacts) { remove(t, a.candidate) }, ""},
		{"changed candidate", coreSchemaPhaseCandidate, false, func(t *testing.T, a coreSchemaUpgradeArtifacts) { damage(t, a.candidate) }, "schema upgrade candidate fingerprint changed"},
		{"changed backup", coreSchemaPhaseCandidate, false, func(t *testing.T, a coreSchemaUpgradeArtifacts) { damage(t, a.backup) }, "schema upgrade backup fingerprint changed"},
		{"lost candidate after arming", coreSchemaPhaseWatermark, false, func(t *testing.T, a coreSchemaUpgradeArtifacts) { remove(t, a.candidate) }, "inspect schema upgrade candidate"},
		{"lost candidate of a maintenance upgrade", coreSchemaPhaseCandidate, true, func(t *testing.T, a coreSchemaUpgradeArtifacts) { remove(t, a.candidate) }, "inspect schema upgrade candidate"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path, source := newFakeAdvancingSchemaAuthority(t)
			if tt.preserving {
				path, source = newFakeMaintenanceSchemaAuthority(t, 2)
			}
			tt.lose(t, interruptSchemaUpgrade(t, path, source.Head, tt.phase))
			watermark, err := stateio.LoadAuthorityWatermark(path + ".head")
			if err != nil {
				t.Fatal(err)
			}
			_, err = ensureCoreStoreSchemaCurrentWithOps(t.Context(), path, watermark, time.Now(), fakeCoreSchemaUpgradeOps())
			if tt.want == "" {
				if published := readFakeSchemaFile(t, path); err != nil || published.Version != 2 {
					t.Fatalf("rebuilt upgrade: version %d err %v", published.Version, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %v, want %q", err, tt.want)
			}
			if live := readFakeSchemaFile(t, path); live != source {
				t.Fatalf("a refused upgrade changed the live authority to %+v", live)
			}
		})
	}
}

// A resumed upgrade refuses a live authority or watermark that moved since
// its intent was recorded.
func TestCoreSchemaUpgradeRefusesAMovedAuthority(t *testing.T) {
	for _, tt := range []struct {
		name, phase, want string
		move              func(t *testing.T, path string, source fakeSchemaFile, minimum *corestore.AuthorityHead)
	}{
		{"live head", coreSchemaPhaseIntent, "live authority does not match recorded source or candidate", func(t *testing.T, path string, source fakeSchemaFile, minimum *corestore.AuthorityHead) {
			source.Head.LastEventSeq++
			writeFakeSchemaFile(t, path, source)
			minimum.HeadGeneration++
		}},
		{"preparing watermark", coreSchemaPhaseIntent, "preparing schema upgrade watermark does not match source head", func(_ *testing.T, _ string, _ fakeSchemaFile, minimum *corestore.AuthorityHead) {
			minimum.LastEventSeq--
		}},
		{"ready watermark", coreSchemaPhaseCandidate, "schema upgrade watermark matches neither source nor candidate head", func(_ *testing.T, _ string, _ fakeSchemaFile, minimum *corestore.AuthorityHead) {
			minimum.LastEventSeq--
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path, source := newFakeAdvancingSchemaAuthority(t)
			interruptSchemaUpgrade(t, path, source.Head, tt.phase)
			minimum := source.Head
			tt.move(t, path, source, &minimum)
			if _, err := ensureCoreStoreSchemaCurrentWithOps(t.Context(), path, &minimum, time.Now(), fakeCoreSchemaUpgradeOps()); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %v, want %q", err, tt.want)
			}
		})
	}
}

// TestCoreSchemaMaintenanceSummaryRefusals pins which defect a refused
// maintenance summary names, in the order the repairs shipped.
func TestCoreSchemaMaintenanceSummaryRefusals(t *testing.T) {
	digest := strings.Repeat("a", 64)
	full := func() coreSchemaUpgradeMaintenance {
		dedup := statementDedupTestSummary(3)
		return coreSchemaUpgradeMaintenance{
			Discard: &corestore.ObservationDiscardSummary{MigrationVersion: contractCachePruneMigrationVersion, MigrationName: contractCachePruneMigrationName,
				Selector: contractCachePruneSelector, OrderedDigestSHA256: digest},
			EventDiscard: &corestore.EventDiscardSummary{MigrationVersion: alertEpisodePruneMigrationVersion, MigrationName: alertEpisodePruneMigrationName,
				Selector: alertEpisodePruneSelector, OrderedDigestSHA256: digest},
			OperationalPrune: &corestore.OperationalPruneSummary{MigrationVersion: betaOperationalPruneMigrationVersion, MigrationName: betaOperationalPruneMigrationName,
				Selector: betaOperationalPruneReceiptSelector, ObservationDigestSHA256: digest, EventDigestSHA256: digest},
			StatementVersionDedup: &dedup, Compacted: true, RetireSourceBackup: true,
		}
	}
	if err := validateCoreSchemaUpgradeMaintenance(full()); err != nil {
		t.Fatalf("a complete summary was refused: %v", err)
	}
	for _, tt := range []struct {
		name, want string
		edit       func(m *coreSchemaUpgradeMaintenance)
	}{
		{"none", "no authorized typed discard", func(m *coreSchemaUpgradeMaintenance) { *m = coreSchemaUpgradeMaintenance{} }},
		{"observation migration before its rows", "not the authorized contract-cache discard", func(m *coreSchemaUpgradeMaintenance) { m.Discard.MigrationVersion, m.Discard.RemovedRows = 5, -1 }},
		{"observation rows before the event repair", "observation discard summary is invalid", func(m *coreSchemaUpgradeMaintenance) {
			m.Discard.RemovedRows, m.EventDiscard.MigrationName = -1, "x"
		}},
		{"observation bytes", "zero-row observation discard", func(m *coreSchemaUpgradeMaintenance) { m.Discard.PayloadBytes = 1 }},
		{"event selector", "not the authorized alert-event discard", func(m *coreSchemaUpgradeMaintenance) { m.EventDiscard.Selector.EventType = "x" }},
		{"event digest", "event discard summary is invalid", func(m *coreSchemaUpgradeMaintenance) { m.EventDiscard.OrderedDigestSHA256 = "" }},
		{"event bytes", "zero-row event discard", func(m *coreSchemaUpgradeMaintenance) { m.EventDiscard.PayloadBytes = 1 }},
		{"operational migration", "not the authorized operational prune", func(m *coreSchemaUpgradeMaintenance) { m.OperationalPrune.MigrationName = "x" }},
		{"operational rows", "operational prune summary is invalid", func(m *coreSchemaUpgradeMaintenance) { m.OperationalPrune.RemovedStressTransitionRows = -1 }},
		{"operational bytes", "zero-row operational prune", func(m *coreSchemaUpgradeMaintenance) { m.OperationalPrune.RemovedEventPayloadBytes = 1 }},
		{"dedup rows", "statement-version dedup summary is invalid", func(m *coreSchemaUpgradeMaintenance) { m.StatementVersionDedup.RemovedMetadataRows = -1 }},
		{"dedup bytes before compaction", "zero-row statement-version dedup", func(m *coreSchemaUpgradeMaintenance) {
			m.StatementVersionDedup.RemovedRecordRows, m.Compacted = 0, false
		}},
		{"not compacted before the backup", "did not compact the candidate", func(m *coreSchemaUpgradeMaintenance) { m.Compacted, m.RetireSourceBackup = false, false }},
		{"rows removed, backup kept", "did not authorize source-backup retirement", func(m *coreSchemaUpgradeMaintenance) { m.RetireSourceBackup = false }},
		{"no rows removed, backup retired", "zero-row maintenance cannot retire", func(m *coreSchemaUpgradeMaintenance) { m.StatementVersionDedup = nil }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := full()
			tt.edit(&m)
			if err := validateCoreSchemaUpgradeMaintenance(m); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %v, want %q", err, tt.want)
			}
		})
	}
}
