// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// maintenanceReceipt is what the gate reads of the receipt an upgrade leaves
// when it removed rows. The daemon writes more and checks it more closely; the
// gate reads it without the daemon's own reader, so that a change there cannot
// pass unseen.
type maintenanceReceipt struct {
	UpgradeID string `json:"upgrade_id"`
	Source    struct {
		SchemaVersion int `json:"schema_version"`
	} `json:"source"`
	Target struct {
		SchemaVersion int    `json:"schema_version"`
		SHA256        string `json:"sha256"`
		Bytes         int64  `json:"bytes"`
	} `json:"target"`
}

// upgradeEvidence is what an upgrade left, in a few words, and the path of the
// old store's backup when there is one.
type upgradeEvidence struct {
	left   string
	backup string
}

// verifyUpgradeEvidence checks what an upgrade of the store at dbPath left in
// backups/. A receipt means the upgrade
// removed rows: then the old-schema backup is gone, and the receipt's checked
// copy of the upgraded store stands in for it. No receipt means it removed
// none: then the old-schema backup must be there, and no such copy. Any other
// mix is half an upgrade and fails.
func verifyUpgradeEvidence(dbPath string, prevSchema, candSchema int) (upgradeEvidence, error) {
	prefix := fmt.Sprintf("%s-schema-v%d-to-v%d-", filepath.Base(dbPath), prevSchema, candSchema)
	dir := filepath.Join(filepath.Dir(dbPath), "backups")
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return upgradeEvidence{}, fmt.Errorf("read the upgrade's backups: %w", err)
	}
	const receiptEnd, copyEnd, backupEnd = ".maintenance.json", ".target.db", ".db"
	found := map[string][]string{}
	for _, entry := range entries {
		id, ok := strings.CutPrefix(entry.Name(), prefix)
		if !ok {
			continue
		}
		for _, end := range []string{receiptEnd, copyEnd, backupEnd} {
			if id, ok := strings.CutSuffix(id, end); ok {
				found[end] = append(found[end], id)
				break
			}
		}
	}
	receipts, copies, backups := found[receiptEnd], found[copyEnd], found[backupEnd]
	path := func(id, end string) string { return filepath.Join(dir, prefix+id+end) }

	if len(receipts) == 0 {
		if len(copies) != 0 {
			return upgradeEvidence{}, fmt.Errorf("the upgrade left a copy of the upgraded store %s%s without a receipt for the rows it removed", copies[0], copyEnd)
		}
		if len(backups) != 1 {
			return upgradeEvidence{}, fmt.Errorf("the upgrade left no receipt for removed rows, so one backup %s*%s of the old store must be there, or users would have no way back; found %d", prefix, backupEnd, len(backups))
		}
		backup := path(backups[0], backupEnd)
		if err := requireSchema(backup, prevSchema); err != nil {
			return upgradeEvidence{}, fmt.Errorf("the pre-upgrade backup: %w", err)
		}
		return upgradeEvidence{left: "the pre-upgrade backup", backup: backup}, nil
	}

	if len(receipts) != 1 {
		return upgradeEvidence{}, fmt.Errorf("one upgrade left %d receipts", len(receipts))
	}
	id := receipts[0]
	raw, err := os.ReadFile(path(id, receiptEnd))
	if err != nil {
		return upgradeEvidence{}, fmt.Errorf("read the upgrade's receipt: %w", err)
	}
	var receipt maintenanceReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return upgradeEvidence{}, fmt.Errorf("read the upgrade's receipt: %w", err)
	}
	if receipt.UpgradeID != id || receipt.Source.SchemaVersion != prevSchema || receipt.Target.SchemaVersion != candSchema {
		return upgradeEvidence{}, fmt.Errorf("the receipt of upgrade %s from schema v%d to v%d names upgrade %s from v%d to v%d",
			id, prevSchema, candSchema, receipt.UpgradeID, receipt.Source.SchemaVersion, receipt.Target.SchemaVersion)
	}
	if len(backups) != 0 {
		return upgradeEvidence{}, fmt.Errorf("the receipt says rows were removed, but the old store's backup %s%s is still there: the upgrade did not finish", backups[0], backupEnd)
	}
	if len(copies) != 1 || copies[0] != id {
		return upgradeEvidence{}, fmt.Errorf("the receipt says rows were removed, but its copy of the upgraded store %s%s is not there alone (found %q)", id, copyEnd, copies)
	}
	content, err := os.ReadFile(path(id, copyEnd))
	if err != nil {
		return upgradeEvidence{}, fmt.Errorf("read the copy of the upgraded store: %w", err)
	}
	if sum := sha256.Sum256(content); int64(len(content)) != receipt.Target.Bytes || hex.EncodeToString(sum[:]) != receipt.Target.SHA256 {
		return upgradeEvidence{}, fmt.Errorf("the copy of the upgraded store %s%s is not the one its receipt names", id, copyEnd)
	}
	if err := requireSchema(path(id, copyEnd), candSchema); err != nil {
		return upgradeEvidence{}, fmt.Errorf("the copy of the upgraded store: %w", err)
	}
	return upgradeEvidence{left: "a checked copy of the upgraded store and the receipt for the rows it removed"}, nil
}

// restoreBackup puts the backup in the stopped store's place and records the
// backup's own head beside it. The backup stays where it is.
func restoreBackup(backup, dbPath string) error {
	db, err := sql.Open("sqlite", "file:"+backup+"?mode=ro&immutable=1")
	if err != nil {
		return fmt.Errorf("open %s: %w", backup, err)
	}
	defer db.Close()
	// The names are those of the daemon's own file, spelled out here because the
	// previous build reads it, whatever the candidate has made of it since.
	var head struct {
		AuthorityEpoch   string
		HeadGeneration   int64
		LastEventSeq     int64
		SignerGeneration int64
	}
	if err := db.QueryRow(`SELECT authority_epoch, head_generation, last_event_seq, signer_generation FROM store_meta WHERE singleton=1`).Scan(
		&head.AuthorityEpoch, &head.HeadGeneration, &head.LastEventSeq, &head.SignerGeneration); err != nil {
		return fmt.Errorf("read the head of %s, so users would have no way back: %w", backup, err)
	}
	record, err := json.Marshal(map[string]any{"version": 1, "head": head})
	if err != nil {
		return err
	}
	content, err := os.ReadFile(backup)
	if err != nil {
		return err
	}
	for _, sidecar := range []string{"-wal", "-shm"} {
		if err := os.Remove(dbPath + sidecar); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if err := os.WriteFile(dbPath, content, 0o600); err != nil {
		return err
	}
	return os.WriteFile(dbPath+".head", record, 0o600)
}

func requireSchema(path string, want int) error {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer db.Close()
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if version != want {
		return fmt.Errorf("%s is at schema v%d, want v%d", path, version, want)
	}
	return nil
}
