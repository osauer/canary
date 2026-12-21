// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/daemon/coreupgrade"
)

func coreSchemaUpgradeManifestPath(databasePath string) string {
	return coreupgrade.ManifestPath(databasePath)
}

func coreSchemaUpgradePending(databasePath string) (bool, error) {
	return coreupgrade.Pending(databasePath)
}

func coreSchemaUpgradeSourceFootprint(path string) (uint64, error) {
	return coreupgrade.SourceFootprint(path)
}

func formatStorageBytes(value uint64) string {
	return coreupgrade.FormatStorageBytes(value)
}

func ensureCoreStoreSchemaCurrent(ctx context.Context, databasePath string, minimum *corestore.AuthorityHead, now time.Time) (*corestore.AuthorityHead, error) {
	return coreupgrade.EnsureCurrent(ctx, databasePath, minimum, now)
}
