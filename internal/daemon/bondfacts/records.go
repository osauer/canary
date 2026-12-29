// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bondfacts

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
)

// recordsScope and recordsKind name the daemon.db document that keeps one
// yield record per held bill and day, with the benchmark's yield that day, so a
// spread since purchase can be stated.
const (
	recordsScope = "bond-facts:yield-records"
	recordsKind  = "bond_yield_records_v1"
)

// recordsKeep is how long a line's records outlive its last
// observation.
const recordsKeep = 400 * 24 * time.Hour

// yieldRecord is one day's yield of a held bill on its basis and, when
// read that day, the benchmark's.
type yieldRecord struct {
	Date              string   `json:"date"`
	YieldPct          float64  `json:"yield_pct"`
	Basis             string   `json:"basis"`
	BenchmarkConID    int      `json:"benchmark_con_id,omitempty"`
	BenchmarkISIN     string   `json:"benchmark_isin,omitempty"`
	BenchmarkYieldPct *float64 `json:"benchmark_yield_pct,omitempty"`
}

var _ = corestore.StoredAs[recordsDocument](recordsKind)

// recordsDocument is the persisted shape: records by contract id,
// each list in date order.
type recordsDocument struct {
	Lines map[string][]yieldRecord `json:"lines"`
}

// YieldRecords keeps the daily yield records and persists them when
// they change.
type YieldRecords struct {
	mu     sync.Mutex
	loaded bool
	doc    recordsDocument
	dirty  bool
}

// Load reads the records from daemon.db, once. Without a store or a document
// they start empty.
func (r *YieldRecords) Load(store *corestore.Store) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.loaded {
		r.loaded = true
		if raw, ok, err := stateio.LoadMarketState(store, recordsScope, recordsKind); err == nil && ok {
			_ = json.Unmarshal(raw, &r.doc)
		}
	}
	if r.doc.Lines == nil {
		r.doc.Lines = map[string][]yieldRecord{}
	}
}

// note records today's yield for a line, replacing an earlier record of the
// same day; a benchmark yield already on record for the day is kept when
// the new record lacks one.
func (r *YieldRecords) note(conID int, day time.Time, rec yieldRecord) {
	if r == nil || conID <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key := strconv.Itoa(conID)
	list := r.doc.Lines[key]
	for i := range list {
		if list[i].Date != rec.Date {
			continue
		}
		if rec.BenchmarkYieldPct == nil && list[i].BenchmarkYieldPct != nil {
			rec.BenchmarkConID, rec.BenchmarkISIN, rec.BenchmarkYieldPct = list[i].BenchmarkConID, list[i].BenchmarkISIN, list[i].BenchmarkYieldPct
		}
		if list[i] != rec && !(list[i].BenchmarkYieldPct != nil && rec.BenchmarkYieldPct != nil && *list[i].BenchmarkYieldPct == *rec.BenchmarkYieldPct &&
			list[i].YieldPct == rec.YieldPct && list[i].BenchmarkConID == rec.BenchmarkConID) {
			list[i] = rec
			r.dirty = true
		}
		return
	}
	r.doc.Lines[key] = append(list, rec)
	slices.SortFunc(r.doc.Lines[key], func(a, b yieldRecord) int { return strings.Compare(a.Date, b.Date) })
	r.dirty = true
}

// benchmarkAtPurchase gives each lot the benchmark yield on record for its
// date, or the first record after it (the spread part then runs from that
// day, which the benchmark view names). A lot with no record keeps nil, so
// the split states no spread.
func (r *YieldRecords) benchmarkAtPurchase(conID int, lots []risk.BondLot, bench benchmark) []risk.BondLot {
	if r == nil || bench.view == nil {
		return lots
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := slices.Clone(lots)
	var since string
	for i := range out {
		date := out[i].Date.Format(time.DateOnly)
		for _, rec := range r.doc.Lines[strconv.Itoa(conID)] {
			if rec.BenchmarkYieldPct == nil || rec.Date < date {
				continue
			}
			out[i].BenchmarkPct = rec.BenchmarkYieldPct
			if rec.Date > date {
				// The record postdates the purchase: the line's own yield that
				// day is the reference, so the move before it counts as rates.
				out[i].ReferenceYieldPct = new(rec.YieldPct)
				if since == "" || rec.Date > since {
					since = rec.Date
				}
			}
			if bench.view.SpreadBpThen == nil {
				bench.view.SpreadBpThen = new((rec.YieldPct - *rec.BenchmarkYieldPct) * 100)
			}
			break
		}
	}
	if since != "" {
		bench.view.SpreadSince = since
		bench.view.Note = nonEmptyString(bench.view.Note+"; ", "") + "the spread part runs from " + since + ", the first benchmark record after the purchase"
	}
	return out
}

// Save persists the records when they changed, pruning lines unseen for
// recordsKeep. A missing store keeps them in memory only.
func (r *YieldRecords) Save(ctx context.Context, store *corestore.Store, now time.Time) {
	if r == nil || store == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.dirty {
		return
	}
	cutoff := now.UTC().Add(-recordsKeep).Format(time.DateOnly)
	for key, list := range r.doc.Lines {
		if len(list) == 0 || list[len(list)-1].Date < cutoff {
			delete(r.doc.Lines, key)
		}
	}
	raw, err := json.Marshal(r.doc)
	if err != nil {
		return
	}
	if stateio.SaveMarketDocument(ctx, store, recordsScope, recordsKind, raw) == nil {
		r.dirty = false
	}
}
