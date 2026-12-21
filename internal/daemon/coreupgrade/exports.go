// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package coreupgrade

import (
	"context"
	"io/fs"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/daemon/stateio"
)

func ensurePrivateStateDir(path string) error {
	return stateio.EnsurePrivateStateDir(path)
}

func writePrivateStateAtomic(path string, data []byte) error {
	return stateio.WritePrivateStateAtomic(path, data)
}

func hashRegularFile(path string, expected fs.FileInfo) (string, int64, error) {
	return stateio.HashRegularFile(path, expected)
}

func syncPrivateFile(path string) error {
	return stateio.SyncPrivateFile(path)
}

func syncPrivateDirectory(path string) error {
	return stateio.SyncPrivateDirectory(path)
}

func loadAuthorityWatermark(path string) (*corestore.AuthorityHead, error) {
	return stateio.LoadAuthorityWatermark(path)
}

func writeAuthorityWatermark(path string, head corestore.AuthorityHead) error {
	return stateio.WriteAuthorityWatermark(path, head)
}

// ManifestPath returns the durable schema-upgrade manifest path for databasePath.
func ManifestPath(databasePath string) string {
	return coreSchemaUpgradeManifestPath(databasePath)
}

// Pending reports whether an interrupted schema upgrade manifest exists for databasePath.
func Pending(databasePath string) (bool, error) {
	return coreSchemaUpgradePending(databasePath)
}

// SourceFootprint returns the on-disk byte footprint of the source authority database.
func SourceFootprint(path string) (uint64, error) {
	return coreSchemaUpgradeSourceFootprint(path)
}

// FormatStorageBytes formats a byte count for operator-facing storage diagnostics.
func FormatStorageBytes(value uint64) string {
	return formatStorageBytes(value)
}

// EnsureCurrent upgrades databasePath to the current corestore schema if required,
// resuming any interrupted durable upgrade boundary.
func EnsureCurrent(ctx context.Context, databasePath string, minimum *corestore.AuthorityHead, now time.Time) (*corestore.AuthorityHead, error) {
	return ensureCoreStoreSchemaCurrent(ctx, databasePath, minimum, now)
}
