// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package charthistory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

// repeatSaveEvery is how old the stored copy of a series may grow while its
// reads bring nothing new. The store evicts the series saved longest ago, so
// one that is read all the time must be saved now and then to stay in it.
const repeatSaveEvery = 24 * time.Hour

// intradaySaveEvery paces the saves of a followed intraday series, which gains
// a bar every few minutes and is always saved whole. What waits is lost in a
// crash, and the next read, which overlaps three days, brings it again. The
// series is due for that read whether its stored copy is minutes old or hours.
const intradaySaveEvery = 2 * time.Hour

// quietAfter is how long after the last read of a series the bars that wait
// are stored: no later read is coming to bring them again.
const quietAfter = 30 * time.Minute

// unsavedLimit bounds the series whose last read is remembered without being
// stored: as many as the store keeps.
const unsavedLimit = 750

// unsaved is what the last read of a series learned beyond its stored
// document. It holds for that document alone: a later revision supersedes it.
type unsaved struct {
	revision int64
	readAt   time.Time
	// bars is the encoded record when the read brought bars that wait for
	// their save; nil when it changed nothing but its time. At most
	// interestLimit series hold any, each no longer than its reads go on
	// (saveQuiet).
	bars []byte
}

// keep brings the store up to date with next, the series as a read left it,
// and returns when the stored copy was saved. A read that changed nothing but
// its own time is only remembered, and so are the bars of a routine tail read
// inside intradaySaveEvery; load lays both over the stored document. Ages are
// measured between read times, the clock the record itself carries. stored
// and doc are the document as it stands, nil when there is none. The caller
// holds storeMu.
func (h Reader) keep(ctx context.Context, key string, stored *record, doc corestore.StateDocument, next record, routine bool) (time.Time, error) {
	payload, err := json.Marshal(next)
	if err != nil {
		return time.Time{}, err
	}
	if stored != nil {
		age := next.Result.AsOf.Sub(stored.Result.AsOf)
		last := unsaved{revision: doc.Revision, readAt: next.Result.AsOf}
		if age < repeatSaveEvery && repeats(*stored, next, payload) {
			h.Cache.remember(key, last)
			return doc.UpdatedAt, nil
		}
		last.bars = payload
		if routine && next.Result.Interval != "1 day" && age < intradaySaveEvery && h.Cache.hold(key, last, h.Clock()) {
			return doc.UpdatedAt, nil
		}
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

// hold remembers bars that wait for their save, or reports that they cannot
// wait: nobody follows the series, so no later read would save them, or as
// many series hold bars as can be followed.
func (c *Cache) hold(key string, u unsaved, now time.Time) bool {
	c.mu.Lock()
	holding := 0
	for other, last := range c.unsaved {
		if other != key && last.bars != nil {
			holding++
		}
	}
	followed := c.follows(key, now)
	c.mu.Unlock()
	if !followed || holding >= interestLimit {
		return false
	}
	c.remember(key, u)
	return true
}

// follows reports whether the worker keeps a series current; the caller
// holds mu.
func (c *Cache) follows(key string, now time.Time) bool {
	item, ok := c.interest[key]
	return ok && !now.After(item.Until)
}

// saveQuiet stores the bars of series whose reads have ended: none for
// quietAfter, or nobody follows the series any more.
func (h Reader) saveQuiet(ctx context.Context) {
	now := h.Clock()
	h.Cache.mu.Lock()
	var quiet []string
	for key, last := range h.Cache.unsaved {
		if last.bars != nil && (now.Sub(last.readAt) >= quietAfter || !h.Cache.follows(key, now)) {
			quiet = append(quiet, key)
		}
	}
	h.Cache.mu.Unlock()
	if len(quiet) == 0 {
		return
	}
	if err := h.saveBars(ctx, quiet); err != nil && ctx.Err() == nil && h.Debugf != nil {
		h.Debugf("market history: bars held back were not saved, the next tick tries again: %v", err)
	}
}

// SaveUnsaved stores all bars the save pace has held back, so an orderly
// restart serves the series as they were last read.
func (h Reader) SaveUnsaved(ctx context.Context) error {
	h.Cache.mu.Lock()
	keys := slices.Collect(maps.Keys(h.Cache.unsaved))
	h.Cache.mu.Unlock()
	return h.saveBars(ctx, keys)
}

// saveBars stores the bars held for each key, unless the stored document has
// moved on since: a later one holds them, and an evicted one is not revived.
func (h Reader) saveBars(ctx context.Context, keys []string) error {
	h.Cache.storeMu.Lock()
	defer h.Cache.storeMu.Unlock()
	var failed error
	for _, key := range keys {
		last := h.Cache.unsavedOf(key)
		if last.bars == nil || h.Store == nil {
			continue
		}
		doc, ok, err := h.Store.LoadChartCache(ctx, key)
		if err == nil && ok && doc.Revision == last.revision {
			_, err = h.Store.SaveChartCache(ctx, key, last.bars)
		}
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		h.Cache.forget(key)
	}
	return failed
}

// remember notes a read that was not stored. At the limit the one read
// longest ago goes, unless its bars wait for their save; that costs the
// series one more read.
func (c *Cache) remember(key string, u unsaved) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.unsaved == nil {
		c.unsaved = make(map[string]unsaved)
	}
	if _, known := c.unsaved[key]; !known && len(c.unsaved) >= unsavedLimit {
		var oldest string
		for other, candidate := range c.unsaved {
			if candidate.bars != nil {
				continue
			}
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
