// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package coreupgrade

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

// The v12 stress-decision dedup binds into the upgrade manifest and receipt
// like the earlier repairs, and only to an upgrade that runs migration 12.
func TestCoreSchemaStressDedupMaintenanceBindsToItsMigration(t *testing.T) {
	summary := corestore.StressDecisionDedupSummary{
		MigrationVersion: stressDecisionDedupMigrationVersion, MigrationName: stressDecisionDedupMigrationName,
		Selector: stressDecisionDedupReceiptSelector, RemovedEventRows: 3, RemovedTransitionRows: 3, RemovedPayloadBytes: 30,
		OrderedDigestSHA256: strings.Repeat("a", 64),
	}
	bind := func(s corestore.StressDecisionDedupSummary) (*coreSchemaUpgradeMaintenance, error) {
		return coreSchemaUpgradeMaintenanceFromResult(corestore.UpgradeResult{Maintenance: corestore.UpgradeMaintenanceResult{
			StressDecisionDedups: []corestore.StressDecisionDedupSummary{s}, Compacted: true, SourceBackupRetirementRequired: s.RemovedEventRows > 0,
		}})
	}
	bound, err := bind(summary)
	if err != nil || bound == nil || !bound.RetireSourceBackup {
		t.Fatalf("bound=%+v err=%v", bound, err)
	}
	if !coreSchemaUpgradeMaintenanceMatchesTarget(*bound, 11, 12) || coreSchemaUpgradeMaintenanceMatchesTarget(*bound, 8, 12) || coreSchemaUpgradeMaintenanceMatchesTarget(*bound, 10, 11) {
		t.Fatal("the dedup summary matched an upgrade with other pending repairs, or missed its own")
	}
	for name, change := range map[string]func(*corestore.StressDecisionDedupSummary){
		"selector":             func(s *corestore.StressDecisionDedupSummary) { s.Selector.Predicate = "other" },
		"more children":        func(s *corestore.StressDecisionDedupSummary) { s.RemovedTransitionRows = 4 },
		"bytes without a row":  func(s *corestore.StressDecisionDedupSummary) { s.RemovedEventRows, s.RemovedTransitionRows = 0, 0 },
		"another migration":    func(s *corestore.StressDecisionDedupSummary) { s.MigrationVersion = 9 },
		"digest not a SHA-256": func(s *corestore.StressDecisionDedupSummary) { s.OrderedDigestSHA256 = "a" },
	} {
		bad := summary
		change(&bad)
		if _, err := bind(bad); err == nil {
			t.Errorf("accepted a summary with a wrong %s", name)
		}
	}

	head := corestore.AuthorityHead{AuthorityEpoch: strings.Repeat("e", 32), HeadGeneration: 2, LastEventSeq: 1, SignerGeneration: 1}
	candidate := head
	candidate.HeadGeneration++
	receipt := coreSchemaMaintenanceReceiptFromManifest(coreSchemaUpgradeManifest{
		UpgradeID: strings.Repeat("1", 24), SourceVersion: 11, TargetVersion: 12, SourceHead: head, CandidateHead: &candidate,
		BackupSHA256: strings.Repeat("d", 64), BackupBytes: 100, TargetBackupSHA256: strings.Repeat("f", 64), TargetBackupBytes: 50,
		Maintenance: bound,
	})
	path := filepath.Join(t.TempDir(), "backups", "receipt.json")
	if err := writeCoreSchemaMaintenanceReceipt(path, receipt); err != nil {
		t.Fatal(err)
	}
	loaded, ok, err := loadCoreSchemaMaintenanceReceipt(path)
	if err != nil || !ok || loaded.Version != coreSchemaMaintenanceReceiptStressVersion || !equalCoreSchemaMaintenanceReceipt(loaded, receipt) {
		t.Fatalf("loaded receipt=%+v ok=%v err=%v", loaded, ok, err)
	}
	receipt.StressDecisionDedup = nil
	if err := validateCoreSchemaMaintenanceReceipt(receipt); err == nil {
		t.Fatal("accepted a v12 receipt without its dedup summary")
	}
}

// The v14 stored-repeat prune binds the same way, and an upgrade from before
// the stress dedup carries both summaries.
func TestCoreSchemaStoredRepeatPruneBindsToItsMigration(t *testing.T) {
	stress := corestore.StressDecisionDedupSummary{
		MigrationVersion: stressDecisionDedupMigrationVersion, MigrationName: stressDecisionDedupMigrationName,
		Selector: stressDecisionDedupReceiptSelector, OrderedDigestSHA256: strings.Repeat("a", 64),
	}
	prune := corestore.StoredRepeatPruneSummary{
		MigrationVersion: storedRepeatPruneMigrationVersion, MigrationName: storedRepeatPruneMigrationName,
		Selector: storedRepeatPruneReceiptSelector, RemovedEventRows: 4, RemovedOrderEventRows: 4, RemovedInstrumentRows: 1,
		RemovedPayloadBytes: 50, OrderedDigestSHA256: strings.Repeat("b", 64),
	}
	bind := func(p corestore.StoredRepeatPruneSummary, stresses ...corestore.StressDecisionDedupSummary) (*coreSchemaUpgradeMaintenance, error) {
		return coreSchemaUpgradeMaintenanceFromResult(corestore.UpgradeResult{Maintenance: corestore.UpgradeMaintenanceResult{
			StressDecisionDedups: stresses, StoredRepeatPrunes: []corestore.StoredRepeatPruneSummary{p}, Compacted: true, SourceBackupRetirementRequired: true,
		}})
	}
	alone, err := bind(prune)
	if err != nil || !coreSchemaUpgradeMaintenanceMatchesTarget(*alone, 13, 14) || coreSchemaUpgradeMaintenanceMatchesTarget(*alone, 11, 14) {
		t.Fatalf("v13 to v14: %+v, %v", alone, err)
	}
	both, err := bind(prune, stress)
	if err != nil || !coreSchemaUpgradeMaintenanceMatchesTarget(*both, 11, 14) || coreSchemaUpgradeMaintenanceMatchesTarget(*both, 13, 14) {
		t.Fatalf("v11 to v14: %+v, %v", both, err)
	}
	bad := prune
	bad.RemovedOrderEventRows = 5
	if _, err := bind(bad); err == nil {
		t.Error("accepted more projection rows than events")
	}
	bad = prune
	bad.Selector.Predicate = "other"
	if _, err := bind(bad); err == nil {
		t.Error("accepted an unknown selector")
	}

	head := corestore.AuthorityHead{AuthorityEpoch: strings.Repeat("e", 32), HeadGeneration: 2, LastEventSeq: 1, SignerGeneration: 1}
	candidate := head
	candidate.HeadGeneration++
	receipt := coreSchemaMaintenanceReceiptFromManifest(coreSchemaUpgradeManifest{
		UpgradeID: strings.Repeat("1", 24), SourceVersion: 11, TargetVersion: 14, SourceHead: head, CandidateHead: &candidate,
		BackupSHA256: strings.Repeat("d", 64), BackupBytes: 100, TargetBackupSHA256: strings.Repeat("f", 64), TargetBackupBytes: 50,
		Maintenance: both,
	})
	path := filepath.Join(t.TempDir(), "backups", "receipt.json")
	if err := writeCoreSchemaMaintenanceReceipt(path, receipt); err != nil {
		t.Fatal(err)
	}
	loaded, ok, err := loadCoreSchemaMaintenanceReceipt(path)
	if err != nil || !ok || loaded.Version != coreSchemaMaintenanceReceiptVersion || !equalCoreSchemaMaintenanceReceipt(loaded, receipt) {
		t.Fatalf("loaded receipt=%+v ok=%v err=%v", loaded, ok, err)
	}
}
