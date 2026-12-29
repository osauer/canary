// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/wording"
)

// feeRatesKind is the daemon.db state document that keeps the sweep's
// fee evidence across restarts.
const feeRatesKind = "cash_sweep_fee_rates"

var _ = corestore.StoredAs[map[string]FeeRate](feeRatesKind)

// FeeRate is the broker fee per unit of face one accepted WhatIf of
// a sweep buy implied, and when it was observed.
type FeeRate struct {
	PerFace    float64   `json:"fee_per_face"`
	ObservedAt time.Time `json:"observed_at"`
}

func (r FeeRate) plausible() bool {
	return r.PerFace >= 0 && !math.IsInf(r.PerFace, 0) && !math.IsNaN(r.PerFace) && !r.ObservedAt.IsZero()
}

// FeeMemory keeps, per currency and bill instrument, the broker fee
// per unit of face from the last accepted WhatIf of a sweep buy, so the next
// cycle's bill selection weighs the fee before any preview. The rates are
// evidence kept in daemon.db, so a restart remembers them and a sweep that
// loses after the fee stays unlisted; every preview still checks the exact
// fee. With no rate observed, selection ranks without a fee and the preview's
// floor blocks a loss.
type FeeMemory struct {
	mu       sync.Mutex
	core     *corestore.Store   // +checklocks:mu
	revision int64              // +checklocks:mu
	rates    map[string]FeeRate // +checklocks:mu
}

func (m *FeeMemory) Snapshot() map[string]float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]float64, len(m.rates))
	for k, r := range m.rates {
		out[k] = r.PerFace
	}
	return out
}

// Bind loads the stored rates; an implausible stored rate is dropped.
func (m *FeeMemory) Bind(ctx context.Context, core *corestore.Store) error {
	if core == nil {
		return errors.New("sweep fee store is not attached")
	}
	rates, revision, err := loadFeeRates(ctx, core)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.core, m.revision, m.rates = core, revision, rates
	m.mu.Unlock()
	return nil
}

func loadFeeRates(ctx context.Context, core *corestore.Store) (map[string]FeeRate, int64, error) {
	doc, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, feeRatesKind)
	if err != nil || !ok {
		return map[string]FeeRate{}, 0, err
	}
	var stored map[string]FeeRate
	if err := json.Unmarshal(doc.JSON, &stored); err != nil {
		return nil, 0, fmt.Errorf("decode sweep fee rates: %w", err)
	}
	rates := map[string]FeeRate{}
	for k, r := range stored {
		if r.plausible() {
			rates[k] = r
		}
	}
	return rates, doc.Revision, nil
}

// Note records one rate in memory and, once bound, in daemon.db. An
// implausible rate is never kept; a stored rate observed later than this
// process's wins the merge on a concurrent write.
func (m *FeeMemory) Note(ctx context.Context, key string, rate FeeRate) error {
	if !rate.plausible() {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rates == nil {
		m.rates = map[string]FeeRate{}
	}
	m.rates[key] = rate
	if m.core == nil {
		return nil
	}
	for range 3 {
		raw, err := json.Marshal(m.rates)
		if err != nil {
			return err
		}
		doc, err := m.core.SaveStateDocument(ctx, time.Time{}, corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: feeRatesKind, ExpectedRevision: m.revision, JSON: raw})
		if err == nil {
			m.revision = doc.Revision
			return nil
		}
		if _, conflict := errors.AsType[*corestore.RevisionConflictError](err); !conflict {
			return err
		}
		stored, revision, err := loadFeeRates(ctx, m.core)
		if err != nil {
			return err
		}
		for k, r := range stored {
			if mine, ok := m.rates[k]; !ok || r.ObservedAt.After(mine.ObservedAt) {
				m.rates[k] = r
			}
		}
		m.revision = revision
	}
	return errors.New("sweep fee rates kept changing during the write")
}

// BillUnitKey names the unit assumption a check speaks for: one
// instrument in one currency.
func BillUnitKey(ccy, instrument string) string {
	return wording.Code(ccy) + "|" + instrument
}
