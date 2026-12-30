// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"context"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Seams for tests in other packages. Production code never calls them.

func (c *SeriesCache) SetNowForTest(now func() time.Time) {
	c.mu.Lock()
	c.now = now
	c.mu.Unlock()
}

func (cache *SnapshotCache) SetFailureCodeForTest(code rpc.RegimeAuthorityFailureCode) {
	cache.mu.Lock()
	cache.failureCode = code
	cache.mu.Unlock()
}

func (cache *SnapshotCache) SetLastSuccessAtForTest(at time.Time) {
	cache.mu.Lock()
	cache.lastSuccessAt = at
	cache.mu.Unlock()
}

func (s *StreakStore) EntryCountForTest() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

// Test helpers for daemon tests exercising SeriesCache and SnapshotCache.
func NewPublicSourceStatusError(endpoint, status string) error {
	return &PublicSourceStatusError{endpoint: endpoint, status: status}
}

func (c *SeriesCache) BackingOffForTest(seriesID string, now time.Time) (time.Time, bool) {
	f, ok := c.backingOff(seriesID, now)
	return f.NextAttempt, ok
}

func (c *SeriesCache) HasEntryForTest(seriesID string) bool {
	_, ok := c.get(seriesID)
	return ok
}

func (c *SeriesCache) EntryRefusalForTest(seriesID string) (*time.Time, int, bool) {
	e, ok := c.get(seriesID)
	if !ok || e.Refusal == nil {
		return nil, 0, false
	}
	return &e.Refusal.NextAttempt, e.Refusal.Attempts, true
}

// SnapshotCacheTestConfig seeds an in-memory SnapshotCache for daemon unit tests.
type SnapshotCacheTestConfig struct {
	Raw           []byte
	Fingerprint   rpc.Fingerprint
	Revision      int64
	LastSuccessAt time.Time
	FreshFor      time.Duration
	Now           func() time.Time
	FailureCode   rpc.RegimeAuthorityFailureCode
}

func NewSnapshotCacheForTest(cfg SnapshotCacheTestConfig) *SnapshotCache {
	return &SnapshotCache{
		raw:           cfg.Raw,
		fingerprint:   cfg.Fingerprint,
		revision:      cfg.Revision,
		lastSuccessAt: cfg.LastSuccessAt,
		freshFor:      cfg.FreshFor,
		now:           cfg.Now,
		failureCode:   cfg.FailureCode,
	}
}

func (cache *SnapshotCache) ViewStateForTest() (SnapshotCacheView, []byte) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	now := time.Now
	if cache.now != nil {
		now = cache.now
	}
	return cache.viewStateLocked(now())
}

func (cache *SnapshotCache) FingerprintForTest() rpc.Fingerprint {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return cache.fingerprint
}

func (s *StreakStore) SeedEntriesAndSavePublicationForTest(ctx context.Context, entries map[string]StreakEntry, publication SnapshotPublication) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entries != nil {
		s.entries = cloneStreakEntries(entries)
	}
	s.loaded = true
	return s.saveLockedContextPublication(ctx, publication)
}

func (s *StreakStore) EntryForTest(key string) (StreakEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[key]
	return e, ok
}

// SeedDecisionForTest stores the decision projection of a publication as a
// run of the daemon leaves it: the event when it was recorded, and the marker.
func SeedDecisionForTest(ctx context.Context, core *corestore.Store, snapshot *rpc.RegimeSnapshotResult, publication SnapshotPublication, disposition string) error {
	marker, err := decisionProjectionDocument(0, publication, disposition)
	if err != nil {
		return err
	}
	commit := corestore.StateCommit{Documents: []corestore.StateDocumentCAS{marker}}
	if disposition == DecisionEventRecorded {
		event, err := decisionEvent(snapshot, publication)
		if err != nil {
			return err
		}
		commit.Events = append(commit.Events, event)
	}
	_, err = core.SaveStateDocuments(ctx, commit, nil)
	return err
}

// RecordProjectionReceiptForTest stores the receipt of a publication alone.
func RecordProjectionReceiptForTest(ctx context.Context, core *corestore.Store, publication SnapshotPublication, disposition string) error {
	receipt, revision, err := loadProjectionReceipt(ctx, core)
	if err != nil {
		return err
	}
	var commit corestore.StateCommit
	if err := (StoredProjections{receipt: receipt, receiptRevision: revision}).ProjectReceipt(publication, disposition, &commit); err != nil {
		return err
	}
	_, err = core.SaveStateDocuments(ctx, commit, nil)
	return err
}

// SettleProjectionForTest commits and installs the streaks of one publication
// alone.
func (s *StreakStore) SettleProjectionForTest(ctx context.Context, evaluated *StreakStore, snapshot *rpc.RegimeSnapshotResult, plan StreakProjectionPlan) error {
	projection, err := s.PrepareProjection(ctx, evaluated)
	if err != nil {
		return err
	}
	var commit corestore.StateCommit
	if err := projection.Project(snapshot, plan, &commit); err != nil {
		return err
	}
	if _, err := s.authority.SaveStateDocuments(ctx, commit, nil); err != nil {
		return err
	}
	projection.Install()
	return nil
}
