// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package fxrates

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
)

const (
	authorityScope    = "market/fx/lkg"
	stateKind         = "fx_rates.current.v1"
	observationKind   = "fx_rates.snapshot.v1"
	observationSource = "ibkr.tws.fx_rate"
)

// persistVersion is the schema version of the stored envelope. A document of
// another version is refused, and the daemon does not start on it.
const persistVersion = 1

type persistedRate struct {
	Rate float64   `json:"rate"`
	At   time.Time `json:"at"`
}

var _ = corestore.StoredAs[persistEnvelope](stateKind)

type persistEnvelope struct {
	Version int                      `json:"version"`
	Rates   map[string]persistedRate `json:"rates"`
}

// store persists pair→{rate, at} across daemon restarts, so a
// restart during IBKR's nightly server-reset window (or a weekend)
// doesn't start cold and serve nil *_base fields until the first
// successful live resolution. Rates only — ledger rows carry
// account-scoped balances and must never be persisted here.
type store struct {
	authority *corestore.Store
}

// attachStore returns the store over daemon.db, the rates it holds and how many
// it dropped because they are dated after now.
func attachStore(core *corestore.Store, now time.Time) (attached *store, loaded map[string]cachedRate, fromFuture int, err error) {
	raw, ok, err := stateio.LoadMarketState(core, authorityScope, stateKind)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("read FX authority: %w", err)
	}
	loaded = map[string]cachedRate{}
	if ok {
		loaded, fromFuture, err = decodeEnvelope(raw, now)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("decode FX authority: %w", err)
		}
	}
	return &store{authority: core}, loaded, fromFuture, nil
}

// decodeEnvelope returns the persisted rates still within TTL of
// now. Entries past the TTL are dropped: get would refuse to serve them. So are
// entries dated after now, which a clock set back leaves behind; fromFuture
// counts them. A version mismatch, a missing rates map and an invalid row are errors.
func decodeEnvelope(data []byte, now time.Time) (rates map[string]cachedRate, fromFuture int, err error) {
	var env persistEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, 0, fmt.Errorf("decode fx rate cache: %w", err)
	}
	if env.Version != persistVersion {
		return nil, 0, fmt.Errorf("invalid FX rate version %d", env.Version)
	}
	if env.Rates == nil {
		return nil, 0, errors.New("FX rate authority has no rates map")
	}
	rates = make(map[string]cachedRate, len(env.Rates))
	for pair, entry := range env.Rates {
		parts := strings.Split(pair, "/")
		validPair := len(parts) == 2 && PairKey(parts[0], parts[1]) == pair
		if !validPair || entry.Rate <= 0 || entry.At.IsZero() {
			return nil, 0, fmt.Errorf("invalid FX rate row %q", pair)
		}
		if entry.At.After(now) {
			fromFuture++
			continue
		}
		if now.Sub(entry.At) > TTL {
			continue
		}
		rates[pair] = cachedRate{rate: entry.Rate, at: entry.At}
	}
	return rates, fromFuture, nil
}

// save replaces the stored envelope with the given rates.
func (s *store) save(rates map[string]cachedRate) error {
	env := persistEnvelope{
		Version: persistVersion,
		Rates:   make(map[string]persistedRate, len(rates)),
	}
	for pair, entry := range rates {
		env.Rates[pair] = persistedRate{Rate: entry.rate, At: entry.at}
	}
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

func latestRateTime(rates map[string]cachedRate) time.Time {
	var latest time.Time
	for _, entry := range rates {
		if entry.at.After(latest) {
			latest = entry.at
		}
	}
	return latest
}
