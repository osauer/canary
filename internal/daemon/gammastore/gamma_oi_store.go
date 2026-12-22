// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package gammastore

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/daemon/stateio"
)

const (
	gammaOIPersistVersion  = 1
	OIStateFilename        = "gamma-open-interest.json"
	gammaOIStateKind       = "gamma_open_interest.current.v1"
	gammaOIObservationKind = "gamma_open_interest.snapshot.v1"
	gammaOIAuthorityScope  = "market/gamma/open-interest"
	gammaOISource          = "ibkr.tws.generic_tick_101"
	// OI is published once per trading day and remains useful through the next
	// pre-market/open, including a normal weekend gap. Older observations are
	// too stale for an algo signal and must be treated as unknown.
	OICarryMaxAge = 96 * time.Hour
)

// OpenInterestStore keeps the last observed open interest per option leg, for
// the hours when the broker serves none.
type OpenInterestStore struct {
	mu        sync.Mutex
	dir       string // sealed legacy cache; never used after UseCoreStore
	authority *corestore.Store
}

type gammaOIStateEnvelope struct {
	Version   int                 `json:"version"`
	UpdatedAt time.Time           `json:"updated_at"`
	Contracts map[string]OIRecord `json:"contracts"`
}

// OIRecord is one leg's open interest and when it was observed.
type OIRecord struct {
	Underlying    string    `json:"underlying"`
	TradingClass  string    `json:"trading_class"`
	Expiry        string    `json:"expiry"`
	ExpiryYMD     string    `json:"expiry_ymd"`
	Strike        float64   `json:"strike"`
	Right         string    `json:"right"`
	OpenInterest  int64     `json:"open_interest"`
	ObservedAt    time.Time `json:"observed_at"`
	SessionKey    string    `json:"session_key"`
	SourceStatus  string    `json:"source_status"`
	GatewaySource string    `json:"gateway_source,omitempty"`
}

// NewOpenInterestStore returns a store over the legacy cache directory dir
// until UseCoreStore attaches daemon.db.
func NewOpenInterestStore(dir string) *OpenInterestStore {
	return &OpenInterestStore{dir: dir}
}

// UseCoreStore makes daemon.db the only authority; dir is no longer read.
func (s *OpenInterestStore) UseCoreStore(store *corestore.Store) error {
	if s == nil {
		return errors.New("gamma OI: nil store")
	}
	if store == nil {
		return errors.New("gamma OI: nil corestore")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authority = store
	return nil
}

// OIKey identifies one option leg across sessions.
func OIKey(underlying, tradingClass, expiryYMD string, strike float64, right string) string {
	return strings.ToUpper(strings.TrimSpace(underlying)) + "|" +
		strings.ToUpper(strings.TrimSpace(tradingClass)) + "|" +
		strings.TrimSpace(expiryYMD) + "|" +
		strconv.FormatFloat(strike, 'f', 6, 64) + "|" +
		strings.ToUpper(strings.TrimSpace(right))
}

// OIRecordForLeg builds the record of one observation.
func OIRecordForLeg(underlying, tradingClass, expiryYMD string, strike float64, right string, oi int64, observedAt time.Time) OIRecord {
	underlying = strings.ToUpper(strings.TrimSpace(underlying))
	tradingClass = strings.ToUpper(strings.TrimSpace(tradingClass))
	right = strings.ToUpper(strings.TrimSpace(right))
	return OIRecord{
		Underlying:    underlying,
		TradingClass:  tradingClass,
		Expiry:        DisplayExpiry(expiryYMD),
		ExpiryYMD:     expiryYMD,
		Strike:        strike,
		Right:         right,
		OpenInterest:  oi,
		ObservedAt:    observedAt,
		SessionKey:    stateio.NYSessionKey(observedAt),
		SourceStatus:  "live_observed",
		GatewaySource: "IBKR generic tick 101 openInterest",
	}
}

// Load returns the stored records by OIKey. The caller applies ValidCarriedOI
// before using one.
func (s *OpenInterestStore) Load() (map[string]OIRecord, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked()
}

func (s *OpenInterestStore) loadLocked() (map[string]OIRecord, error) {
	var data []byte
	if s.authority != nil {
		var ok bool
		var err error
		data, ok, err = stateio.LoadMarketState(s.authority, gammaOIAuthorityScope, gammaOIStateKind)
		if err != nil {
			return nil, fmt.Errorf("read gamma OI authority: %w", err)
		}
		if !ok {
			return map[string]OIRecord{}, nil
		}
	} else {
		path := filepath.Join(s.dir, OIStateFilename)
		var err error
		data, err = os.ReadFile(path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return map[string]OIRecord{}, nil
			}
			return nil, fmt.Errorf("read legacy gamma OI state: %w", err)
		}
	}
	var env gammaOIStateEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("decode gamma OI state: %w", err)
	}
	if env.Version != gammaOIPersistVersion || env.Contracts == nil {
		return map[string]OIRecord{}, nil
	}
	return env.Contracts, nil
}

// SaveMerged merges updates into the stored records, keeping the newer of two,
// and deletes records ValidCarriedOI would refuse as of the newest update.
func (s *OpenInterestStore) SaveMerged(updates map[string]OIRecord) error {
	if s == nil || len(updates) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.loadLocked()
	if err != nil {
		return err
	}
	if current == nil {
		current = make(map[string]OIRecord, len(updates))
	}
	for key, rec := range updates {
		if rec.ObservedAt.IsZero() {
			continue
		}
		if old, ok := current[key]; ok && old.ObservedAt.After(rec.ObservedAt) {
			continue
		}
		current[key] = rec
	}
	// Drop what the only reader would refuse (gammaLegOpenInterest checks
	// ValidCarriedOI): records past their settlement or older than the
	// carry window. Nothing pruned them before 2026-12, so every expired SPX
	// and SPY contract stayed in the document, which grew daily and was
	// rewritten whole on every compute. The reference is the newest update's
	// observation, the compute's own clock, not the wall clock. A stored
	// record observed after the reference is never judged against it: a
	// late-finishing older compute must not wipe a newer one's records.
	var reference time.Time
	for _, rec := range updates {
		if rec.ObservedAt.After(reference) {
			reference = rec.ObservedAt
		}
	}
	if !reference.IsZero() {
		for key, rec := range current {
			if rec.ObservedAt.After(reference) {
				continue
			}
			if !ValidCarriedOI(rec, reference) {
				delete(current, key)
			}
		}
	}
	now := time.Now().UTC()
	env := gammaOIStateEnvelope{
		Version:   gammaOIPersistVersion,
		UpdatedAt: now,
		Contracts: current,
	}
	if s.authority != nil {
		payload, err := json.Marshal(env)
		if err != nil {
			return fmt.Errorf("encode gamma OI authority: %w", err)
		}
		metadata, err := json.Marshal(struct {
			Version       int       `json:"version"`
			UpdatedAt     time.Time `json:"updated_at"`
			ContractCount int       `json:"contract_count"`
			UpdateCount   int       `json:"update_count"`
			Method        string    `json:"method"`
		}{
			Version: gammaOIPersistVersion, UpdatedAt: now,
			ContractCount: len(current), UpdateCount: len(updates),
			Method: "IBKR generic tick 101 openInterest",
		})
		if err != nil {
			return fmt.Errorf("encode gamma OI metadata: %w", err)
		}
		return stateio.SaveMarketState(s.authority, gammaOIAuthorityScope, gammaOIStateKind, corestore.ObservationInput{
			ScopeKey: gammaOIAuthorityScope, Source: gammaOISource,
			Kind: gammaOIObservationKind, ObservedAt: now,
			ContentType: "application/json", Payload: payload, MetadataJSON: metadata, DecisionEligible: true,
		})
	}
	return WriteAtomicJSON(s.dir, OIStateFilename, env)
}

// ValidCarriedOI reports whether rec may still stand in for a live reading:
// recent enough, not from the future, and its contract not settled.
func ValidCarriedOI(rec OIRecord, now time.Time) bool {
	if rec.ObservedAt.IsZero() || now.IsZero() || now.Before(rec.ObservedAt) {
		return false
	}
	if now.Sub(rec.ObservedAt) > OICarryMaxAge {
		return false
	}
	expiryYMD := strings.TrimSpace(rec.ExpiryYMD)
	if expiryYMD == "" {
		return false
	}
	loc := stateio.NYLocation()
	day, err := time.ParseInLocation("20060102", expiryYMD, loc)
	if err != nil {
		return false
	}
	settlement := ClassSettlementInstant(rec.TradingClass, day.Year(), day.Month(), day.Day(), loc).Add(ClassSettlementBuffer)
	return now.In(loc).Before(settlement)
}

// WriteAtomicJSON replaces dir/name with v, never leaving a partial file.
func WriteAtomicJSON(dir, name string, v any) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	target := filepath.Join(dir, name)
	tmp, err := os.CreateTemp(dir, name+".tmp.*")
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		if tmp != nil {
			_ = tmp.Close()
		}
		_ = os.Remove(tmpPath)
	}()
	enc := json.NewEncoder(tmp)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("encode %s: %w", name, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp: %w", err)
	}
	tmp = nil
	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("rename %s: %w", name, err)
	}
	return nil
}
