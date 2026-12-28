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

// verifyUpgradeEvidence checks what an upgrade of the store at dbPath left in
// backups/ and says in a few words what that is. A receipt means the upgrade
// removed rows: then the old-schema backup is gone, and the receipt's checked
// copy of the upgraded store stands in for it. No receipt means it removed
// none: then the old-schema backup must be there, and no such copy. Any other
// mix is half an upgrade and fails.
func verifyUpgradeEvidence(dbPath string, prevSchema, candSchema int) (string, error) {
	prefix := fmt.Sprintf("%s-schema-v%d-to-v%d-", filepath.Base(dbPath), prevSchema, candSchema)
	dir := filepath.Join(filepath.Dir(dbPath), "backups")
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("read the upgrade's backups: %w", err)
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
			return "", fmt.Errorf("the upgrade left a copy of the upgraded store %s%s without a receipt for the rows it removed", copies[0], copyEnd)
		}
		if len(backups) != 1 {
			return "", fmt.Errorf("the upgrade left no receipt for removed rows, so one backup %s*%s of the old store must be there; found %d", prefix, backupEnd, len(backups))
		}
		backup := path(backups[0], backupEnd)
		if err := requireSchema(backup, prevSchema); err != nil {
			return "", fmt.Errorf("the pre-upgrade backup: %w", err)
		}
		return "the pre-upgrade backup", nil
	}

	if len(receipts) != 1 {
		return "", fmt.Errorf("one upgrade left %d receipts", len(receipts))
	}
	id := receipts[0]
	raw, err := os.ReadFile(path(id, receiptEnd))
	if err != nil {
		return "", fmt.Errorf("read the upgrade's receipt: %w", err)
	}
	var receipt maintenanceReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return "", fmt.Errorf("read the upgrade's receipt: %w", err)
	}
	if receipt.UpgradeID != id || receipt.Source.SchemaVersion != prevSchema || receipt.Target.SchemaVersion != candSchema {
		return "", fmt.Errorf("the receipt of upgrade %s from schema v%d to v%d names upgrade %s from v%d to v%d",
			id, prevSchema, candSchema, receipt.UpgradeID, receipt.Source.SchemaVersion, receipt.Target.SchemaVersion)
	}
	if len(backups) != 0 {
		return "", fmt.Errorf("the receipt says rows were removed, but the old store's backup %s%s is still there: the upgrade did not finish", backups[0], backupEnd)
	}
	if len(copies) != 1 || copies[0] != id {
		return "", fmt.Errorf("the receipt says rows were removed, but its copy of the upgraded store %s%s is not there alone (found %q)", id, copyEnd, copies)
	}
	content, err := os.ReadFile(path(id, copyEnd))
	if err != nil {
		return "", fmt.Errorf("read the copy of the upgraded store: %w", err)
	}
	if sum := sha256.Sum256(content); int64(len(content)) != receipt.Target.Bytes || hex.EncodeToString(sum[:]) != receipt.Target.SHA256 {
		return "", fmt.Errorf("the copy of the upgraded store %s%s is not the one its receipt names", id, copyEnd)
	}
	if err := requireSchema(path(id, copyEnd), candSchema); err != nil {
		return "", fmt.Errorf("the copy of the upgraded store: %w", err)
	}
	return "a checked copy of the upgraded store and the receipt for the rows it removed", nil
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
