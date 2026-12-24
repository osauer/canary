// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Beside each policy file Canary keeps
// the newest five backups it wrote plus every backup younger than thirty
// days, and removes the rest once a daemon start has succeeded. A backup is
// recognised by the label and UTC stamp Canary's writers put in its name;
// copies the owner made by hand are never touched, stamped or not.
const (
	policyBackupKeep   = 5
	policyBackupMaxAge = 30 * 24 * time.Hour
)

// policyBackupName matches what follows `<file>.bak-` in a name Canary's
// own backup writers produce: `<label>-<YYYYMMDDTHHMMSSZ>`, with `-<n>` after
// the stamp when a second save landed in the same second
// (writeCashPolicyBackup). The label is one Canary writes: the rulebook
// reset's `reset`, Desk's `desk`, or the release that migrated the file
// (sanitizeReleaseLabel of a release or `git describe` version, a Go
// pseudo-version, a commit id, `dev`, or its fallbacks). A stamp alone is not enough: hand-made snapshots such as
// `.bak-before-<commit>-<stamp>` end in the same stamp and are the owner's.
var policyBackupName = regexp.MustCompile(`^(?:reset|desk|canary|thisrelease|dev|devel|` +
	`v\d+\.\d+\.\d+(?:-rc\.?\d+|-0\.\d{14}-[0-9a-f]{12})?(?:-\d+-g[0-9a-f]{7,40})?(?:-dirty)?|` +
	`[0-9a-f]{7,40}(?:-dirty)?)-(\d{8}T\d{6}Z)(?:-\d+)?$`)

type policyBackup struct {
	path  string
	stamp time.Time
	size  int64
}

// listPolicyBackups returns the Canary-stamped backups beside the policy file
// at path, newest first. A file whose name does not end in a Canary stamp is
// not a backup Canary owns, whatever else it is called.
func listPolicyBackups(path string) ([]policyBackup, error) {
	dir, prefix := filepath.Dir(path), filepath.Base(path)+".bak-"
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var backups []policyBackup
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !entry.Type().IsRegular() {
			continue
		}
		m := policyBackupName.FindStringSubmatch(strings.TrimPrefix(name, prefix))
		if m == nil {
			continue
		}
		stamp, err := time.Parse("20060102T150405Z", m[1])
		if err != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		backups = append(backups, policyBackup{path: filepath.Join(dir, name), stamp: stamp, size: info.Size()})
	}
	slices.SortFunc(backups, func(a, b policyBackup) int { return b.stamp.Compare(a.stamp) })
	return backups, nil
}

// prunePolicyBackups removes the backups beside path that fall outside the
// retention rule and reports how many went and their size. The newest
// policyBackupKeep always stay, as does anything younger than
// policyBackupMaxAge, so a backup written at this start is never a candidate.
func prunePolicyBackups(path string, now time.Time) (removed int, bytes int64, err error) {
	backups, err := listPolicyBackups(path)
	if err != nil {
		return 0, 0, err
	}
	var errs []error
	for i, b := range backups {
		if i < policyBackupKeep || now.Sub(b.stamp) <= policyBackupMaxAge {
			continue
		}
		if rmErr := os.Remove(b.path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			errs = append(errs, rmErr)
			continue
		}
		removed++
		bytes += b.size
	}
	return removed, bytes, errors.Join(errs...)
}
