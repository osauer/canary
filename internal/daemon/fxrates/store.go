// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package fxrates

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/xdgcache"
)

const (
	authorityScope    = "market/fx/lkg"
	stateKind         = "fx_rates.current.v1"
	observationKind   = "fx_rates.snapshot.v1"
	observationSource = "ibkr.tws.fx_rate"
)

// persistVersion is the schema version of the on-disk envelope.
// Bump on any incompatible shape change; a mismatch loads cold.
const persistVersion = 1

// storeFilename lives directly in the shared $XDG_CACHE_HOME/ibkr/
// root — the convention for single-file daemon caches (regime-streaks.json).
const storeFilename = "fx-rates.json"

type persistedRate struct {
	Rate float64   `json:"rate"`
	At   time.Time `json:"at"`
}

type persistEnvelope struct {
	Version int                      `json:"version"`
	Rates   map[string]persistedRate `json:"rates"`
}

// Store persists pair→{rate, at} across daemon restarts, so a
// restart during IBKR's nightly server-reset window (or a weekend)
// doesn't start cold and serve nil *_base fields until the first
// successful live resolution. Rates only — ledger rows carry
// account-scoped balances and must never be persisted here. Production uses
// atomic daemon.db state + observation writes; the JSON branch is retained
// only as a legacy cutover codec and for isolated tests.
type Store struct {
	dir       string // sealed legacy cache; unused after useCoreStore
	authority *corestore.Store
}

// NewStore returns a store rooted at dir. The directory is
// created lazily on first save so tests passing an unwritable dir
// don't fail at construction.
func NewStore(dir string) *Store {
	return &Store{dir: dir}
}

func (s *Store) useCoreStore(store *corestore.Store, now time.Time) (map[string]cachedRate, error) {
	if s == nil {
		return nil, errors.New("fx rate store: nil store")
	}
	raw, ok, err := stateio.LoadMarketState(store, authorityScope, stateKind)
	if err != nil {
		return nil, fmt.Errorf("read FX authority: %w", err)
	}
	loaded := map[string]cachedRate{}
	if ok {
		loaded, err = decodeEnvelope(raw, now, true)
		if err != nil {
			return nil, fmt.Errorf("decode FX authority: %w", err)
		}
	}
	s.authority = store
	return loaded, nil
}

// decodeEnvelope returns the persisted rates still within TTL of
// now. Entries past the TTL are dropped: get would refuse to serve them. A
// version mismatch is a cold start (nil, nil) and an invalid row is skipped;
// strict turns both, and a missing rates map, into errors.
func decodeEnvelope(data []byte, now time.Time, strict bool) (map[string]cachedRate, error) {
	var env persistEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("decode fx rate cache: %w", err)
	}
	if env.Version != persistVersion {
		if strict {
			return nil, fmt.Errorf("invalid FX rate version %d", env.Version)
		}
		return nil, nil
	}
	if strict && env.Rates == nil {
		return nil, errors.New("FX rate authority has no rates map")
	}
	rates := make(map[string]cachedRate, len(env.Rates))
	for pair, entry := range env.Rates {
		parts := strings.Split(pair, "/")
		validPair := len(parts) == 2 && PairKey(parts[0], parts[1]) == pair
		if !validPair || entry.Rate <= 0 || entry.At.IsZero() || now.Before(entry.At) {
			if strict {
				return nil, fmt.Errorf("invalid FX rate row %q", pair)
			}
			continue
		}
		if now.Sub(entry.At) > TTL {
			continue
		}
		rates[pair] = cachedRate{rate: entry.Rate, at: entry.At}
	}
	return rates, nil
}

// save atomically replaces the on-disk envelope with the given rates.
// Pretty-printed so a human debugging the cache can `cat` and read it.
func (s *Store) save(rates map[string]cachedRate) error {
	env := persistEnvelope{
		Version: persistVersion,
		Rates:   make(map[string]persistedRate, len(rates)),
	}
	for pair, entry := range rates {
		env.Rates[pair] = persistedRate{Rate: entry.rate, At: entry.at}
	}
	if s.authority != nil {
		for pair, entry := range rates {
			parts := strings.Split(pair, "/")
			if len(parts) != 2 || PairKey(parts[0], parts[1]) != pair || entry.rate <= 0 || entry.at.IsZero() {
				return fmt.Errorf("invalid FX rate row %q", pair)
			}
		}
		payload, err := json.Marshal(env)
		if err != nil {
			return fmt.Errorf("encode FX authority: %w", err)
		}
		observedAt := latestRateTime(rates)
		if observedAt.IsZero() {
			observedAt = time.Now().UTC()
		}
		metadata, err := json.Marshal(struct {
			Version   int    `json:"version"`
			PairCount int    `json:"pair_count"`
			Method    string `json:"method"`
		}{persistVersion, len(rates), "IBKR ledger or FX snapshot quote"})
		if err != nil {
			return fmt.Errorf("encode FX metadata: %w", err)
		}
		return stateio.SaveMarketState(s.authority, authorityScope, stateKind, corestore.ObservationInput{
			ScopeKey: authorityScope, Source: observationSource, Kind: observationKind,
			ObservedAt: observedAt, ContentType: "application/json", Payload: payload, MetadataJSON: metadata, DecisionEligible: true,
		})
	}
	return xdgcache.WriteJSONAtomic(filepath.Join(s.dir, storeFilename), env)
}

func latestRateTime(rates map[string]cachedRate) time.Time {
	var latest time.Time
	for _, entry := range rates {
		if entry.at.After(latest) {
			latest = entry.at
		}
	}
	return latest
}
