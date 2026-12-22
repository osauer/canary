// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"context"
)

var (
	TreasuryHTTPClient = &regimeTreasuryHTTPClient
)

// StreakStore extra exported helpers used by daemon projection/recovery.
func (s *StreakStore) SavePublicationContext(ctx context.Context, publication SnapshotPublication) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLockedContextPublication(ctx, publication)
}

// NewSnapshotCacheUnavailableError constructs a wrapped SnapshotCacheUnavailable error.
func NewSnapshotCacheUnavailableError(cause error) error {
	return &SnapshotCacheUnavailable{cause: cause}
}

// SetOpenD configures OpenD provenance labeling on HistoryCache.
func (c *HistoryCache) SetOpenD(v bool) {
	c.mu.Lock()
	c.opend = v
	c.mu.Unlock()
}
