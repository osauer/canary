// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package coreupgrade

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	coreSchemaUpgradeManifestVersion       = 2
	coreSchemaUpgradeLegacyManifestVersion = 1
	coreSchemaUpgradePreparing             = "preparing"
	coreSchemaUpgradeReady                 = "candidate_ready"

	coreSchemaPhaseIntent     = "intent_durable"
	coreSchemaPhaseCandidate  = "candidate_ready"
	coreSchemaPhaseWatermark  = "watermark_armed"
	coreSchemaPhaseQuiesced   = "source_quiesced"
	coreSchemaPhaseRenamed    = "candidate_renamed"
	coreSchemaPhaseSynced     = "publication_synced"
	coreSchemaPhaseVerified   = "publication_verified"
	coreSchemaPhaseTarget     = "target_backup_ready"
	coreSchemaPhaseReceipt    = "maintenance_receipt_durable"
	coreSchemaPhaseRetired    = "source_backup_retired"
	coreSchemaPhaseRetireSync = "source_backup_retirement_synced"
)

// coreSchemaUpgradeManifest is transient crash-recovery coordination. It
// contains no business state and is removed only after the upgraded authority
// has been reopened and fully validated. Artifact paths are derived from the
// validated ID and versions rather than trusted from JSON.
type coreSchemaUpgradeManifest struct {
	Version            int                             `json:"version"`
	UpgradeID          string                          `json:"upgrade_id"`
	Status             string                          `json:"status"`
	CreatedAt          time.Time                       `json:"created_at"`
	SourceVersion      int                             `json:"source_version"`
	TargetVersion      int                             `json:"target_version"`
	SourceHead         corestore.AuthorityHead         `json:"source_head"`
	CandidateHead      *corestore.AuthorityHead        `json:"candidate_head,omitempty"`
	HeadTransition     corestore.UpgradeHeadTransition `json:"head_transition,omitempty"`
	BackupSHA256       string                          `json:"backup_sha256,omitempty"`
	BackupBytes        int64                           `json:"backup_bytes,omitempty"`
	CandidateSHA256    string                          `json:"candidate_sha256,omitempty"`
	CandidateBytes     int64                           `json:"candidate_bytes,omitempty"`
	TargetBackupSHA256 string                          `json:"target_backup_sha256,omitempty"`
	TargetBackupBytes  int64                           `json:"target_backup_bytes,omitempty"`
	Maintenance        *coreSchemaUpgradeMaintenance   `json:"maintenance,omitempty"`
}

type coreSchemaUpgradeArtifacts struct {
	source       string
	backup       string
	candidate    string
	targetBackup string
	receipt      string
}

type coreSchemaUpgradeOps struct {
	inspect        func(context.Context, corestore.InspectOptions) (corestore.Inspection, error)
	prepare        func(context.Context, corestore.UpgradeOptions) (corestore.UpgradeResult, error)
	recompute      func(context.Context, corestore.RecomputeUpgradeMaintenanceOptions) (corestore.UpgradeMaintenanceResult, error)
	targetBackup   func(context.Context, corestore.UpgradeTargetBackupOptions) (corestore.BackupInfo, error)
	quiesce        func(context.Context, corestore.QuiesceOptions) (corestore.Inspection, error)
	temporaryBytes func(context.Context, string) (uint64, error)
	disk           func(string) (coreSchemaUpgradeDisk, error)
	after          func(string) error
}

func productionCoreSchemaUpgradeOps() coreSchemaUpgradeOps {
	return coreSchemaUpgradeOps{
		inspect:        corestore.Inspect,
		prepare:        corestore.PrepareUpgrade,
		recompute:      corestore.RecomputeUpgradeMaintenance,
		targetBackup:   corestore.PrepareUpgradeTargetBackup,
		quiesce:        corestore.QuiesceForReplacement,
		temporaryBytes: corestore.UpgradeTemporaryBytes,
		disk:           coreSchemaUpgradeDiskOf,
	}
}

func (o coreSchemaUpgradeOps) validate() error {
	if o.inspect == nil || o.prepare == nil || o.recompute == nil || o.targetBackup == nil || o.quiesce == nil || o.temporaryBytes == nil || o.disk == nil {
		return fmt.Errorf("schema upgrade operations are incomplete")
	}
	return nil
}

func (o coreSchemaUpgradeOps) reached(phase string) error {
	if o.after == nil {
		return nil
	}
	if err := o.after(phase); err != nil {
		return fmt.Errorf("schema upgrade stopped after %s: %w", phase, err)
	}
	return nil
}

// ManifestPath returns the durable schema-upgrade manifest path for databasePath.
func ManifestPath(databasePath string) string {
	return databasePath + ".upgrade.json"
}

// Pending reports whether an interrupted schema upgrade manifest exists for databasePath.
func Pending(databasePath string) (bool, error) {
	path := ManifestPath(databasePath)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect schema upgrade manifest: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return false, fmt.Errorf("schema upgrade manifest must be a private regular file")
	}
	return true, nil
}

// EnsureCurrent upgrades databasePath to the current corestore schema if required,
// resuming any interrupted durable upgrade boundary.
func EnsureCurrent(ctx context.Context, databasePath string, minimum *corestore.AuthorityHead, now time.Time) (*corestore.AuthorityHead, error) {
	return ensureCoreStoreSchemaCurrentWithOps(ctx, databasePath, minimum, now, productionCoreSchemaUpgradeOps())
}

// ensureCoreStoreSchemaCurrentWithOps upgrades the authority at databasePath,
// or resumes the upgrade its manifest records. Each step ends at a durable
// boundary, so a crash after any of them resumes from the manifest: intent,
// candidate, watermark, quiesced source, rename, directory sync, verification.
func ensureCoreStoreSchemaCurrentWithOps(
	ctx context.Context,
	databasePath string,
	minimum *corestore.AuthorityHead,
	now time.Time,
	ops coreSchemaUpgradeOps,
) (*corestore.AuthorityHead, error) {
	if err := ops.validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(databasePath) == "" {
		return nil, fmt.Errorf("schema upgrade database path is empty")
	}
	path, err := filepath.Abs(databasePath)
	if err != nil {
		return nil, fmt.Errorf("resolve schema upgrade database path: %w", err)
	}
	if minimum == nil {
		return nil, fmt.Errorf("schema upgrade requires the existing anti-rollback watermark")
	}

	run := &coreSchemaUpgradeRun{path: path, minimum: minimum, ops: ops}
	manifest, exists, err := loadCoreSchemaUpgradeManifest(path)
	if err != nil {
		return nil, err
	}
	run.manifest = manifest
	if !exists {
		if current, err := run.recordIntent(ctx, now); err != nil || current != nil {
			return current, err
		}
	}

	run.artifacts, err = coreSchemaUpgradeArtifactPaths(path, run.manifest)
	if err != nil {
		return nil, err
	}
	live, err := ops.inspect(ctx, corestore.InspectOptions{Path: path})
	if err != nil {
		return nil, fmt.Errorf("inspect live authority while resuming schema upgrade: %w", err)
	}
	continueToCurrent := live.TargetVersion > run.manifest.TargetVersion

	if run.manifest.CandidateHead != nil && live.SchemaVersion == run.manifest.TargetVersion && live.Head == *run.manifest.CandidateHead {
		published, err := inspectCoreSchemaUpgradeAtManifestTarget(ctx, path, run.manifest, ops)
		if err != nil {
			return nil, err
		}
		return finalizePublishedCoreSchemaUpgrade(
			ctx, path, run.minimum, run.manifest, run.artifacts, published, continueToCurrent, now, ops,
		)
	}
	if live.SchemaVersion != run.manifest.SourceVersion || live.Head != run.manifest.SourceHead {
		return nil, fmt.Errorf("schema upgrade live authority does not match recorded source or candidate")
	}
	if live.TargetVersion < run.manifest.TargetVersion || live.Status != corestore.InspectionUpgradeRequired {
		return nil, fmt.Errorf("schema upgrade source is not upgradeable to its recorded target")
	}

	if run.manifest.Status == coreSchemaUpgradePreparing {
		if err := run.prepareCandidate(ctx); err != nil {
			return nil, err
		}
	}
	if run.manifest.Status != coreSchemaUpgradeReady || run.manifest.CandidateHead == nil {
		return nil, fmt.Errorf("schema upgrade manifest is not publishable")
	}
	if err := verifyCoreSchemaUpgradeArtifacts(ctx, run.manifest, run.artifacts, ops); err != nil {
		if err := run.rebuildLostCandidate(ctx, err); err != nil {
			return nil, err
		}
	}
	if err := run.armWatermark(); err != nil {
		return nil, err
	}
	published, err := run.publishCandidate(ctx)
	if err != nil {
		return nil, err
	}
	return finalizePublishedCoreSchemaUpgrade(
		ctx, path, run.minimum, run.manifest, run.artifacts, published, continueToCurrent, now, ops,
	)
}

// coreSchemaUpgradeRun is one upgrade between its durable boundaries.
type coreSchemaUpgradeRun struct {
	path string
	// minimum is the anti-rollback watermark as it is on disk.
	minimum *corestore.AuthorityHead
	// manifest is the durable upgrade record as last written or loaded, and
	// artifacts the paths derived from it.
	manifest  coreSchemaUpgradeManifest
	artifacts coreSchemaUpgradeArtifacts
	ops       coreSchemaUpgradeOps
}

// recordIntent makes the intent to upgrade durable: from here the manifest
// binds the source and target. A schema that is already current returns its
// head and writes nothing.
func (r *coreSchemaUpgradeRun) recordIntent(ctx context.Context, now time.Time) (current *corestore.AuthorityHead, err error) {
	inspection, err := r.ops.inspect(ctx, corestore.InspectOptions{Path: r.path, MinimumHead: r.minimum})
	if err != nil {
		return nil, fmt.Errorf("inspect daemon schema before upgrade: %w", err)
	}
	if inspection.Status == corestore.InspectionCurrent {
		head := inspection.Head
		return &head, nil
	}
	if inspection.Status != corestore.InspectionUpgradeRequired || inspection.SchemaVersion >= inspection.TargetVersion {
		return nil, fmt.Errorf("daemon schema inspection returned invalid upgrade state")
	}
	expectedTransition, err := corestore.ExpectedUpgradeHeadTransition(inspection.SchemaVersion, inspection.TargetVersion)
	if err != nil {
		return nil, fmt.Errorf("resolve daemon schema upgrade head transition: %w", err)
	}
	if inspection.HeadTransition != expectedTransition {
		return nil, rpc.Defect(fmt.Errorf("daemon schema inspection returned inconsistent authority-head transition"))
	}
	if err := ensureCoreSchemaUpgradeSpace(ctx, r.path, "candidate preparation", r.ops); err != nil {
		return nil, err
	}
	// Close the ordinary commit-observer crash window before binding the
	// upgrade intent. From this point the manifest requires exact equality.
	if inspection.Head != *r.minimum {
		if err := stateio.WriteAuthorityWatermark(r.path+".head", inspection.Head); err != nil {
			return nil, fmt.Errorf("synchronize pre-upgrade authority watermark: %w", err)
		}
		r.minimum = authorityHeadPointer(inspection.Head)
	}
	id, err := newCoreSchemaUpgradeID()
	if err != nil {
		return nil, err
	}
	r.manifest = coreSchemaUpgradeManifest{
		Version:        coreSchemaUpgradeManifestVersion,
		UpgradeID:      id,
		Status:         coreSchemaUpgradePreparing,
		CreatedAt:      now.UTC(),
		SourceVersion:  inspection.SchemaVersion,
		TargetVersion:  inspection.TargetVersion,
		SourceHead:     inspection.Head,
		HeadTransition: expectedTransition,
	}
	if err := writeCoreSchemaUpgradeManifest(r.path, r.manifest); err != nil {
		return nil, err
	}
	return nil, r.ops.reached(coreSchemaPhaseIntent)
}

// prepareCandidate builds the source backup and the upgraded candidate from
// the exact recorded source and binds their fingerprints into the manifest,
// which is then ready to publish.
func (r *coreSchemaUpgradeRun) prepareCandidate(ctx context.Context) error {
	if *r.minimum != r.manifest.SourceHead {
		return fmt.Errorf("preparing schema upgrade watermark does not match source head")
	}
	// The full space preflight is intentionally only before durable
	// intent. A resume may already own validated candidate/backup bytes that
	// consume that allowance; PrepareUpgrade removes all unbound artifacts,
	// rebuilds from the exact source, and reports any genuinely new ENOSPC
	// without demanding the space twice.
	result, err := r.ops.prepare(ctx, corestore.UpgradeOptions{
		SourcePath:            r.path,
		BackupPath:            r.artifacts.backup,
		CandidatePath:         r.artifacts.candidate,
		TargetVersion:         r.manifest.TargetVersion,
		MinimumHead:           authorityHeadPointer(r.manifest.SourceHead),
		ReplaceCandidate:      true,
		ResetUnboundArtifacts: true,
	})
	if err != nil {
		return fmt.Errorf(
			"prepare daemon schema upgrade: %w",
			coreSchemaUpgradeNoSpaceError(ctx, r.path, "candidate preparation", r.ops, err),
		)
	}
	if err := validatePreparedCoreSchemaUpgrade(r.manifest, r.artifacts, result); err != nil {
		return err
	}
	maintenance, err := coreSchemaUpgradeMaintenanceFromResult(result)
	if err != nil {
		return err
	}
	backupDigest, backupBytes, err := hashPrivateUpgradeArtifact(r.artifacts.backup)
	if err != nil {
		return fmt.Errorf("fingerprint schema upgrade backup: %w", err)
	}
	candidateDigest, candidateBytes, err := hashPrivateUpgradeArtifact(r.artifacts.candidate)
	if err != nil {
		return fmt.Errorf("fingerprint schema upgrade candidate: %w", err)
	}
	candidateHead := result.Candidate.Head
	r.manifest.Status = coreSchemaUpgradeReady
	r.manifest.CandidateHead = &candidateHead
	if r.manifest.Version >= coreSchemaUpgradeManifestVersion {
		r.manifest.HeadTransition = result.HeadTransition
	}
	r.manifest.BackupSHA256 = backupDigest
	r.manifest.BackupBytes = backupBytes
	r.manifest.CandidateSHA256 = candidateDigest
	r.manifest.CandidateBytes = candidateBytes
	r.manifest.Maintenance = maintenance
	if err := writeCoreSchemaUpgradeManifest(r.path, r.manifest); err != nil {
		return err
	}
	return r.ops.reached(coreSchemaPhaseCandidate)
}

// rebuildLostCandidate answers artifacts that failed verification with
// verifyErr. Before the watermark is armed, a missing unpublished candidate
// can be rebuilt from the immutable verified backup. Changed artifacts are
// never accepted or overwritten here: they return verifyErr.
func (r *coreSchemaUpgradeRun) rebuildLostCandidate(ctx context.Context, verifyErr error) error {
	if coreSchemaUpgradeHeadTransition(r.manifest) == corestore.UpgradeHeadTransitionPreserve {
		return verifyErr
	}
	candidateMissing, err := upgradeArtifactMissing(r.artifacts.candidate)
	if err != nil {
		return err
	}
	if *r.minimum != r.manifest.SourceHead || !candidateMissing {
		return verifyErr
	}
	result, err := r.ops.prepare(ctx, corestore.UpgradeOptions{
		SourcePath:       r.path,
		BackupPath:       r.artifacts.backup,
		CandidatePath:    r.artifacts.candidate,
		TargetVersion:    r.manifest.TargetVersion,
		MinimumHead:      authorityHeadPointer(r.manifest.SourceHead),
		ReplaceCandidate: true,
	})
	if err != nil {
		return fmt.Errorf(
			"rebuild unpublished schema upgrade candidate: %w",
			coreSchemaUpgradeNoSpaceError(ctx, r.path, "candidate rebuild", r.ops, err),
		)
	}
	if err := validatePreparedCoreSchemaUpgrade(r.manifest, r.artifacts, result); err != nil {
		return err
	}
	maintenance, err := coreSchemaUpgradeMaintenanceFromResult(result)
	if err != nil {
		return err
	}
	if !equalCoreSchemaUpgradeMaintenance(r.manifest.Maintenance, maintenance) || result.HeadTransition != coreSchemaUpgradeHeadTransition(r.manifest) {
		return fmt.Errorf("rebuilt schema upgrade changed immutable maintenance metadata")
	}
	candidateDigest, candidateBytes, err := hashPrivateUpgradeArtifact(r.artifacts.candidate)
	if err != nil {
		return err
	}
	r.manifest.CandidateSHA256 = candidateDigest
	r.manifest.CandidateBytes = candidateBytes
	if err := writeCoreSchemaUpgradeManifest(r.path, r.manifest); err != nil {
		return err
	}
	return verifyCoreSchemaUpgradeArtifacts(ctx, r.manifest, r.artifacts, r.ops)
}

// armWatermark moves the anti-rollback watermark to the candidate's head
// before the candidate is published, so the source can no longer pass for
// current.
func (r *coreSchemaUpgradeRun) armWatermark() error {
	candidateHead := *r.manifest.CandidateHead
	if coreSchemaUpgradeHeadTransition(r.manifest) == corestore.UpgradeHeadTransitionPreserve {
		if candidateHead != r.manifest.SourceHead || *r.minimum != r.manifest.SourceHead {
			return fmt.Errorf("head-preserving schema upgrade changed authority or watermark identity")
		}
		// No watermark bytes are written for maintenance-only publication.
		// This phase is still the durable publication-authorization boundary
		// used by crash tests and recovery sequencing.
		return r.ops.reached(coreSchemaPhaseWatermark)
	}
	switch *r.minimum {
	case r.manifest.SourceHead:
		if err := stateio.WriteAuthorityWatermark(r.path+".head", candidateHead); err != nil {
			return fmt.Errorf("arm upgraded authority watermark: %w", err)
		}
		r.minimum = authorityHeadPointer(candidateHead)
		return r.ops.reached(coreSchemaPhaseWatermark)
	case candidateHead:
		// Crash recovery after the watermark was armed.
		return nil
	default:
		return fmt.Errorf("schema upgrade watermark matches neither source nor candidate head")
	}
}

// publishCandidate quiesces the source and renames the candidate over it,
// verifying both artifacts again before each of the two, then syncs the
// directory and returns the published authority's inspection.
func (r *coreSchemaUpgradeRun) publishCandidate(ctx context.Context) (corestore.Inspection, error) {
	if err := verifyCoreSchemaUpgradeArtifacts(ctx, r.manifest, r.artifacts, r.ops); err != nil {
		return corestore.Inspection{}, fmt.Errorf("reverify armed schema upgrade artifacts: %w", err)
	}
	quiesced, err := r.ops.quiesce(ctx, corestore.QuiesceOptions{
		Path: r.path, ExpectedSchemaVersion: r.manifest.SourceVersion, ExpectedHead: r.manifest.SourceHead,
	})
	if err != nil {
		return corestore.Inspection{}, fmt.Errorf("quiesce source authority for schema publication: %w", err)
	}
	if quiesced.SchemaVersion != r.manifest.SourceVersion || quiesced.Head != r.manifest.SourceHead {
		return corestore.Inspection{}, fmt.Errorf("quiesced schema upgrade source identity changed")
	}
	if err := r.ops.reached(coreSchemaPhaseQuiesced); err != nil {
		return corestore.Inspection{}, err
	}
	if err := verifyCoreSchemaUpgradeArtifacts(ctx, r.manifest, r.artifacts, r.ops); err != nil {
		return corestore.Inspection{}, fmt.Errorf("reverify schema candidate after source checkpoint: %w", err)
	}
	if err := os.Rename(r.artifacts.candidate, r.path); err != nil {
		return corestore.Inspection{}, fmt.Errorf("publish upgraded daemon authority: %w", err)
	}
	if err := r.ops.reached(coreSchemaPhaseRenamed); err != nil {
		return corestore.Inspection{}, err
	}
	if err := stateio.SyncPrivateDirectory(filepath.Dir(r.path)); err != nil {
		return corestore.Inspection{}, fmt.Errorf("sync upgraded authority publication: %w", err)
	}
	if err := r.ops.reached(coreSchemaPhaseSynced); err != nil {
		return corestore.Inspection{}, err
	}
	published, err := inspectCoreSchemaUpgradeAtManifestTarget(ctx, r.path, r.manifest, r.ops)
	if err != nil {
		return corestore.Inspection{}, fmt.Errorf("verify published schema upgrade: %w", err)
	}
	if published.Status != corestore.InspectionCurrent || published.SchemaVersion != r.manifest.TargetVersion || published.Head != *r.manifest.CandidateHead {
		return corestore.Inspection{}, fmt.Errorf("published schema upgrade identity is invalid")
	}
	return published, nil
}

func finalizePublishedCoreSchemaUpgrade(
	ctx context.Context,
	databasePath string,
	minimum *corestore.AuthorityHead,
	manifest coreSchemaUpgradeManifest,
	artifacts coreSchemaUpgradeArtifacts,
	live corestore.Inspection,
	continueToCurrent bool,
	now time.Time,
	ops coreSchemaUpgradeOps,
) (*corestore.AuthorityHead, error) {
	if manifest.Status != coreSchemaUpgradeReady || manifest.CandidateHead == nil || *minimum != *manifest.CandidateHead {
		return nil, fmt.Errorf("published schema upgrade is not bound to its ready manifest and watermark")
	}
	if live.Status != corestore.InspectionCurrent || live.TargetVersion != manifest.TargetVersion {
		return nil, fmt.Errorf("published schema upgrade is not current")
	}
	liveDigest, liveBytes, err := hashPrivateUpgradeArtifact(databasePath)
	if err != nil {
		return nil, fmt.Errorf("verify published schema upgrade bytes: %w", err)
	}
	if liveDigest != manifest.CandidateSHA256 || liveBytes != manifest.CandidateBytes {
		return nil, fmt.Errorf("published schema upgrade fingerprint changed")
	}
	if err := stateio.SyncPrivateDirectory(filepath.Dir(databasePath)); err != nil {
		return nil, err
	}
	if err := ops.reached(coreSchemaPhaseVerified); err != nil {
		return nil, err
	}
	if manifest.Maintenance == nil {
		if err := verifyCoreSchemaUpgradeSourceBackup(ctx, manifest, artifacts, ops); err != nil {
			return nil, err
		}
	} else if err := finalizeCoreSchemaUpgradeMaintenance(ctx, databasePath, &manifest, artifacts, live, ops); err != nil {
		if corestore.IsDiskFull(err) {
			// The proof sorts the old database's answers once more and the
			// checked copy is another file, both after the new one is in place.
			return nil, fmt.Errorf("the disk filled up after the upgraded database was put in place; free some space and start the daemon again, which finishes the upgrade: %w", err)
		}
		return nil, err
	}
	if err := removeCoreSchemaUpgradeManifest(databasePath); err != nil {
		return nil, err
	}
	head := *manifest.CandidateHead
	if continueToCurrent {
		return ensureCoreStoreSchemaCurrentWithOps(ctx, databasePath, &head, now, ops)
	}
	return &head, nil
}

func inspectCoreSchemaUpgradeAtManifestTarget(
	ctx context.Context,
	databasePath string,
	manifest coreSchemaUpgradeManifest,
	ops coreSchemaUpgradeOps,
) (corestore.Inspection, error) {
	if manifest.CandidateHead == nil {
		return corestore.Inspection{}, fmt.Errorf("schema upgrade candidate head is missing")
	}
	return ops.inspect(ctx, corestore.InspectOptions{
		Path:          databasePath,
		MinimumHead:   manifest.CandidateHead,
		TargetVersion: manifest.TargetVersion,
	})
}

func verifyCoreSchemaUpgradeArtifacts(ctx context.Context, manifest coreSchemaUpgradeManifest, artifacts coreSchemaUpgradeArtifacts, ops coreSchemaUpgradeOps) error {
	if err := verifyCoreSchemaUpgradeSourceBackup(ctx, manifest, artifacts, ops); err != nil {
		return err
	}
	candidate, err := ops.inspect(ctx, corestore.InspectOptions{
		Path: artifacts.candidate, MinimumHead: manifest.CandidateHead, TargetVersion: manifest.TargetVersion,
	})
	if err != nil {
		return fmt.Errorf("inspect schema upgrade candidate: %w", err)
	}
	if candidate.Status != corestore.InspectionCurrent || candidate.SchemaVersion != manifest.TargetVersion || candidate.Head != *manifest.CandidateHead {
		return fmt.Errorf("schema upgrade candidate identity changed")
	}
	candidateDigest, candidateBytes, err := hashPrivateUpgradeArtifact(artifacts.candidate)
	if err != nil {
		return fmt.Errorf("hash schema upgrade candidate: %w", err)
	}
	if candidateDigest != manifest.CandidateSHA256 || candidateBytes != manifest.CandidateBytes {
		return fmt.Errorf("schema upgrade candidate fingerprint changed")
	}
	return nil
}

func verifyCoreSchemaUpgradeSourceBackup(ctx context.Context, manifest coreSchemaUpgradeManifest, artifacts coreSchemaUpgradeArtifacts, ops coreSchemaUpgradeOps) error {
	backup, err := ops.inspect(ctx, corestore.InspectOptions{
		Path: artifacts.backup, MinimumHead: authorityHeadPointer(manifest.SourceHead), TargetVersion: manifest.TargetVersion,
	})
	if err != nil {
		return fmt.Errorf("inspect schema upgrade backup: %w", err)
	}
	if backup.SchemaVersion != manifest.SourceVersion || backup.Head != manifest.SourceHead {
		return fmt.Errorf("schema upgrade backup identity changed")
	}
	backupDigest, backupBytes, err := hashPrivateUpgradeArtifact(artifacts.backup)
	if err != nil {
		return fmt.Errorf("hash schema upgrade backup: %w", err)
	}
	if backupDigest != manifest.BackupSHA256 || backupBytes != manifest.BackupBytes {
		return fmt.Errorf("schema upgrade backup fingerprint changed")
	}
	return nil
}

func verifyCoreSchemaUpgradeTargetBackup(ctx context.Context, manifest coreSchemaUpgradeManifest, artifacts coreSchemaUpgradeArtifacts, ops coreSchemaUpgradeOps) error {
	target, err := ops.inspect(ctx, corestore.InspectOptions{
		Path: artifacts.targetBackup, MinimumHead: manifest.CandidateHead, TargetVersion: manifest.TargetVersion,
	})
	if err != nil {
		return fmt.Errorf("inspect schema upgrade target backup: %w", err)
	}
	if target.Status != corestore.InspectionCurrent || target.SchemaVersion != manifest.TargetVersion || target.Head != *manifest.CandidateHead {
		return fmt.Errorf("schema upgrade target backup identity changed")
	}
	digest, size, err := hashPrivateUpgradeArtifact(artifacts.targetBackup)
	if err != nil {
		return fmt.Errorf("hash schema upgrade target backup: %w", err)
	}
	if digest != manifest.TargetBackupSHA256 || size != manifest.TargetBackupBytes {
		return fmt.Errorf("schema upgrade target backup fingerprint changed")
	}
	return nil
}

func validatePreparedCoreSchemaUpgrade(manifest coreSchemaUpgradeManifest, artifacts coreSchemaUpgradeArtifacts, result corestore.UpgradeResult) error {
	if result.Source.SchemaVersion != manifest.SourceVersion || result.Source.TargetVersion != manifest.TargetVersion || result.Source.Head != manifest.SourceHead {
		return fmt.Errorf("prepared schema upgrade source identity changed")
	}
	if result.Source.Path != artifacts.source {
		return fmt.Errorf("prepared schema upgrade source path is invalid")
	}
	if result.Backup.SchemaVersion != manifest.SourceVersion || result.Backup.Head != manifest.SourceHead || result.Backup.Path != artifacts.backup {
		return fmt.Errorf("prepared schema upgrade backup identity changed")
	}
	if result.HeadTransition != corestore.UpgradeHeadTransitionAdvanceOnce && result.HeadTransition != corestore.UpgradeHeadTransitionPreserve {
		return fmt.Errorf("prepared schema upgrade has invalid authority-head transition")
	}
	if manifest.Version == coreSchemaUpgradeManifestVersion && result.HeadTransition != manifest.HeadTransition {
		return fmt.Errorf("prepared schema upgrade changed the intent-bound authority-head transition")
	}
	if manifest.Version == coreSchemaUpgradeLegacyManifestVersion {
		if result.HeadTransition != corestore.UpgradeHeadTransitionAdvanceOnce {
			return fmt.Errorf("legacy schema upgrade manifest did not advance authority head once")
		}
	}
	expectedTransition, err := corestore.ExpectedUpgradeHeadTransition(manifest.SourceVersion, manifest.TargetVersion)
	if err != nil {
		return fmt.Errorf("validate prepared schema upgrade head transition: %w", err)
	}
	if result.HeadTransition != expectedTransition {
		return fmt.Errorf("prepared schema upgrade head transition disagrees with the immutable migration plan")
	}
	want := coreSchemaUpgradeExpectedCandidateHead(manifest.SourceHead, result.HeadTransition)
	if result.Candidate.Status != corestore.InspectionCurrent || result.Candidate.SchemaVersion != manifest.TargetVersion || result.Candidate.Head != want || result.Candidate.Path != artifacts.candidate {
		return fmt.Errorf("prepared schema upgrade candidate did not preserve authority continuity")
	}
	maintenance, err := coreSchemaUpgradeMaintenanceFromResult(result)
	if err != nil {
		return err
	}
	if result.HeadTransition == corestore.UpgradeHeadTransitionPreserve {
		if maintenance == nil {
			return fmt.Errorf("prepared head-preserving upgrade lacks exact v4 maintenance authority")
		}
	}
	if maintenance != nil && !coreSchemaUpgradeMaintenanceMatchesTarget(*maintenance, manifest.SourceVersion, manifest.TargetVersion) {
		return fmt.Errorf("prepared schema maintenance has invalid target version")
	}
	if manifest.Status == coreSchemaUpgradeReady {
		if result.HeadTransition != coreSchemaUpgradeHeadTransition(manifest) || !equalCoreSchemaUpgradeMaintenance(manifest.Maintenance, maintenance) {
			return fmt.Errorf("prepared schema upgrade changed ready manifest semantics")
		}
	}
	if maintenance == nil {
		if result.TargetBackup != nil {
			return fmt.Errorf("ordinary schema upgrade unexpectedly produced a target backup")
		}
		return nil
	}
	if result.TargetBackup != nil {
		return fmt.Errorf("schema preparation created target backup before publication")
	}
	return nil
}

func coreSchemaUpgradeArtifactPaths(databasePath string, manifest coreSchemaUpgradeManifest) (coreSchemaUpgradeArtifacts, error) {
	if err := validateCoreSchemaUpgradeManifest(manifest); err != nil {
		return coreSchemaUpgradeArtifacts{}, err
	}
	parent := filepath.Dir(databasePath)
	base := filepath.Base(databasePath)
	label := fmt.Sprintf("%s-schema-v%d-to-v%d-%s", base, manifest.SourceVersion, manifest.TargetVersion, manifest.UpgradeID)
	return coreSchemaUpgradeArtifacts{
		source:       databasePath,
		backup:       filepath.Join(parent, "backups", label+".db"),
		candidate:    filepath.Join(parent, "."+label+".candidate"),
		targetBackup: filepath.Join(parent, "backups", label+".target.db"),
		receipt:      filepath.Join(parent, "backups", label+".maintenance.json"),
	}, nil
}

func loadCoreSchemaUpgradeManifest(databasePath string) (coreSchemaUpgradeManifest, bool, error) {
	var manifest coreSchemaUpgradeManifest
	path := ManifestPath(databasePath)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return manifest, false, nil
	}
	if err != nil {
		return manifest, false, fmt.Errorf("inspect schema upgrade manifest: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return manifest, false, fmt.Errorf("schema upgrade manifest must be a private regular file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return manifest, false, fmt.Errorf("read schema upgrade manifest: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return manifest, false, fmt.Errorf("decode schema upgrade manifest: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return manifest, false, fmt.Errorf("decode schema upgrade manifest: trailing content")
	}
	if err := validateCoreSchemaUpgradeManifest(manifest); err != nil {
		return manifest, false, err
	}
	return manifest, true, nil
}

func writeCoreSchemaUpgradeManifest(databasePath string, manifest coreSchemaUpgradeManifest) error {
	if err := validateCoreSchemaUpgradeManifest(manifest); err != nil {
		return err
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("encode schema upgrade manifest: %w", err)
	}
	path := ManifestPath(databasePath)
	if err := stateio.WritePrivateStateAtomic(path, append(raw, '\n')); err != nil {
		return fmt.Errorf("write schema upgrade manifest: %w", err)
	}
	if err := stateio.SyncPrivateFile(path); err != nil {
		return fmt.Errorf("sync schema upgrade manifest: %w", err)
	}
	if err := stateio.SyncPrivateDirectory(filepath.Dir(path)); err != nil {
		return fmt.Errorf("sync schema upgrade manifest directory: %w", err)
	}
	return nil
}

func removeCoreSchemaUpgradeManifest(databasePath string) error {
	path := ManifestPath(databasePath)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("refuse to remove invalid schema upgrade manifest")
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove completed schema upgrade manifest: %w", err)
	}
	return stateio.SyncPrivateDirectory(filepath.Dir(path))
}

func validateCoreSchemaUpgradeManifest(manifest coreSchemaUpgradeManifest) error {
	if (manifest.Version != coreSchemaUpgradeLegacyManifestVersion && manifest.Version != coreSchemaUpgradeManifestVersion) ||
		!validCoreSchemaUpgradeID(manifest.UpgradeID) ||
		manifest.CreatedAt.IsZero() {
		return fmt.Errorf("schema upgrade manifest identity is invalid")
	}
	if manifest.SourceVersion < 1 || manifest.TargetVersion <= manifest.SourceVersion || !validAuthorityHead(manifest.SourceHead) {
		return fmt.Errorf("schema upgrade manifest source is invalid")
	}
	transition := coreSchemaUpgradeHeadTransition(manifest)
	if transition != corestore.UpgradeHeadTransitionAdvanceOnce && transition != corestore.UpgradeHeadTransitionPreserve {
		return fmt.Errorf("schema upgrade manifest authority-head transition is invalid")
	}
	if manifest.Version == coreSchemaUpgradeLegacyManifestVersion {
		if manifest.HeadTransition != "" || manifest.Maintenance != nil ||
			manifest.TargetBackupSHA256 != "" || manifest.TargetBackupBytes != 0 {
			return fmt.Errorf("legacy schema upgrade manifest contains unsupported maintenance metadata")
		}
		expectedTransition, err := corestore.ExpectedUpgradeHeadTransition(manifest.SourceVersion, manifest.TargetVersion)
		if err != nil {
			return fmt.Errorf("validate legacy schema upgrade manifest head transition: %w", err)
		}
		if expectedTransition != corestore.UpgradeHeadTransitionAdvanceOnce {
			return fmt.Errorf("legacy schema upgrade manifest does not describe an advance-once plan")
		}
	} else if manifest.HeadTransition == "" {
		return fmt.Errorf("schema upgrade manifest does not bind its authority-head transition")
	} else {
		expectedTransition, err := corestore.ExpectedUpgradeHeadTransition(manifest.SourceVersion, manifest.TargetVersion)
		if err != nil {
			return fmt.Errorf("validate schema upgrade manifest head transition: %w", err)
		}
		if transition != expectedTransition {
			return fmt.Errorf("schema upgrade manifest head transition disagrees with the immutable migration plan")
		}
	}
	switch manifest.Status {
	case coreSchemaUpgradePreparing:
		if manifest.CandidateHead != nil ||
			manifest.BackupSHA256 != "" || manifest.BackupBytes != 0 ||
			manifest.CandidateSHA256 != "" || manifest.CandidateBytes != 0 ||
			manifest.TargetBackupSHA256 != "" || manifest.TargetBackupBytes != 0 ||
			manifest.Maintenance != nil {
			return fmt.Errorf("preparing schema upgrade manifest contains ready artifacts")
		}
	case coreSchemaUpgradeReady:
		if manifest.CandidateHead == nil || !validAuthorityHead(*manifest.CandidateHead) || !validSHA256Hex(manifest.BackupSHA256) || manifest.BackupBytes <= 0 || !validSHA256Hex(manifest.CandidateSHA256) || manifest.CandidateBytes <= 0 {
			return fmt.Errorf("ready schema upgrade manifest is incomplete")
		}
		want := coreSchemaUpgradeExpectedCandidateHead(manifest.SourceHead, transition)
		if *manifest.CandidateHead != want {
			return fmt.Errorf("schema upgrade manifest candidate head breaks authority continuity")
		}
		if manifest.Maintenance != nil {
			if err := validateCoreSchemaUpgradeMaintenance(*manifest.Maintenance); err != nil {
				return err
			}
		}
		if transition == corestore.UpgradeHeadTransitionPreserve {
			if manifest.Version != coreSchemaUpgradeManifestVersion ||
				manifest.Maintenance == nil {
				return fmt.Errorf("head-preserving schema upgrade lacks exact v4 maintenance authority")
			}
		}
		if manifest.Maintenance != nil && !coreSchemaUpgradeMaintenanceMatchesTarget(*manifest.Maintenance, manifest.SourceVersion, manifest.TargetVersion) {
			return fmt.Errorf("schema maintenance manifest has invalid target version")
		}
		hasTargetFingerprint := manifest.TargetBackupSHA256 != "" || manifest.TargetBackupBytes != 0
		if coreSchemaUpgradeRetiresSourceBackup(manifest) {
			if hasTargetFingerprint &&
				(!validSHA256Hex(manifest.TargetBackupSHA256) || manifest.TargetBackupBytes <= 0) {
				return fmt.Errorf("schema upgrade target-backup fingerprint is incomplete")
			}
		} else if hasTargetFingerprint {
			return fmt.Errorf("schema upgrade without retirement contains target-backup metadata")
		}
	default:
		return fmt.Errorf("schema upgrade manifest status %q is invalid", manifest.Status)
	}
	return nil
}

func hashPrivateUpgradeArtifact(path string) (string, int64, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", 0, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return "", 0, fmt.Errorf("upgrade artifact must be a private regular file")
	}
	return stateio.HashRegularFile(path, info)
}

func upgradeArtifactMissing(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect upgrade artifact: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false, fmt.Errorf("upgrade artifact must be a regular file")
	}
	return false, nil
}

func newCoreSchemaUpgradeID() (string, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate schema upgrade id: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

func validCoreSchemaUpgradeID(value string) bool {
	if len(value) != 24 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func validSHA256Hex(value string) bool {
	if len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func validAuthorityHead(head corestore.AuthorityHead) bool {
	return strings.TrimSpace(head.AuthorityEpoch) != "" && head.HeadGeneration >= 0 && head.LastEventSeq >= 0 && head.SignerGeneration >= 1
}

func authorityHeadPointer(head corestore.AuthorityHead) *corestore.AuthorityHead {
	copy := head
	return &copy
}
