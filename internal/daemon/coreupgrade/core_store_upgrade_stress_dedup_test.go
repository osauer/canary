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
	if err != nil || !ok || loaded.Version != coreSchemaMaintenanceReceiptVersion || !equalCoreSchemaMaintenanceReceipt(loaded, receipt) {
		t.Fatalf("loaded receipt=%+v ok=%v err=%v", loaded, ok, err)
	}
	receipt.StressDecisionDedup = nil
	if err := validateCoreSchemaMaintenanceReceipt(receipt); err == nil {
		t.Fatal("accepted a current receipt without its dedup summary")
	}
}
