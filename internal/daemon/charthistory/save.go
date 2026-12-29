// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package charthistory

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

// repeatSaveEvery is how old the stored copy of a series may grow while its
// reads bring nothing new. The store evicts the series saved longest ago, so
// one that is read all the time must be saved now and then to stay in it.
const repeatSaveEvery = 24 * time.Hour

// unsavedLimit bounds the series whose last read is remembered without being
// stored: as many as the store keeps.
const unsavedLimit = 750

// unsaved is what the last read of a series learned beyond its stored
// document. It holds for that document alone: a later revision supersedes it.
type unsaved struct {
	revision int64
	readAt   time.Time
}

// keep brings the store up to date with next, the series as a read left it,
// and returns when the stored copy was saved. A read that changed nothing but
// its own time is only remembered; load lays it over the stored document.
// stored and doc are the document as it stands, nil when there is none. The
// caller holds storeMu.
func (h Reader) keep(ctx context.Context, key string, stored *record, doc corestore.StateDocument, next record) (time.Time, error) {
	payload, err := json.Marshal(next)
	if err != nil {
		return time.Time{}, err
	}
	if stored != nil && next.Result.AsOf.Sub(stored.Result.AsOf) < repeatSaveEvery && repeats(*stored, next, payload) {
		h.Cache.remember(key, unsaved{revision: doc.Revision, readAt: next.Result.AsOf})
		return doc.UpdatedAt, nil
	}
	saved, err := h.Store.SaveChartCache(ctx, key, payload)
	if err != nil {
		return time.Time{}, err
	}
	h.Cache.forget(key)
	return saved.UpdatedAt, nil
}

// repeats reports whether next, encoded as payload, differs from the stored
// record in nothing but the time of its read. Every other field counts as a
// change, one added later included.
func repeats(stored, next record, payload []byte) bool {
	stored.Result.AsOf = next.Result.AsOf
	same, err := json.Marshal(stored)
	return err == nil && bytes.Equal(same, payload)
}

// unsavedOf is what is remembered of a series beyond its stored document.
func (c *Cache) unsavedOf(key string) unsaved {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.unsaved[key]
}

// remember notes a read that was not stored. At the limit the one read
// longest ago goes, which costs that series one more read.
func (c *Cache) remember(key string, u unsaved) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.unsaved == nil {
		c.unsaved = make(map[string]unsaved)
	}
	if _, known := c.unsaved[key]; !known && len(c.unsaved) >= unsavedLimit {
		var oldest string
		for other, candidate := range c.unsaved {
			if oldest == "" || candidate.readAt.Before(c.unsaved[oldest].readAt) {
				oldest = other
			}
		}
		delete(c.unsaved, oldest)
	}
	c.unsaved[key] = u
}

func (c *Cache) forget(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.unsaved, key)
}
