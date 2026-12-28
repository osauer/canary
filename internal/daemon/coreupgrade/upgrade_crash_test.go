// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package coreupgrade

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
)

func mustTestNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func mustTestValue[T any](t *testing.T, fn func() (T, error)) T {
	t.Helper()
	v, err := fn()
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestCoreSchemaMaintenanceUpgradeResumesEveryDurableBoundaryWithoutRestampingHead(t *testing.T) {
	phases := []string{
		coreSchemaPhaseIntent,
		coreSchemaPhaseCandidate,
		coreSchemaPhaseWatermark,
		coreSchemaPhaseQuiesced,
		coreSchemaPhaseRenamed,
		coreSchemaPhaseSynced,
		coreSchemaPhaseVerified,
		coreSchemaPhaseTarget,
		coreSchemaPhaseReceipt,
		coreSchemaPhaseRetired,
		coreSchemaPhaseRetireSync,
	}
	for _, phase := range phases {
		t.Run(phase, func(t *testing.T) {
			databasePath, source := newFakeMaintenanceSchemaAuthority(t, 2)
			watermarkPath := databasePath + ".head"
			fixedModTime := time.Unix(1_700_000_000, 123_000_000)
			mustTestNoError(t, os.Chtimes(watermarkPath, fixedModTime, fixedModTime))
			watermarkBefore := mustTestValue(t, func() ([]byte, error) { return os.ReadFile(watermarkPath) })
			watermarkInfoBefore := mustTestValue(t, func() (os.FileInfo, error) { return os.Stat(watermarkPath) })

			minimum := source.Head
			ops := fakeCoreSchemaUpgradeOps()
			ops.after = func(reached string) error {
				if reached == phase {
					return errors.New("injected crash")
				}
				return nil
			}
			if _, err := ensureCoreStoreSchemaCurrentWithOps(t.Context(), databasePath, &minimum, time.Now(), ops); err == nil {
				t.Fatalf("maintenance upgrade did not stop after %s", phase)
			}
			manifest, exists, err := loadCoreSchemaUpgradeManifest(databasePath)
			if err != nil || !exists {
				t.Fatalf("durable maintenance manifest after %s: exists=%v err=%v", phase, exists, err)
			}
			artifacts := mustTestValue(t, func() (coreSchemaUpgradeArtifacts, error) {
				return coreSchemaUpgradeArtifactPaths(databasePath, manifest)
			})

			resumedMinimum, err := stateio.LoadAuthorityWatermark(watermarkPath)
			if err != nil || resumedMinimum == nil {
				t.Fatalf("load preserved watermark: head=%+v err=%v", resumedMinimum, err)
			}
			gotHead, err := ensureCoreStoreSchemaCurrentWithOps(t.Context(), databasePath, resumedMinimum, time.Now(), fakeCoreSchemaUpgradeOps())
			if err != nil {
				t.Fatalf("resume maintenance after %s: %v", phase, err)
			}
			if gotHead == nil || *gotHead != source.Head {
				t.Fatalf("maintenance head=%+v want preserved %+v", gotHead, source.Head)
			}
			published := readFakeSchemaFile(t, databasePath)
			if published.Version != contractCachePruneMigrationVersion || published.Head != source.Head || published.Evidence != source.Evidence {
				t.Fatalf("published maintenance authority=%+v", published)
			}
			watermarkAfter := mustTestValue(t, func() ([]byte, error) { return os.ReadFile(watermarkPath) })
			if !bytes.Equal(watermarkBefore, watermarkAfter) {
				t.Fatal("head-preserving maintenance rewrote watermark bytes")
			}
			info := mustTestValue(t, func() (os.FileInfo, error) { return os.Stat(watermarkPath) })
			if !info.ModTime().Equal(fixedModTime) {
				t.Fatalf("head-preserving maintenance restamped watermark mtime: got %s want %s", info.ModTime(), fixedModTime)
			}
			if !os.SameFile(watermarkInfoBefore, info) {
				t.Fatal("head-preserving maintenance replaced watermark inode")
			}
			if pending, err := Pending(databasePath); err != nil || pending {
				t.Fatalf("maintenance manifest pending=%v err=%v", pending, err)
			}
			if _, err := os.Lstat(artifacts.backup); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("oversized source backup was not retired: %v", err)
			}
			if _, err := os.Stat(artifacts.targetBackup); err != nil {
				t.Fatalf("compact target backup missing: %v", err)
			}
			receipt, ok, err := loadCoreSchemaMaintenanceReceipt(artifacts.receipt)
			if err != nil || !ok {
				t.Fatalf("maintenance receipt: ok=%v err=%v", ok, err)
			}
			if receipt.UpgradeID != manifest.UpgradeID || receipt.Version != 1 || receipt.EventDiscard != nil ||
				receipt.Discard.MigrationVersion != contractCachePruneMigrationVersion || receipt.Discard.Selector != contractCachePruneSelector ||
				receipt.Discard.RemovedRows != 2 || receipt.Discard.PayloadBytes != 200 ||
				receipt.Source.SchemaVersion != contractCachePruneMigrationVersion-1 || receipt.Source.Head != source.Head ||
				receipt.Target.SchemaVersion != contractCachePruneMigrationVersion || receipt.Target.Head != source.Head {
				t.Fatalf("maintenance receipt does not bind exact repair: %+v", receipt)
			}
			targetDigest, targetBytes, err := hashPrivateUpgradeArtifact(artifacts.targetBackup)
			if err != nil {
				t.Fatal(err)
			}
			if receipt.Target.SHA256 != targetDigest || receipt.Target.Bytes != targetBytes {
				t.Fatalf("maintenance receipt target fingerprint=%+v want %s/%d", receipt.Target, targetDigest, targetBytes)
			}
			mustTestNoError(t, requireIndependentUpgradeArtifacts(databasePath, artifacts.targetBackup))
		})
	}
}

func TestCoreSchemaMaintenanceFailsClosedWithoutReceiptAfterPublication(t *testing.T) {
	databasePath, source := newFakeMaintenanceSchemaAuthority(t, 1)
	minimum := source.Head
	ops := fakeCoreSchemaUpgradeOps()
	ops.after = func(phase string) error {
		if phase == coreSchemaPhaseVerified {
			return errors.New("injected crash")
		}
		return nil
	}
	if _, err := ensureCoreStoreSchemaCurrentWithOps(t.Context(), databasePath, &minimum, time.Now(), ops); err == nil {
		t.Fatal("maintenance did not stop after publication verification")
	}
	manifest, exists, err := loadCoreSchemaUpgradeManifest(databasePath)
	if err != nil || !exists {
		t.Fatal(err)
	}
	artifacts := mustTestValue(t, func() (coreSchemaUpgradeArtifacts, error) {
		return coreSchemaUpgradeArtifactPaths(databasePath, manifest)
	})
	mustTestNoError(t, os.Remove(artifacts.backup))
	if _, err := ensureCoreStoreSchemaCurrentWithOps(t.Context(), databasePath, &minimum, time.Now(), fakeCoreSchemaUpgradeOps()); err == nil {
		t.Fatal("missing source backup without receipt was accepted")
	}
	if pending, err := Pending(databasePath); err != nil || !pending {
		t.Fatalf("failed-closed maintenance manifest pending=%v err=%v", pending, err)
	}
}

func newFakeMaintenanceSchemaAuthority(t *testing.T, rows int64) (string, fakeSchemaFile) {
	t.Helper()
	root := t.TempDir()
	mustTestNoError(t, os.Chmod(root, 0o700))
	path := filepath.Join(root, "daemon.db")
	source := fakeSchemaFile{
		Version:       contractCachePruneMigrationVersion - 1,
		TargetVersion: contractCachePruneMigrationVersion,
		Head: corestore.AuthorityHead{
			AuthorityEpoch: "ffeeddccbbaa99887766554433221100", HeadGeneration: 12,
			LastEventSeq: 91, SignerGeneration: 4,
		},
		Evidence:        "preserved-state-and-near-match-evidence",
		MaintenanceRows: rows,
	}
	writeFakeSchemaFile(t, path, source)
	mustTestNoError(t, stateio.WriteAuthorityWatermark(path+".head", source.Head))
	return path, source
}

type fakeSchemaFile struct {
	Version         int                     `json:"version"`
	TargetVersion   int                     `json:"target_version,omitempty"`
	Head            corestore.AuthorityHead `json:"head"`
	Evidence        string                  `json:"evidence"`
	MaintenanceRows int64                   `json:"maintenance_rows,omitempty"`
}

func fakeCoreSchemaUpgradeOps() coreSchemaUpgradeOps {
	return coreSchemaUpgradeOps{
		inspect: fakeInspectSchema, prepare: fakePrepareSchemaUpgrade,
		recompute: fakeRecomputeSchemaUpgradeMaintenance, targetBackup: fakePrepareSchemaTargetBackup,
		quiesce: func(ctx context.Context, opts corestore.QuiesceOptions) (corestore.Inspection, error) {
			inspection, err := fakeInspectSchema(ctx, corestore.InspectOptions{Path: opts.Path, MinimumHead: &opts.ExpectedHead})
			if err != nil {
				return corestore.Inspection{}, err
			}
			if inspection.SchemaVersion != opts.ExpectedSchemaVersion || inspection.Head != opts.ExpectedHead {
				return corestore.Inspection{}, fmt.Errorf("fake quiesce identity mismatch")
			}
			return inspection, nil
		},
		temporaryBytes: func(context.Context, string) (uint64, error) { return 0, nil },
		disk:           coreSchemaUpgradeDiskOf,
	}
}

func fakeRecomputeSchemaUpgradeMaintenance(
	ctx context.Context,
	opts corestore.RecomputeUpgradeMaintenanceOptions,
) (corestore.UpgradeMaintenanceResult, error) {
	source, err := fakeInspectSchema(ctx, corestore.InspectOptions{
		Path: opts.SourcePath, MinimumHead: &opts.ExpectedHead, TargetVersion: opts.TargetVersion,
	})
	if err != nil {
		return corestore.UpgradeMaintenanceResult{}, err
	}
	if source.SchemaVersion != opts.ExpectedSchemaVersion || source.Head != opts.ExpectedHead {
		return corestore.UpgradeMaintenanceResult{}, fmt.Errorf("fake maintenance-proof source mismatch")
	}
	if opts.TargetVersion != contractCachePruneMigrationVersion {
		return corestore.UpgradeMaintenanceResult{}, nil
	}
	file, err := readFakeSchemaFileE(opts.SourcePath)
	if err != nil {
		return corestore.UpgradeMaintenanceResult{}, err
	}
	return corestore.UpgradeMaintenanceResult{
		Discards: []corestore.ObservationDiscardSummary{{
			MigrationVersion: contractCachePruneMigrationVersion, MigrationName: contractCachePruneMigrationName,
			Selector: contractCachePruneSelector, RemovedRows: file.MaintenanceRows, PayloadBytes: file.MaintenanceRows * 100,
			OrderedDigestSHA256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		}},
		Compacted:                      true,
		SourceBackupRetirementRequired: file.MaintenanceRows > 0,
	}, nil
}

func fakeInspectSchema(_ context.Context, opts corestore.InspectOptions) (corestore.Inspection, error) {
	info, err := os.Lstat(opts.Path)
	if err != nil {
		return corestore.Inspection{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return corestore.Inspection{}, fmt.Errorf("fake authority is not regular")
	}
	raw, err := os.ReadFile(opts.Path)
	if err != nil {
		return corestore.Inspection{}, err
	}
	var file fakeSchemaFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return corestore.Inspection{}, err
	}
	targetVersion := file.TargetVersion
	if targetVersion == 0 {
		targetVersion = contractCachePruneMigrationVersion
	}
	if opts.TargetVersion != 0 {
		if opts.TargetVersion > targetVersion {
			return corestore.Inspection{}, fmt.Errorf("unsupported fake target version %d", opts.TargetVersion)
		}
		targetVersion = opts.TargetVersion
	}
	if file.Version < 1 || file.Version > targetVersion {
		return corestore.Inspection{}, fmt.Errorf("unsupported fake schema version %d", file.Version)
	}
	if opts.MinimumHead != nil {
		minimum := *opts.MinimumHead
		if file.Head.AuthorityEpoch != minimum.AuthorityEpoch || file.Head.HeadGeneration < minimum.HeadGeneration || file.Head.LastEventSeq < minimum.LastEventSeq || file.Head.SignerGeneration < minimum.SignerGeneration {
			return corestore.Inspection{}, corestore.ErrRollback
		}
	}
	status := corestore.InspectionUpgradeRequired
	if file.Version == targetVersion {
		status = corestore.InspectionCurrent
	}
	var transition corestore.UpgradeHeadTransition
	if status == corestore.InspectionUpgradeRequired {
		transition = corestore.UpgradeHeadTransitionAdvanceOnce
		if file.Version == 3 && targetVersion == 4 {
			transition = corestore.UpgradeHeadTransitionPreserve
		}
	}
	return corestore.Inspection{
		Path: opts.Path, SchemaVersion: file.Version, TargetVersion: targetVersion,
		Status: status, Head: file.Head,
		Integrity:      corestore.IntegrityReport{QuickCheckResults: []string{"ok"}},
		HeadTransition: transition,
	}, nil
}

func fakePrepareSchemaUpgrade(ctx context.Context, opts corestore.UpgradeOptions) (corestore.UpgradeResult, error) {
	source, err := fakeInspectSchema(ctx, corestore.InspectOptions{
		Path: opts.SourcePath, MinimumHead: opts.MinimumHead, TargetVersion: opts.TargetVersion,
	})
	if err != nil {
		return corestore.UpgradeResult{}, err
	}
	if source.Status != corestore.InspectionUpgradeRequired {
		return corestore.UpgradeResult{}, fmt.Errorf("fake source is already current")
	}
	if opts.ResetUnboundArtifacts {
		for _, path := range []string{opts.CandidatePath, opts.BackupPath} {
			if info, err := os.Lstat(path); err == nil {
				if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
					return corestore.UpgradeResult{}, fmt.Errorf("fake unbound artifact is invalid")
				}
				if err := os.Remove(path); err != nil {
					return corestore.UpgradeResult{}, err
				}
			} else if !errors.Is(err, fs.ErrNotExist) {
				return corestore.UpgradeResult{}, err
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(opts.BackupPath), 0o700); err != nil {
		return corestore.UpgradeResult{}, err
	}
	if _, err := os.Lstat(opts.BackupPath); errors.Is(err, fs.ErrNotExist) {
		file, readErr := readFakeSchemaFileE(opts.SourcePath)
		if readErr != nil {
			return corestore.UpgradeResult{}, readErr
		}
		if err := writeFakeSchemaFileE(opts.BackupPath, file); err != nil {
			return corestore.UpgradeResult{}, err
		}
	} else if err != nil {
		return corestore.UpgradeResult{}, err
	}
	backupInspection, err := fakeInspectSchema(ctx, corestore.InspectOptions{
		Path: opts.BackupPath, MinimumHead: &source.Head, TargetVersion: opts.TargetVersion,
	})
	if err != nil || backupInspection.SchemaVersion != source.SchemaVersion || backupInspection.Head != source.Head {
		return corestore.UpgradeResult{}, fmt.Errorf("fake backup mismatch: %w", err)
	}
	if info, err := os.Lstat(opts.CandidatePath); err == nil {
		if !opts.ReplaceCandidate || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return corestore.UpgradeResult{}, fmt.Errorf("fake candidate cannot be replaced")
		}
		if err := os.Remove(opts.CandidatePath); err != nil {
			return corestore.UpgradeResult{}, err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return corestore.UpgradeResult{}, err
	}
	sourceFile, err := readFakeSchemaFileE(opts.SourcePath)
	if err != nil {
		return corestore.UpgradeResult{}, err
	}
	targetVersion := sourceFile.TargetVersion
	if targetVersion == 0 {
		targetVersion = contractCachePruneMigrationVersion
	}
	if opts.TargetVersion != 0 {
		targetVersion = opts.TargetVersion
	}
	transition := corestore.UpgradeHeadTransitionAdvanceOnce
	if sourceFile.Version == 3 && targetVersion == 4 {
		transition = corestore.UpgradeHeadTransitionPreserve
	} else {
		sourceFile.Head.HeadGeneration++
	}
	sourceFile.Version = targetVersion
	if err := writeFakeSchemaFileE(opts.CandidatePath, sourceFile); err != nil {
		return corestore.UpgradeResult{}, err
	}
	candidate, err := fakeInspectSchema(ctx, corestore.InspectOptions{
		Path: opts.CandidatePath, MinimumHead: &sourceFile.Head, TargetVersion: targetVersion,
	})
	if err != nil {
		return corestore.UpgradeResult{}, err
	}
	result := corestore.UpgradeResult{
		Source:         source,
		Backup:         corestore.BackupInfo{Path: opts.BackupPath, SchemaVersion: source.SchemaVersion, Head: source.Head, Integrity: source.Integrity},
		Candidate:      candidate,
		HeadTransition: transition,
	}
	if targetVersion == contractCachePruneMigrationVersion {
		result.Maintenance = corestore.UpgradeMaintenanceResult{
			Discards: []corestore.ObservationDiscardSummary{{
				MigrationVersion: contractCachePruneMigrationVersion, MigrationName: contractCachePruneMigrationName,
				Selector: contractCachePruneSelector, RemovedRows: sourceFile.MaintenanceRows, PayloadBytes: sourceFile.MaintenanceRows * 100,
				OrderedDigestSHA256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			}},
			Compacted:                      true,
			SourceBackupRetirementRequired: sourceFile.MaintenanceRows > 0,
		}
	}
	return result, nil
}

func fakePrepareSchemaTargetBackup(ctx context.Context, opts corestore.UpgradeTargetBackupOptions) (corestore.BackupInfo, error) {
	source, err := fakeInspectSchema(ctx, corestore.InspectOptions{Path: opts.SourcePath, MinimumHead: &opts.ExpectedHead})
	if err != nil {
		return corestore.BackupInfo{}, err
	}
	if source.Status != corestore.InspectionCurrent ||
		source.SchemaVersion != opts.ExpectedSchemaVersion ||
		source.Head != opts.ExpectedHead {
		return corestore.BackupInfo{}, fmt.Errorf("fake target-backup source mismatch")
	}
	if _, err := os.Lstat(opts.BackupPath); errors.Is(err, fs.ErrNotExist) {
		file, readErr := readFakeSchemaFileE(opts.SourcePath)
		if readErr != nil {
			return corestore.BackupInfo{}, readErr
		}
		if err := writeFakeSchemaFileE(opts.BackupPath, file); err != nil {
			return corestore.BackupInfo{}, err
		}
	} else if err != nil {
		return corestore.BackupInfo{}, err
	}
	backup, err := fakeInspectSchema(ctx, corestore.InspectOptions{Path: opts.BackupPath, MinimumHead: &opts.ExpectedHead})
	if err != nil {
		return corestore.BackupInfo{}, err
	}
	if backup.Status != corestore.InspectionCurrent ||
		backup.SchemaVersion != opts.ExpectedSchemaVersion ||
		backup.Head != opts.ExpectedHead {
		return corestore.BackupInfo{}, fmt.Errorf("fake target backup mismatch")
	}
	return corestore.BackupInfo{Path: opts.BackupPath, SchemaVersion: backup.SchemaVersion, Head: backup.Head, Integrity: backup.Integrity}, nil
}

func writeFakeSchemaFile(t *testing.T, path string, file fakeSchemaFile) {
	t.Helper()
	if err := writeFakeSchemaFileE(path, file); err != nil {
		t.Fatal(err)
	}
}

func writeFakeSchemaFileE(path string, file fakeSchemaFile) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(file)
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o600)
}

func readFakeSchemaFile(t *testing.T, path string) fakeSchemaFile {
	t.Helper()
	file, err := readFakeSchemaFileE(path)
	if err != nil {
		t.Fatal(err)
	}
	return file
}

func readFakeSchemaFileE(path string) (fakeSchemaFile, error) {
	var file fakeSchemaFile
	raw, err := os.ReadFile(path)
	if err != nil {
		return file, err
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return file, err
	}
	return file, nil
}
