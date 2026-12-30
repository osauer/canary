// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketevents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

const stateVersion = 1

// borrowFeesStateVersion 3 added the lower-bound, unpublished-rate
// and skipped-row fields. Version 4 adds seven days of distinct source dates.
// Older documents acquire history only from their genuine last-good observation.
//
// Downgrade caution: older binaries decode this document strictly and cannot
// load version 4, so swapping only the executable is not a downgrade. A
// downgrade needs a reviewed migration of the document, or recovery from a
// SQLite-consistent backup followed by normal reconciliation, because
// restoring the whole database also rewinds other authority.
const (
	borrowFeesStateVersion   = 4
	borrowFeesStateVersionV3 = 3
	borrowFeesStateVersionV2 = 2
)

const (
	regSHOScope                    = "market/events/reg-sho"
	regSHOStateKind                = "reg_sho.current.v1"
	regSHOObservationKind          = "reg_sho.snapshot.v1"
	regSHOSource                   = "nasdaq.reg_sho_threshold"
	haltsScope                     = "market/events/halts"
	HaltsStateKind                 = "trading_halts.current.v1"
	haltsObservationKind           = "trading_halts.snapshot.v1"
	haltsSource                    = "nasdaq.trade_halts"
	borrowFeesScope                = "market/events/borrow-fees"
	borrowFeesStateKind            = "borrow_fees.current.v1"
	borrowFeesObservationKind      = "borrow_fees.fetch_outcome.v2"
	borrowFeesSource               = "ibkr.short_stock_availability"
	borrowInventoryScope           = "market/events/borrow-inventory"
	borrowInventoryStateKind       = "borrow_inventory.current.v1"
	borrowInventoryObservationKind = "borrow_inventory.snapshot.v1"
	borrowInventorySource          = "ibkr.tws.generic_tick_236"
)

var (
	_ = corestore.StoredAs[regSHOState](regSHOStateKind)
	_ = corestore.StoredAs[haltsState](HaltsStateKind)
	_ = corestore.StoredAs[borrowFeesState](borrowFeesStateKind)
	_ = corestore.StoredAs[borrowInventoryState](borrowInventoryStateKind)
)

// unchangedSaveEvery is how often the borrow inventory is saved, whatever it
// says. The halts wait as long in their save rule when they say nothing new, so
// the saved copy shows they were being read.
const unchangedSaveEvery = 15 * time.Minute

type regSHOState struct {
	Version int         `json:"version"`
	Entry   RegSHOEntry `json:"entry"`
}

type haltsState struct {
	Version int        `json:"version"`
	Entry   HaltsEntry `json:"entry"`
}

type borrowFeesStateV1 struct {
	Version int            `json:"version"`
	Entry   BorrowFeeEntry `json:"entry"`
}

type borrowFeesState struct {
	Dates       []BorrowFeeDate   `json:"dates,omitempty"`
	Version     int               `json:"version"`
	LastGood    *BorrowFeeEntry   `json:"last_good,omitempty"`
	LastAttempt *borrowFeeAttempt `json:"last_attempt,omitempty"`
}

type borrowFeeAttempt struct {
	Outcome     string             `json:"outcome"`
	AttemptedAt time.Time          `json:"attempted_at"`
	CompletedAt time.Time          `json:"completed_at"`
	NextAttempt *time.Time         `json:"next_attempt,omitempty"`
	Failure     *rpc.SourceFailure `json:"failure,omitempty"`
}

const (
	borrowFeeOutcomeSuccess = "success"
	borrowFeeOutcomeFailure = "failure"
)

type borrowInventoryState struct {
	Version    int                              `json:"version"`
	ObservedAt time.Time                        `json:"observed_at"`
	Records    map[string]borrowInventoryRecord `json:"records"`
}

type borrowInventoryRecord struct {
	Symbol          string    `json:"symbol"`
	ShortableShares int64     `json:"shortable_shares"`
	AsOf            time.Time `json:"as_of"`
	DataType        string    `json:"data_type,omitempty"`
	Delayed         bool      `json:"delayed,omitempty"`
}

// UseCoreStore atomically swaps the cache projection to daemon.db. Every
// existing document is decoded and validated before any in-memory value or
// authority pointer changes. Borrow-fee retry/failure state is durable source
// evidence; only the other sources' retry state and negative-absence cache are
// intentionally reset.
func (c *Cache) UseCoreStore(store *corestore.Store) error {
	if c == nil {
		return errors.New("market events: nil cache")
	}
	if store == nil {
		return errors.New("market events: nil corestore")
	}
	regSHO, err := loadRegSHO(store)
	if err != nil {
		return err
	}
	halts, err := loadHalts(store)
	if err != nil {
		return err
	}
	if err := validateStoredBorrowInventory(store); err != nil {
		return err
	}
	borrowFees, borrowFeesRevision, err := loadBorrowFees(store, c.now().UTC())
	if err != nil {
		return err
	}
	loadedAt := c.now().UTC()
	// A list fetched after now is left by a clock set back. It is dropped, or
	// it would count as current until the clock has caught up.
	listsFromFuture := 0
	if regSHO.FetchedAt.After(loadedAt) {
		regSHO, listsFromFuture = RegSHOEntry{}, listsFromFuture+1
	}
	if halts.FetchedAt.After(loadedAt) {
		halts, listsFromFuture = HaltsEntry{}, listsFromFuture+1
	}
	feeRates, feeRateRevision, feesFromFuture, err := loadFeeRateState(store, loadedAt)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.authority = store
	c.regSHO = regSHO
	c.halts = halts
	c.feesFromFuture, c.listsFromFuture = feesFromFuture, listsFromFuture
	c.borrowFees = borrowFeeLastGood(borrowFees)
	c.borrowingDates = mergeBorrowFeeDates(borrowFees.Dates, c.borrowFees)
	c.borrowFeesLastAttempt = cloneBorrowFeeAttempt(borrowFees.LastAttempt)
	c.borrowFeesRevision = borrowFeesRevision
	c.borrowFeesHeld = false
	c.borrowFeeFallback = feeRates
	c.borrowFeeFallbackRevision = feeRateRevision
	c.borrowFeeFallbackLoadedAt = loadedAt
	c.borrowFeeFallbackCurrent = map[string]ibkrlib.HistoricalSessionBinding{}
	c.shortableAbsent = nil
	c.regSHOFailedAt = time.Time{}
	c.haltsFailedAt = time.Time{}
	c.mu.Unlock()
	return nil
}

// FromFuture counts what UseCoreStore dropped because it is dated after the
// clock: the contracts whose fee read was, and the exchange lists.
func (c *Cache) FromFuture() (fees, lists int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.feesFromFuture, c.listsFromFuture
}

// BorrowFeeReceiptAt returns the newest borrow-fee source clock the durable
// authorities prove: the bulk file's last-good as-of or the newest retained
// TWS fee-rate record. Zero means neither has ever recorded a success.
func (c *Cache) BorrowFeeReceiptAt() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	var latest time.Time
	if len(c.borrowFees.Symbols) > 0 {
		latest = c.borrowFees.AsOf
	}
	for _, record := range c.borrowFeeFallback.LastGood {
		if record.AsOf.After(latest) {
			latest = record.AsOf
		}
	}
	return latest.UTC()
}

func loadRegSHO(store *corestore.Store) (RegSHOEntry, error) {
	raw, ok, err := stateio.LoadMarketState(store, regSHOScope, regSHOStateKind)
	if err != nil || !ok {
		return RegSHOEntry{}, err
	}
	var state regSHOState
	if err := json.Unmarshal(raw, &state); err != nil {
		return RegSHOEntry{}, fmt.Errorf("decode Reg SHO authority: %w", err)
	}
	if state.Version != stateVersion {
		return RegSHOEntry{}, fmt.Errorf("invalid Reg SHO authority version %d", state.Version)
	}
	if err := validateRegSHOEntry(state.Entry); err != nil {
		return RegSHOEntry{}, fmt.Errorf("validate Reg SHO authority: %w", err)
	}
	return cloneRegSHOEntry(state.Entry), nil
}

func loadHalts(store *corestore.Store) (HaltsEntry, error) {
	raw, ok, err := stateio.LoadMarketState(store, haltsScope, HaltsStateKind)
	if err != nil || !ok {
		return HaltsEntry{}, err
	}
	var state haltsState
	if err := json.Unmarshal(raw, &state); err != nil {
		return HaltsEntry{}, fmt.Errorf("decode trading-halts authority: %w", err)
	}
	if state.Version != stateVersion {
		return HaltsEntry{}, fmt.Errorf("invalid trading-halts authority version %d", state.Version)
	}
	if err := validateHaltsEntry(state.Entry); err != nil {
		return HaltsEntry{}, fmt.Errorf("validate trading-halts authority: %w", err)
	}
	return cloneHaltsEntry(state.Entry), nil
}

func loadBorrowFees(store *corestore.Store, now time.Time) (borrowFeesState, int64, error) {
	for range stateio.MarketAuthorityWriteAttempts {
		doc, ok, err := store.GetStateDocument(context.Background(), borrowFeesScope, borrowFeesStateKind)
		if err != nil {
			return borrowFeesState{}, 0, err
		}
		if !ok {
			return borrowFeesState{Version: borrowFeesStateVersion}, 0, nil
		}
		var header struct {
			Version int `json:"version"`
		}
		if err := json.Unmarshal(doc.JSON, &header); err != nil {
			return borrowFeesState{}, 0, fmt.Errorf("decode borrow-fees authority header: %w", err)
		}
		switch header.Version {
		case stateVersion:
			var legacy borrowFeesStateV1
			if err := stateio.DecodeStrictJSON(doc.JSON, &legacy); err != nil {
				return borrowFeesState{}, 0, fmt.Errorf("decode borrow-fees v1 authority: %w", err)
			}
			if err := validateBorrowFeeEntry(legacy.Entry); err != nil {
				return borrowFeesState{}, 0, fmt.Errorf("validate borrow-fees v1 authority: %w", err)
			}
			if borrowFeeEntryUsesV3Fields(&legacy.Entry) {
				return borrowFeesState{}, 0, errors.New("validate borrow-fees v1 authority: carries version 3 fields")
			}
			entry := cloneBorrowFeeEntry(legacy.Entry)
			state := borrowFeesState{Version: borrowFeesStateVersion, LastGood: &entry}
			raw, err := json.Marshal(state)
			if err != nil {
				return borrowFeesState{}, 0, fmt.Errorf("encode borrow-fees v2 migration: %w", err)
			}
			saved, err := store.SaveStateDocument(context.Background(), now, corestore.StateDocumentCAS{
				ScopeKey: borrowFeesScope, Kind: borrowFeesStateKind,
				ExpectedRevision: doc.Revision, JSON: raw,
			})
			if errors.Is(err, corestore.ErrRevisionConflict) {
				continue
			}
			if err != nil {
				return borrowFeesState{}, 0, fmt.Errorf("migrate borrow-fees authority: %w", err)
			}
			return cloneBorrowFeesState(state), saved.Revision, nil
		case borrowFeesStateVersionV2, borrowFeesStateVersionV3, borrowFeesStateVersion:
			var state borrowFeesState
			if err := stateio.DecodeStrictJSON(doc.JSON, &state); err != nil {
				return borrowFeesState{}, 0, fmt.Errorf("decode borrow-fees v%d authority: %w", header.Version, err)
			}
			if state.Version < borrowFeesStateVersion && len(state.Dates) > 0 {
				return borrowFeesState{}, 0, errors.New("legacy borrow fees carry version 4 history")
			}
			if state.Version == borrowFeesStateVersionV2 {
				if borrowFeeEntryUsesV3Fields(state.LastGood) {
					return borrowFeesState{}, 0, errors.New("validate borrow-fees v2 authority: carries version 3 fields")
				}
			}
			state.Version = borrowFeesStateVersion
			if err := validateBorrowFeesState(state); err != nil {
				return borrowFeesState{}, 0, fmt.Errorf("validate borrow-fees v%d authority: %w", header.Version, err)
			}
			return cloneBorrowFeesState(state), doc.Revision, nil
		default:
			return borrowFeesState{}, 0, fmt.Errorf("invalid borrow-fees authority version %d", header.Version)
		}
	}
	return borrowFeesState{}, 0, fmt.Errorf("migrate borrow-fees authority: %w after %d attempts", corestore.ErrRevisionConflict, stateio.MarketAuthorityWriteAttempts)
}

func validateStoredBorrowInventory(store *corestore.Store) error {
	raw, ok, err := stateio.LoadMarketState(store, borrowInventoryScope, borrowInventoryStateKind)
	if err != nil || !ok {
		return err
	}
	var state borrowInventoryState
	if err := json.Unmarshal(raw, &state); err != nil {
		return fmt.Errorf("decode borrow-inventory authority: %w", err)
	}
	if err := validateBorrowInventoryState(state); err != nil {
		return fmt.Errorf("validate borrow-inventory authority: %w", err)
	}
	return nil
}

func (c *Cache) persistRegSHO(ctx context.Context, entry RegSHOEntry) error {
	if c.authority == nil {
		return nil
	}
	if err := validateRegSHOEntry(entry); err != nil {
		return err
	}
	state := regSHOState{Version: stateVersion, Entry: cloneRegSHOEntry(entry)}
	return saveState(ctx, c.authority, regSHOScope, regSHOStateKind, regSHOSource, regSHOObservationKind, entry.FetchedAt, state, len(entry.Symbols), entry.SourceURL)
}

func (c *Cache) persistHalts(ctx context.Context, entry HaltsEntry) error {
	if c.authority == nil {
		return nil
	}
	if err := validateHaltsEntry(entry); err != nil {
		return err
	}
	entry = normalizeHaltsEntry(entry)
	state := haltsState{Version: stateVersion, Entry: entry}
	return saveState(ctx, c.authority, haltsScope, HaltsStateKind, haltsSource, haltsObservationKind, entry.FetchedAt, state, len(entry.Records), entry.SourceURL)
}

func (c *Cache) persistBorrowFeeSuccess(ctx context.Context, entry BorrowFeeEntry, attemptedAt, completedAt time.Time) error {
	if err := validateBorrowFeeEntry(entry); err != nil {
		return err
	}
	attempt := borrowFeeAttempt{
		Outcome: borrowFeeOutcomeSuccess, AttemptedAt: attemptedAt, CompletedAt: completedAt,
	}
	if err := c.persistBorrowFeeState(ctx, c.now().UTC(), entry, attempt); err != nil {
		return err
	}
	c.mu.Lock()
	c.borrowFees = cloneBorrowFeeEntry(entry)
	c.borrowingDates = mergeBorrowFeeDates(c.borrowingDates, entry)
	c.borrowFeesLastAttempt = cloneBorrowFeeAttempt(&attempt)
	c.mu.Unlock()
	return nil
}

func (c *Cache) persistBorrowFeeFailure(ctx context.Context, cached BorrowFeeEntry, attempt borrowFeeAttempt) error {
	if err := c.persistBorrowFeeState(ctx, c.now().UTC(), cached, attempt); err != nil {
		return err
	}
	c.mu.Lock()
	c.borrowFeesLastAttempt = cloneBorrowFeeAttempt(&attempt)
	c.mu.Unlock()
	return nil
}

// persistBorrowFeeState saves the fees under their save rule, and remembers
// whether the store holds them back. A lastGood without symbols is none. A zero
// at writes them at once. The caller has the refresh gate and not c.mu, which
// readers of the dates wait for.
func (c *Cache) persistBorrowFeeState(ctx context.Context, at time.Time, lastGood BorrowFeeEntry, attempt borrowFeeAttempt) error {
	c.mu.Lock()
	dates := cloneBorrowFeeDates(c.borrowingDates)
	c.mu.Unlock()
	if attempt.Outcome == borrowFeeOutcomeSuccess {
		dates = mergeBorrowFeeDates(dates, lastGood)
	}
	state := borrowFeesState{Version: borrowFeesStateVersion, LastAttempt: cloneBorrowFeeAttempt(&attempt), Dates: dates}
	if len(lastGood.Symbols) > 0 {
		state.LastGood = &lastGood
	}
	if err := validateBorrowFeesState(state); err != nil {
		return err
	}
	c.mu.Lock()
	store := c.authority
	revision := c.borrowFeesRevision
	c.mu.Unlock()
	if store == nil {
		return nil
	}
	statePayload, err := json.Marshal(state)
	if err != nil {
		return err
	}
	saved, err := store.SaveStateDocument(ctx, at, corestore.StateDocumentCAS{
		ScopeKey: borrowFeesScope, Kind: borrowFeesStateKind,
		ExpectedRevision: revision, JSON: statePayload,
	})
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.borrowFeesRevision = saved.Revision
	c.borrowFeesHeld = saved.JSON == nil
	c.mu.Unlock()
	return nil
}

func (c *Cache) persistBorrowInventory(ctx context.Context, observedAt time.Time, records map[string]borrowInventoryRecord) error {
	if c.authority == nil || len(records) == 0 {
		return nil
	}
	state := borrowInventoryState{Version: stateVersion, ObservedAt: observedAt, Records: records}
	if err := validateBorrowInventoryState(state); err != nil {
		return err
	}
	return saveState(ctx, c.authority, borrowInventoryScope, borrowInventoryStateKind, borrowInventorySource, borrowInventoryObservationKind, observedAt, state, len(records), "IBKR generic tick 236")
}

func saveState(ctx context.Context, store *corestore.Store, scope, stateKind, source, observationKind string, observedAt time.Time, value any, records int, sourceURL string) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	metadata, err := json.Marshal(struct {
		Version   int    `json:"version"`
		Records   int    `json:"records"`
		SourceURL string `json:"source_url,omitempty"`
	}{stateVersion, records, sourceURL})
	if err != nil {
		return err
	}
	return stateio.SaveMarketStateContext(ctx, store, scope, stateKind, corestore.ObservationInput{
		ScopeKey: scope, Source: source, Kind: observationKind,
		ObservedAt: observedAt, ContentType: "application/json",
		Payload: payload, MetadataJSON: metadata, DecisionEligible: true,
	})
}

func validateRegSHOEntry(entry RegSHOEntry) error {
	if entry.FetchedAt.IsZero() || entry.AsOf.IsZero() || strings.TrimSpace(entry.SourceURL) == "" || entry.Symbols == nil {
		return errors.New("invalid Reg SHO envelope")
	}
	for key, row := range entry.Symbols {
		if key == "" || key != wording.Code(key) || row.Symbol != key {
			return fmt.Errorf("invalid Reg SHO row %q", key)
		}
	}
	return nil
}

func validateHaltsEntry(entry HaltsEntry) error {
	if entry.FetchedAt.IsZero() || entry.AsOf.IsZero() || strings.TrimSpace(entry.SourceURL) == "" || entry.Records == nil {
		return errors.New("invalid trading-halts envelope")
	}
	for i, row := range entry.Records {
		if row.Symbol == "" || row.Symbol != wording.Code(row.Symbol) || row.HaltedAt.IsZero() || strings.TrimSpace(row.ReasonCode) == "" {
			return fmt.Errorf("invalid trading-halts row %d", i)
		}
	}
	return nil
}

func validateBorrowFeeEntry(entry BorrowFeeEntry) error {
	if entry.FetchedAt.IsZero() || entry.AsOf.IsZero() || strings.TrimSpace(entry.SourceURL) == "" || len(entry.Symbols) == 0 || entry.SkippedRows < 0 {
		return errors.New("invalid borrow-fees envelope")
	}
	for key, row := range entry.Symbols {
		if key == "" || key != wording.Code(key) || row.Symbol != key || row.Available < 0 ||
			(row.FeeRateUnpublished && row.FeeRate != 0) || (row.RebateRateUnpublished && row.RebateRate != 0) {
			return fmt.Errorf("invalid borrow-fees row %q", key)
		}
	}
	return nil
}

func borrowFeeEntryUsesV3Fields(entry *BorrowFeeEntry) bool {
	if entry == nil {
		return false
	}
	if entry.SkippedRows != 0 {
		return true
	}
	for _, row := range entry.Symbols {
		if row.AvailableLowerBound || row.FeeRateUnpublished || row.RebateRateUnpublished {
			return true
		}
	}
	return false
}

func validateBorrowFeesState(state borrowFeesState) error {
	if err := validateBorrowFeeDates(state.Dates); err != nil {
		return err
	}
	if state.Version != borrowFeesStateVersion {
		return fmt.Errorf("invalid borrow-fees state version %d", state.Version)
	}
	if state.LastGood != nil {
		if err := validateBorrowFeeEntry(*state.LastGood); err != nil {
			return err
		}
	}
	if state.LastAttempt == nil {
		return nil
	}
	attempt := state.LastAttempt
	if attempt.AttemptedAt.IsZero() || attempt.CompletedAt.IsZero() || attempt.CompletedAt.Before(attempt.AttemptedAt) {
		return errors.New("invalid borrow-fee attempt timestamps")
	}
	switch attempt.Outcome {
	case borrowFeeOutcomeSuccess:
		if state.LastGood == nil || attempt.Failure != nil || attempt.NextAttempt != nil {
			return errors.New("invalid successful borrow-fee attempt")
		}
	case borrowFeeOutcomeFailure:
		if attempt.Failure == nil || attempt.NextAttempt == nil || !attempt.NextAttempt.After(attempt.CompletedAt) {
			return errors.New("invalid failed borrow-fee attempt")
		}
		if err := validateBorrowFeeSourceFailure(*attempt.Failure); err != nil {
			return err
		}
	default:
		return fmt.Errorf("invalid borrow-fee attempt outcome %q", attempt.Outcome)
	}
	return nil
}

func borrowFeeLastGood(state borrowFeesState) BorrowFeeEntry {
	if state.LastGood == nil {
		return BorrowFeeEntry{}
	}
	return cloneBorrowFeeEntry(*state.LastGood)
}

func cloneBorrowFeesState(in borrowFeesState) borrowFeesState {
	return borrowFeesState{
		Dates: cloneBorrowFeeDates(in.Dates), Version: in.Version, LastGood: cloneBorrowFeeEntryPtr(in.LastGood), LastAttempt: cloneBorrowFeeAttempt(in.LastAttempt),
	}
}

func cloneBorrowFeeEntryPtr(in *BorrowFeeEntry) *BorrowFeeEntry {
	if in == nil {
		return nil
	}
	out := cloneBorrowFeeEntry(*in)
	return &out
}

func cloneBorrowFeeAttempt(in *borrowFeeAttempt) *borrowFeeAttempt {
	if in == nil {
		return nil
	}
	out := *in
	if in.NextAttempt != nil {
		next := *in.NextAttempt
		out.NextAttempt = &next
	}
	if in.Failure != nil {
		failure := *in.Failure
		out.Failure = &failure
	}
	return &out
}

func validateBorrowInventoryState(state borrowInventoryState) error {
	if state.Version != stateVersion || state.ObservedAt.IsZero() || len(state.Records) == 0 {
		return errors.New("invalid borrow-inventory envelope")
	}
	for key, row := range state.Records {
		if key == "" || key != wording.Code(key) || row.Symbol != key || row.ShortableShares < 0 || row.AsOf.IsZero() {
			return fmt.Errorf("invalid borrow-inventory row %q", key)
		}
	}
	return nil
}

func normalizeHaltsEntry(entry HaltsEntry) HaltsEntry {
	entry = cloneHaltsEntry(entry)
	slices.SortFunc(entry.Records, func(a, b haltRecord) int {
		if c := strings.Compare(a.Symbol, b.Symbol); c != 0 {
			return c
		}
		if c := a.HaltedAt.Compare(b.HaltedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ReasonCode, b.ReasonCode)
	})
	return entry
}
