// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package gammastore

import (
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/wording"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// ExpiryGridStore keeps the last successfully fetched classed
// expiry/strike grid per underlying so the gamma compute can survive a
// sec-def data-farm outage. reqSecDefOptParams has no cache anywhere in
// the stack; when IBKR's secdefil farm once broke in the morning
// (code 2157), every SPX compute of the day died at the expiries fetch
// and the canonical dealer-gamma signal stayed degraded until the next
// session. A grid from any recent prior session is perfectly
// serviceable: the expiry-selection logic re-applies date and
// settlement-cutoff filters at compute time, so a stale grid only loses
// dailies listed since the snapshot — never produces an already-settled
// pick.
//
// Layering mirrors OpenInterestStore: in-memory map in front, one daemon.db
// document per symbol behind, read lazily. The fallback path is the ONLY
// consumer — a successful live fetch always wins, so this cache can
// never serve stale data while the gateway is healthy. Persistence
// matters because the June 9 daemon restarted mid-outage; a memory-only
// grid would not have survived to help.
type ExpiryGridStore struct {
	authority *corestore.Store

	mu  sync.Mutex
	mem map[string]expiryGridEntry
	// storeChecked marks symbols whose document was already read (or found
	// absent) so repeated fallbacks during one outage don't read the
	// database on every compute.
	storeChecked map[string]bool
}

type expiryGridEntry struct {
	classed map[string][]ibkrlib.ExpiryClassedStrikes
	asOf    time.Time
}

var _ = corestore.StoredAs[expiryGridPersistEnvelope](ExpiryGridStateKind)

// expiryGridPersistEnvelope is the stored shape. Version bumps on
// incompatible changes; the classed map reuses the wire type the
// connector returns so load → use needs no conversion.
type expiryGridPersistEnvelope struct {
	Version int                                       `json:"version"`
	Symbol  string                                    `json:"symbol"`
	AsOf    time.Time                                 `json:"as_of"`
	Classed map[string][]ibkrlib.ExpiryClassedStrikes `json:"classed"`
}

const currentExpiryGridPersistVersion = 1

const (
	ExpiryGridStateKind       = "gamma_expiry_grid.current.v1"
	expiryGridObservationKind = "gamma_expiry_grid.snapshot.v1"
	expiryGridSource          = "ibkr.tws.secdef_opt_params"
)

func expiryGridAuthorityScope(sym string) string {
	return "market/gamma/expiry-grid/" + wording.Code(sym)
}

// gammaExpiryGridMaxAge bounds how old a fallback grid may be. Five
// calendar days covers a long weekend plus a full-day outage; CBOE
// lists SPX dailies weeks out, so even the oldest acceptable grid
// still contains today's near expiries.
const gammaExpiryGridMaxAge = 5 * 24 * time.Hour

// NewExpiryGridStore returns a store over daemon.db.
func NewExpiryGridStore(core *corestore.Store) *ExpiryGridStore {
	return &ExpiryGridStore{
		authority:    core,
		mem:          map[string]expiryGridEntry{},
		storeChecked: map[string]bool{},
	}
}

// NoteFetched records a successful live fetch, in memory and in daemon.db.
// Nil-safe receiver so the compute path needs no store wiring in tests.
//
// Poisoning guard: fetchOptionExpiriesData returns partial frames as
// success when the end marker times out, so a flapping farm can hand
// over a grid with a handful of dates. Accepting that would overwrite
// a good grid and then serve the husk as the fallback for days. A new
// grid only replaces the held one when it has at least half as many
// dates — generous enough for legitimate shrinkage (an expiry rolling
// off), strict enough to reject single-exchange fragments.
func (g *ExpiryGridStore) NoteFetched(sym string, classed map[string][]ibkrlib.ExpiryClassedStrikes, now time.Time) error {
	if g == nil || len(classed) == 0 {
		return nil
	}
	sym = wording.Code(sym)
	g.mu.Lock()
	defer g.mu.Unlock()
	if held, ok := g.heldLocked(sym); ok && len(classed)*2 < len(held.classed) {
		return fmt.Errorf("expiry grid for %s: refusing to replace %d-date grid with %d-date fetch (likely partial frames)",
			sym, len(held.classed), len(classed))
	}
	g.mem[sym] = expiryGridEntry{classed: classed, asOf: now}
	g.storeChecked[sym] = true // memory is now at least as fresh as the store
	return g.saveLocked(sym, expiryGridPersistEnvelope{
		Version: currentExpiryGridPersistVersion,
		Symbol:  sym,
		AsOf:    now,
		Classed: classed,
	})
}

// Fallback returns the freshest known grid for sym when it is no older
// than gammaExpiryGridMaxAge. Memory first, then a lazy one-time read
// of daemon.db. Nil-safe receiver.
func (g *ExpiryGridStore) Fallback(sym string, now time.Time) (map[string][]ibkrlib.ExpiryClassedStrikes, time.Time, bool) {
	if g == nil {
		return nil, time.Time{}, false
	}
	sym = wording.Code(sym)
	g.mu.Lock()
	defer g.mu.Unlock()
	entry, ok := g.heldLocked(sym)
	if !ok {
		return nil, time.Time{}, false
	}
	if age := now.Sub(entry.asOf); age < 0 || age > gammaExpiryGridMaxAge {
		return nil, time.Time{}, false
	}
	return entry.classed, entry.asOf, true
}

// heldLocked returns the in-memory entry, hydrating it from daemon.db
// on the first miss. Caller holds g.mu.
func (g *ExpiryGridStore) heldLocked(sym string) (expiryGridEntry, bool) {
	if entry, ok := g.mem[sym]; ok {
		return entry, true
	}
	if g.storeChecked[sym] {
		return expiryGridEntry{}, false
	}
	g.storeChecked[sym] = true
	// A missing document is the normal cold case; a failed read degrades to
	// "no fallback available" — the caller already holds the live fetch error,
	// which is the one worth surfacing.
	data, ok, err := stateio.LoadMarketState(g.authority, expiryGridAuthorityScope(sym), ExpiryGridStateKind)
	if err != nil || !ok {
		return expiryGridEntry{}, false
	}
	var env expiryGridPersistEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return expiryGridEntry{}, false
	}
	if env.Version != currentExpiryGridPersistVersion || env.Symbol != sym || len(env.Classed) == 0 {
		return expiryGridEntry{}, false
	}
	entry := expiryGridEntry{classed: env.Classed, asOf: env.AsOf}
	g.mem[sym] = entry
	return entry, true
}

// saveLocked writes one symbol's document. Caller holds g.mu.
func (g *ExpiryGridStore) saveLocked(sym string, env expiryGridPersistEnvelope) error {
	payload, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("encode expiry grid authority for %s: %w", sym, err)
	}
	metadata, err := json.Marshal(struct {
		Version    int       `json:"version"`
		Symbol     string    `json:"symbol"`
		AsOf       time.Time `json:"as_of"`
		Method     string    `json:"method"`
		ExpiryDays int       `json:"expiry_days"`
	}{
		Version: currentExpiryGridPersistVersion, Symbol: sym, AsOf: env.AsOf,
		Method: "IBKR security-definition option parameters", ExpiryDays: len(env.Classed),
	})
	if err != nil {
		return fmt.Errorf("encode expiry grid metadata for %s: %w", sym, err)
	}
	return stateio.SaveMarketState(g.authority, expiryGridAuthorityScope(sym), ExpiryGridStateKind, corestore.ObservationInput{
		ScopeKey: expiryGridAuthorityScope(sym), Source: expiryGridSource,
		Kind: expiryGridObservationKind, ObservedAt: env.AsOf,
		ContentType: "application/json", Payload: payload, MetadataJSON: metadata, DecisionEligible: true,
	})
}
