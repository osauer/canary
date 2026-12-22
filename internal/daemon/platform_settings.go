// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v4/internal/chainrec"
	"github.com/osauer/canary/v4/internal/config"
	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
)

type platformSettingsStore struct {
	path     string // legacy importer/test helper only; live daemon binds core
	core     *corestore.Store
	revision int64
	mu       sync.RWMutex
	data     platformSettingsData
}

// Persisted shape versions of the platform-settings state document. Version 1
// spelled the portfolio-stress journal preference "canary"; version 2 spells it
// "stress"; versions 3 to 6 each add a block (display, cash sweep, the TWS
// order control, the option-chain recorder). Runtime preferences live in
// daemon.db and change without a restart, so an installed daemon.db may still
// hold an older document: every decode goes through
// platformSettingsDocument.upgrade, which carries the stored values into the
// current shape, and the next settings write persists it at the current
// version.
const (
	platformSettingsDocVersion          = 6
	platformSettingsDocVersionTWS       = 5
	platformSettingsDocVersionCashSweep = 4
	platformSettingsDocVersionDisplay   = 3
	platformSettingsDocVersionStress    = 2
	platformSettingsDocVersionCanary    = 1
)

type platformSettingsData struct {
	Version                  int                           `json:"version"`
	TradingControlGeneration uint64                        `json:"trading_control_generation"`
	Display                  platformDisplaySettingsData   `json:"display"`
	CashSweep                platformCashSweepSettingsData `json:"cash_sweep"`
	Features                 platformFeatureSettingsData   `json:"features"`
	Trading                  platformTradingSettingsData   `json:"trading"`
	Regime                   platformRegimeSettingsData    `json:"regime"`
	Stress                   platformStressSettingsData    `json:"stress"`
	History                  platformHistorySettingsData   `json:"history"`
	// Chains is the v6 option-chain recorder block.
	Chains platformChainsSettingsData `json:"chains"`
}

// platformChainsSettingsData holds the option-chain recorder's preferences
// (the chainrec package doc). Enabled nil runs and false is the owner's off
// switch; Symbols nil is the default research list, an empty list records
// held option underlyings and declared chains only.
type platformChainsSettingsData struct {
	Recorder platformChainRecorderSettingsData `json:"recorder"`
}

type platformChainRecorderSettingsData struct {
	Enabled *bool     `json:"enabled,omitempty"`
	Symbols *[]string `json:"symbols,omitempty"`
}

// platformSettingsDocument is the decode shape of a persisted settings
// document: the current fields plus version 1's "canary" spelling of Stress.
// The legacy field lives here rather than on platformSettingsData so the stored
// shape never carries a transitional field — and so the strict cutover decoder
// still accepts a pre-rename file instead of rejecting "canary" as unknown.
type platformSettingsDocument struct {
	platformSettingsData
	LegacyCanary *platformStressSettingsData `json:"canary,omitempty"`
}

// platformSettingsDocumentV1 is the complete persisted version-1 shape.
// Keeping it separate from platformSettingsData is what makes the spelling
// boundary enforceable: a v1 document cannot smuggle in "stress", and a v2
// document cannot retain "canary".
type platformSettingsDocumentV1 struct {
	Version                  int                           `json:"version,omitempty"`
	TradingControlGeneration uint64                        `json:"trading_control_generation"`
	Features                 platformFeatureSettingsData   `json:"features"`
	Trading                  platformTradingSettingsDataV4 `json:"trading"`
	Regime                   platformRegimeSettingsData    `json:"regime"`
	Canary                   *platformStressSettingsData   `json:"canary,omitempty"`
	History                  platformHistorySettingsData   `json:"history"`
}

// platformSettingsDocumentV2 is the complete persisted version-2 shape. The
// v3 display block is added only after this strict decode succeeds, so a new
// preference cannot be mistaken for an old document during rollback.
type platformSettingsDocumentV2 struct {
	Version                  int                           `json:"version"`
	TradingControlGeneration uint64                        `json:"trading_control_generation"`
	Features                 platformFeatureSettingsData   `json:"features"`
	Trading                  platformTradingSettingsDataV4 `json:"trading"`
	Regime                   platformRegimeSettingsData    `json:"regime"`
	Stress                   platformStressSettingsData    `json:"stress"`
	History                  platformHistorySettingsData   `json:"history"`
}

// platformSettingsDocumentV3 keeps new preference fields out of the strict old decoder.
type platformSettingsDocumentV3 struct {
	Version                  int                           `json:"version"`
	TradingControlGeneration uint64                        `json:"trading_control_generation"`
	Display                  platformDisplaySettingsData   `json:"display"`
	Features                 platformFeatureSettingsData   `json:"features"`
	Trading                  platformTradingSettingsDataV4 `json:"trading"`
	Regime                   platformRegimeSettingsData    `json:"regime"`
	Stress                   platformStressSettingsData    `json:"stress"`
	History                  platformHistorySettingsData   `json:"history"`
}

// platformSettingsDocumentV4 is the complete persisted version-4 shape: the
// cash-sweep block, and a trading block without the v5 TWS order control.
type platformSettingsDocumentV4 struct {
	Version                  int                           `json:"version"`
	TradingControlGeneration uint64                        `json:"trading_control_generation"`
	Display                  platformDisplaySettingsData   `json:"display"`
	CashSweep                platformCashSweepSettingsData `json:"cash_sweep"`
	Features                 platformFeatureSettingsData   `json:"features"`
	Trading                  platformTradingSettingsDataV4 `json:"trading"`
	Regime                   platformRegimeSettingsData    `json:"regime"`
	Stress                   platformStressSettingsData    `json:"stress"`
	History                  platformHistorySettingsData   `json:"history"`
}

// platformSettingsDocumentV5 is the complete persisted version-5 shape, before
// the option-chain recorder block.
type platformSettingsDocumentV5 struct {
	Version                  int                           `json:"version"`
	TradingControlGeneration uint64                        `json:"trading_control_generation"`
	Display                  platformDisplaySettingsData   `json:"display"`
	CashSweep                platformCashSweepSettingsData `json:"cash_sweep"`
	Features                 platformFeatureSettingsData   `json:"features"`
	Trading                  platformTradingSettingsData   `json:"trading"`
	Regime                   platformRegimeSettingsData    `json:"regime"`
	Stress                   platformStressSettingsData    `json:"stress"`
	History                  platformHistorySettingsData   `json:"history"`
}

type platformCashSweepSettingsData struct {
	CurrencyPriority *string `json:"currency_priority,omitempty"`
}

// UnmarshalJSON decodes through the version-specific shapes
// (decodePlatformSettingsDocument), for the legacy file and daemon.db reads
// alike. A plain strict decode against the transitional union above would
// still accept both spellings in one document.
func (d *platformSettingsDocument) UnmarshalJSON(raw []byte) error {
	doc, err := decodePlatformSettingsDocument(raw)
	if err != nil {
		return err
	}
	*d = doc
	return nil
}

// upgrade returns the runtime value for a decoded document. A document with no
// version at all predates versioning and is read as version 1, whose authority
// for the portfolio-stress journal preference is its "canary" object: that
// value is carried over verbatim, so an operator who disabled the journal
// before the rename stays disabled after it. An unknown version is refused
// rather than guessed.
func (d platformSettingsDocument) upgrade() (platformSettingsData, error) {
	data := d.platformSettingsData
	if data.Version == 0 {
		data.Version = platformSettingsDocVersionCanary
	}
	switch data.Version {
	case platformSettingsDocVersionCanary:
		if d.LegacyCanary != nil {
			data.Stress = *d.LegacyCanary
		}
		data.Version = platformSettingsDocVersionStress
		fallthrough
	case platformSettingsDocVersionStress, platformSettingsDocVersionDisplay, platformSettingsDocVersionCashSweep, platformSettingsDocVersionTWS:
		data.Version = platformSettingsDocVersion
	case platformSettingsDocVersion:
	default:
		return platformSettingsData{}, fmt.Errorf("unsupported version %d", data.Version)
	}
	return data, nil
}

func decodePlatformSettingsDocument(raw []byte) (platformSettingsDocument, error) {
	var fields map[string]json.RawMessage
	if err := decodeStrictPlatformSettingsJSON(raw, &fields); err != nil {
		return platformSettingsDocument{}, err
	}
	if fields == nil {
		return platformSettingsDocument{}, errors.New("platform settings document must be an object")
	}

	version := platformSettingsDocVersionCanary
	versionRaw, versioned := fields["version"]
	if versioned {
		if bytes.Equal(bytes.TrimSpace(versionRaw), []byte("null")) {
			return platformSettingsDocument{}, errors.New("platform settings version must be an integer")
		}
		if err := json.Unmarshal(versionRaw, &version); err != nil {
			return platformSettingsDocument{}, fmt.Errorf("decode platform settings version: %w", err)
		}
	}

	switch version {
	case platformSettingsDocVersionCanary:
		var legacy platformSettingsDocumentV1
		if err := decodeStrictPlatformSettingsJSON(raw, &legacy); err != nil {
			return platformSettingsDocument{}, err
		}
		if versioned && legacy.Version != platformSettingsDocVersionCanary {
			return platformSettingsDocument{}, fmt.Errorf("unsupported version %d", legacy.Version)
		}
		return platformSettingsDocument{
			Version:                  legacy.Version,
			TradingControlGeneration: legacy.TradingControlGeneration,
			Features:                 legacy.Features,
			Trading:                  legacy.Trading.upgrade(),
			Regime:                   legacy.Regime,
			History:                  legacy.History,
			LegacyCanary:             legacy.Canary,
		}, nil
	case platformSettingsDocVersionStress:
		var prior platformSettingsDocumentV2
		if err := decodeStrictPlatformSettingsJSON(raw, &prior); err != nil {
			return platformSettingsDocument{}, err
		}
		if prior.Version != platformSettingsDocVersionStress {
			return platformSettingsDocument{}, fmt.Errorf("unsupported version %d", prior.Version)
		}
		return platformSettingsDocument{
			Version:                  prior.Version,
			TradingControlGeneration: prior.TradingControlGeneration,
			Features:                 prior.Features,
			Trading:                  prior.Trading.upgrade(),
			Regime:                   prior.Regime,
			Stress:                   prior.Stress,
			History:                  prior.History}, nil
	case platformSettingsDocVersionDisplay:
		var prior platformSettingsDocumentV3
		if err := decodeStrictPlatformSettingsJSON(raw, &prior); err != nil {
			return platformSettingsDocument{}, err
		}
		return platformSettingsDocument{Version: prior.Version, TradingControlGeneration: prior.TradingControlGeneration,
			Display: prior.Display, Features: prior.Features, Trading: prior.Trading.upgrade(), Regime: prior.Regime, Stress: prior.Stress, History: prior.History}, nil
	case platformSettingsDocVersionCashSweep:
		var prior platformSettingsDocumentV4
		if err := decodeStrictPlatformSettingsJSON(raw, &prior); err != nil {
			return platformSettingsDocument{}, err
		}
		if prior.Version != platformSettingsDocVersionCashSweep {
			return platformSettingsDocument{}, fmt.Errorf("unsupported version %d", prior.Version)
		}
		return platformSettingsDocument{Version: prior.Version, TradingControlGeneration: prior.TradingControlGeneration,
			Display: prior.Display, CashSweep: prior.CashSweep, Features: prior.Features, Trading: prior.Trading.upgrade(),
			Regime: prior.Regime, Stress: prior.Stress, History: prior.History}, nil
	case platformSettingsDocVersionTWS:
		var prior platformSettingsDocumentV5
		if err := decodeStrictPlatformSettingsJSON(raw, &prior); err != nil {
			return platformSettingsDocument{}, err
		}
		if prior.Version != platformSettingsDocVersionTWS {
			return platformSettingsDocument{}, fmt.Errorf("unsupported version %d", prior.Version)
		}
		return platformSettingsDocument{Version: prior.Version,
			TradingControlGeneration: prior.TradingControlGeneration, Display: prior.Display, CashSweep: prior.CashSweep,
			Features: prior.Features, Trading: prior.Trading, Regime: prior.Regime, Stress: prior.Stress, History: prior.History}, nil
	case platformSettingsDocVersion:
		var current platformSettingsData
		if err := decodeStrictPlatformSettingsJSON(raw, &current); err != nil {
			return platformSettingsDocument{}, err
		}
		if current.Version != platformSettingsDocVersion {
			return platformSettingsDocument{}, fmt.Errorf("unsupported version %d", current.Version)
		}
		return platformSettingsDocument{platformSettingsData: current}, nil
	default:
		return platformSettingsDocument{}, fmt.Errorf("unsupported version %d", version)
	}
}

func decodeStrictPlatformSettingsJSON(raw []byte, dst any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("platform settings document contains trailing JSON")
		}
		return fmt.Errorf("platform settings document contains trailing JSON: %w", err)
	}
	return nil
}

// decodePlatformSettings decodes one persisted settings document and upgrades
// it to the current version.
func decodePlatformSettings(raw []byte) (platformSettingsData, error) {
	var doc platformSettingsDocument
	if err := doc.UnmarshalJSON(raw); err != nil {
		return platformSettingsData{}, err
	}
	return doc.upgrade()
}

type platformSettingsUpdateEventV1 struct {
	Version                     int                        `json:"version"`
	Keys                        []string                   `json:"keys"`
	Before                      map[string]json.RawMessage `json:"before"`
	After                       map[string]json.RawMessage `json:"after"`
	ExpectedRevision            int64                      `json:"expected_revision"`
	NewRevision                 int64                      `json:"new_revision"`
	OldTradingControlGeneration uint64                     `json:"old_trading_control_generation"`
	NewTradingControlGeneration uint64                     `json:"new_trading_control_generation"`
}

type platformDisplaySettingsData struct {
	DateFormat *string `json:"date_format,omitempty"`
}

type platformRegimeSettingsData struct {
	Journal platformRegimeJournalSettingsData `json:"journal"`
}

type platformRegimeJournalSettingsData struct {
	Enabled *bool `json:"enabled,omitempty"`
}

type platformStressSettingsData struct {
	Journal platformStressJournalSettingsData `json:"journal"`
}

type platformStressJournalSettingsData struct {
	Enabled *bool `json:"enabled,omitempty"`
}

type platformHistorySettingsData struct {
	Rotation platformHistoryRotationSettingsData `json:"rotation"`
}

type platformHistoryRotationSettingsData struct {
	Enabled *bool `json:"enabled,omitempty"`
	// KeepRawMonths >= 1; nil restores the built-in default of 2.
	KeepRawMonths *int `json:"keep_raw_months,omitempty"`
}

type platformFeatureSettingsData struct {
	StockProtection platformStockProtectionSettingsData `json:"stock_protection"`
	Rulebook        platformRulebookSettingsData        `json:"rulebook"`
}

// UnmarshalJSON accepts the retired purge_restore preference so v2 settings
// documents remain upgradeable. The field is deliberately discarded and is
// therefore absent from every subsequent write.
func (d *platformFeatureSettingsData) UnmarshalJSON(raw []byte) error {
	var stored struct {
		StockProtection platformStockProtectionSettingsData `json:"stock_protection"`
		Rulebook        platformRulebookSettingsData        `json:"rulebook"`
		PurgeRestore    json.RawMessage                     `json:"purge_restore,omitempty"`
	}
	if err := decodeStrictPlatformSettingsJSON(raw, &stored); err != nil {
		return err
	}
	d.StockProtection = stored.StockProtection
	d.Rulebook = stored.Rulebook
	return nil
}

type platformRulebookSettingsData struct {
	Enabled *bool `json:"enabled,omitempty"`
	// EarningsOverrides maps SYMBOL → "YYYY-MM-DD" or "YYYY-MM-DDTamc"/
	// "Tbmo"; overrides are authoritative over fetched dates (rules 6-8).
	EarningsOverrides map[string]string `json:"earnings_overrides,omitempty"`
}

type platformStockProtectionSettingsData struct {
	Enabled *bool `json:"enabled,omitempty"`
}

type platformTradingSettingsData struct {
	// The four limit overrides are retired: the order limits are read from
	// risk-policy.toml [order_limits] only. A stored value still decodes so
	// an old document loads, and is never read for a decision.
	MaxNotional           *float64 `json:"max_notional,omitempty"`
	MaxOptionContracts    *int     `json:"max_option_contracts,omitempty"`
	AllowStockShort       *bool    `json:"allow_stock_short,omitempty"`
	AllowOptionSellToOpen *bool    `json:"allow_option_sell_to_open,omitempty"`
	// Freeze is the runtime trading brake: true blocks every new broker
	// write (place/modify/proposals) via
	// brokerWriteAuthorization while cancels stay allowed. Unlike the
	// retired limits above it is live: tradingFrozen reads it alone and
	// brokerAuthorization adds its blocker whatever the trading mode — a
	// brake must engage even when order entry is otherwise misconfigured.
	Freeze *bool `json:"freeze,omitempty"`
	// TWSOrderControl is the v5 switch for reaching orders placed by hand in
	// TWS over a separate client-0 connection, and the paper proof the daemon
	// records.
	TWSOrderControl platformTWSOrderControlSettingsData `json:"tws_order_control"`
}

// platformTradingSettingsDataV4 is the trading block as versions 1 to 4
// persisted it, before the TWS order control.
type platformTradingSettingsDataV4 struct {
	MaxNotional           *float64 `json:"max_notional,omitempty"`
	MaxOptionContracts    *int     `json:"max_option_contracts,omitempty"`
	AllowStockShort       *bool    `json:"allow_stock_short,omitempty"`
	AllowOptionSellToOpen *bool    `json:"allow_option_sell_to_open,omitempty"`
	Freeze                *bool    `json:"freeze,omitempty"`
}

func (d platformTradingSettingsDataV4) upgrade() platformTradingSettingsData {
	return platformTradingSettingsData{MaxNotional: d.MaxNotional, MaxOptionContracts: d.MaxOptionContracts,
		AllowStockShort: d.AllowStockShort, AllowOptionSellToOpen: d.AllowOptionSellToOpen, Freeze: d.Freeze}
}

// platformTWSOrderControlSettingsData is the TWS order-control switch and
// proof. Enabled nil or false is off. PaperProvenAt is written by the daemon
// only, when a control action on the paper account ends confirmed or
// pending; a patch cannot set it.
type platformTWSOrderControlSettingsData struct {
	Enabled       *bool      `json:"enabled,omitempty"`
	PaperProvenAt *time.Time `json:"paper_proven_at,omitempty"`
}

func defaultPlatformSettingsPath() (string, error) {
	return stateio.DefaultTradingStatePath("platform-settings.json")
}

func newPlatformSettingsStore(path string) (*platformSettingsStore, error) {
	s := &platformSettingsStore{path: path}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

// bindCore switches the live store to SQLite authority. The legacy path is
// deliberately ignored after binding; cutover imports happen before this
// method and runtime never falls back to the old file.
func (s *platformSettingsStore) bindCore(ctx context.Context, core *corestore.Store) error {
	if s == nil || core == nil {
		return fmt.Errorf("platform settings SQLite authority is unavailable")
	}
	doc, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, stateKindPlatformSettings)
	if err != nil {
		return fmt.Errorf("load platform settings from SQLite: %w", err)
	}
	if !ok {
		return fmt.Errorf("platform settings are missing from SQLite; cutover bootstrap was not completed")
	}
	// A stored version-1 document is upgraded in memory here and rewritten in the
	// new shape by the next settings write; the daemon reports the operator's
	// stored preference from the first read either way.
	data, err := decodePlatformSettings(doc.JSON)
	if err != nil {
		return fmt.Errorf("decode platform settings from SQLite: %w", err)
	}
	revision := doc.Revision
	s.mu.Lock()
	s.core = core
	s.revision = revision
	s.data = data
	s.mu.Unlock()
	return nil
}

func (s *platformSettingsStore) load() error {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.data.Version = platformSettingsDocVersion
			return nil
		}
		return fmt.Errorf("read platform settings: %w", err)
	}
	data, err := decodePlatformSettings(raw)
	if err != nil {
		return fmt.Errorf("decode platform settings: %w", err)
	}
	s.data = data
	return nil
}

func (s *platformSettingsStore) snapshot() platformSettingsData {
	if s == nil {
		return platformSettingsData{Version: platformSettingsDocVersion}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.data
}

// tradingControlGeneration returns the durable generation of the runtime
// controls that can change whether a broker write is permitted: freeze and
// the TWS order control (its switch and its paper proof); the four limit
// overrides it once also covered are retired. It is a store property rather
// than an RPC revision so wire guards can compare one monotonic value without
// depending on publication timing at another surface.
func (s *platformSettingsStore) tradingControlGeneration() uint64 {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.data.TradingControlGeneration
}

// tradingControlSnapshot returns base with the exact control generation
// observed under the same lock. Freeze is intentionally not a config.Trading
// field, but every freeze change advances the returned generation so a caller
// binding a preview or admission to it sees the change.
func (s *platformSettingsStore) tradingControlSnapshot(base config.Trading) (config.Trading, uint64) {
	if s == nil {
		return base, 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return base, s.data.TradingControlGeneration
}

// lockTradingControlSnapshot acquires the short final-wire read lease. The
// caller must invoke release after the protected broker send returns. Runtime
// settings remain fully concurrent while an order waits in pacing; only the
// final authority check plus frame write/flush excludes a control commit.
func (s *platformSettingsStore) lockTradingControlSnapshot(base config.Trading) (cfg config.Trading, generation uint64, frozen bool, release func()) {
	if s == nil {
		return base, 0, false, func() {}
	}
	s.mu.RLock()
	frozen = s.data.Trading.Freeze != nil && *s.data.Trading.Freeze
	return base, s.data.TradingControlGeneration, frozen, s.mu.RUnlock
}

func (s *platformSettingsStore) updateWithAudit(ctx context.Context, at time.Time, origin string, requestedKeys []string, fn func(*platformSettingsData) error) error {
	if s == nil {
		return errBadRequest("runtime settings store is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if at.IsZero() {
		at = time.Now().UTC()
	} else {
		at = at.UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.data
	if next.Version == 0 {
		next.Version = platformSettingsDocVersion
	}
	if err := fn(&next); err != nil {
		return err
	}
	if err := deriveTradingControlGeneration(s.data, &next); err != nil {
		return err
	}
	keys := append([]string(nil), requestedKeys...)
	sort.Strings(keys)
	keys = slices.Compact(keys)
	before := make(map[string]json.RawMessage, len(keys))
	after := make(map[string]json.RawMessage, len(keys))
	changed := keys[:0]
	for _, key := range keys {
		oldValue, err := canonicalPlatformSettingValue(s.data, key)
		if err != nil {
			return err
		}
		newValue, err := canonicalPlatformSettingValue(next, key)
		if err != nil {
			return err
		}
		if bytes.Equal(oldValue, newValue) {
			continue
		}
		changed = append(changed, key)
		before[key] = oldValue
		after[key] = newValue
	}
	if len(changed) == 0 {
		return nil
	}
	if s.core == nil {
		if err := s.saveLocked(next); err != nil {
			return err
		}
		s.data = next
		return nil
	}
	rawState, err := json.Marshal(next)
	if err != nil {
		return err
	}
	event := platformSettingsUpdateEventV1{
		Version: 1, Keys: append([]string(nil), changed...), Before: before, After: after,
		ExpectedRevision: s.revision, NewRevision: s.revision + 1,
		OldTradingControlGeneration: s.data.TradingControlGeneration,
		NewTradingControlGeneration: next.TradingControlGeneration,
	}
	rawEvent, err := json.Marshal(event)
	if err != nil {
		return err
	}
	input := corestore.EventInput{
		ScopeKey:    stateio.DaemonStateScope,
		EventKey:    stateio.CoreEventKey(coreEventPlatformSettings, at, rawEvent, int(event.NewRevision)),
		Type:        coreEventPlatformSettings,
		Action:      coreEventActionUpdate,
		Origin:      normalizedWriteOrigin(origin),
		OccurredAt:  at,
		PayloadJSON: rawEvent,
	}
	saved, _, err := s.core.CompareAndSwapStateDocumentWithEvents(ctx, corestore.StateDocumentCAS{
		ScopeKey: stateio.DaemonStateScope, Kind: stateKindPlatformSettings,
		ExpectedRevision: s.revision, JSON: rawState,
	}, []corestore.EventInput{input})
	if err != nil {
		return fmt.Errorf("persist platform settings and audit event in SQLite: %w", err)
	}
	s.revision = saved.Revision
	s.data = next
	return nil
}

func deriveTradingControlGeneration(current platformSettingsData, next *platformSettingsData) error {
	next.TradingControlGeneration = current.TradingControlGeneration
	if sameTradingControls(current.Trading, next.Trading) {
		return nil
	}
	if next.TradingControlGeneration == math.MaxUint64 {
		return fmt.Errorf("platform trading-control generation is exhausted")
	}
	next.TradingControlGeneration++
	return nil
}

func canonicalPlatformSettingValue(data platformSettingsData, key string) (json.RawMessage, error) {
	var value any
	switch key {
	case "cash_sweep.currency_priority":
		value = data.CashSweep.CurrencyPriority
	case "display.date_format":
		value = data.Display.DateFormat
	case "features.stock_protection.enabled":
		value = data.Features.StockProtection.Enabled
	case "features.rulebook.enabled":
		value = data.Features.Rulebook.Enabled
	case "features.rulebook.earnings_overrides":
		value = data.Features.Rulebook.EarningsOverrides
	case "trading.freeze":
		value = data.Trading.Freeze
	case "trading.tws_order_control.enabled":
		value = data.Trading.TWSOrderControl.Enabled
	case "trading.tws_order_control.paper_proven_at":
		value = data.Trading.TWSOrderControl.PaperProvenAt
	case "regime.journal.enabled":
		value = data.Regime.Journal.Enabled
	case "stress.journal.enabled":
		value = data.Stress.Journal.Enabled
	case "chains.recorder.enabled":
		value = data.Chains.Recorder.Enabled
	case "chains.recorder.symbols":
		value = data.Chains.Recorder.Symbols
	default:
		return nil, errBadRequest("unknown settings field " + key)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func sameTradingControls(a, b platformTradingSettingsData) bool {
	return sameOptionalBool(a.Freeze, b.Freeze) &&
		sameOptionalBool(a.TWSOrderControl.Enabled, b.TWSOrderControl.Enabled) &&
		sameOptionalTime(a.TWSOrderControl.PaperProvenAt, b.TWSOrderControl.PaperProvenAt)
}

func sameOptionalTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

func sameOptionalBool(a, b *bool) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func (s *platformSettingsStore) saveLocked(next platformSettingsData) error {
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if s.core != nil {
		saved, err := s.core.CompareAndSwapStateDocument(context.Background(), corestore.StateDocumentCAS{
			ScopeKey: stateio.DaemonStateScope, Kind: stateKindPlatformSettings,
			ExpectedRevision: s.revision, JSON: raw,
		})
		if err != nil {
			return fmt.Errorf("persist platform settings in SQLite: %w", err)
		}
		s.revision = saved.Revision
		return nil
	}
	// This branch exists only for legacy importer/unit-test constructors.
	pretty, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	return stateio.WritePrivateStateAtomic(s.path, append(pretty, '\n'))
}

func (s *Server) handleSettingsGet() (*rpc.PlatformSettings, error) {
	health := s.handleStatusHealth()
	out := s.platformSettingsSnapshot(&platformSettingsObserved{
		DataQuality:     health.DataQuality,
		MarketDataReady: platformHealthMarketDataReady(health),
		ObservedAt:      s.orderNow(),
	})
	return &out, nil
}

func (s *Server) handleSettingsUpdate(ctx context.Context, req *rpc.Request) (*rpc.PlatformSettings, error) {
	if len(bytes.TrimSpace(req.Params)) == 0 {
		return nil, errBadRequest("settings patch body is required")
	}
	var patch map[string]json.RawMessage
	if err := json.Unmarshal(req.Params, &patch); err != nil {
		return nil, errBadRequest("decode settings patch: " + err.Error())
	}
	origin := ""
	if raw, ok := patch["origin"]; ok {
		delete(patch, "origin")
		if err := json.Unmarshal(raw, &origin); err != nil {
			return nil, errBadRequest("decode settings origin: " + err.Error())
		}
	}
	if len(patch) == 0 {
		health := s.handleStatusHealth()
		out := s.platformSettingsSnapshot(&platformSettingsObserved{
			DataQuality:     health.DataQuality,
			MarketDataReady: platformHealthMarketDataReady(health),
			ObservedAt:      s.orderNow(),
		})
		return &out, nil
	}
	if err := s.applyPlatformSettingsPatch(ctx, patch, origin); err != nil {
		return nil, err
	}
	health := s.handleStatusHealth()
	out := s.platformSettingsSnapshot(&platformSettingsObserved{
		DataQuality:     health.DataQuality,
		MarketDataReady: platformHealthMarketDataReady(health),
		ObservedAt:      s.orderNow(),
	})
	return &out, nil
}

func (s *Server) applyPlatformSettingsPatch(ctx context.Context, patch map[string]json.RawMessage, origin string) error {
	flat, err := flattenSettingsPatch(patch)
	if err != nil {
		return err
	}
	specs := settingsSpecsByKey()
	for _, key := range slices.Sorted(maps.Keys(flat)) {
		if err := settingsOriginRefusal(specs[key], origin); err != nil {
			return err
		}
	}
	keys := make([]string, 0, len(flat))
	for key := range flat {
		keys = append(keys, key)
	}
	return s.policies.platformSettings.updateWithAudit(ctx, s.orderNow(), origin, keys, func(next *platformSettingsData) error {
		for key, raw := range flat {
			if err := applySettingsKey(next, key, raw); err != nil {
				return err
			}
		}
		return nil
	})
}

// settingsOriginRefusal judges one key's class against the write's origin,
// deny by default (internal-docs/design/strategy-register.md, "Settings:
// classes the daemon enforces"). Safety keys, the freeze and TWS order
// control, are terminal-only in every mode: a paired device is a human
// broker-write origin, but it is not authorized to change the controls that
// govern later writes. The owner's keys (the protection control, the
// collection off switches and the preferences) take a human terminal or the
// owner's paired device; an agent or a missing origin is refused. Collection
// keys govern market-data reads only and take any origin.
func settingsOriginRefusal(spec rpc.SettingsKeySpec, origin string) error {
	switch spec.Class {
	case rpc.SettingsClassCollection:
		return nil
	case rpc.SettingsClassOwner:
		if origin == rpc.OrderOriginHumanTTY || origin == rpc.OrderOriginPairedDevice {
			return nil
		}
		return errBadRequest(spec.Key + " is the owner's setting: change it from an interactive human terminal or the paired console; an agent may change only the collection settings (chains.recorder.symbols)")
	default:
		if origin == rpc.OrderOriginHumanTTY {
			return nil
		}
		return errBadRequest("trading safety settings are terminal-only; use an interactive human terminal to change the freeze")
	}
}

func settingsSpecsByKey() map[string]rpc.SettingsKeySpec {
	out := map[string]rpc.SettingsKeySpec{}
	for _, spec := range rpc.SettingsKeys() {
		out[spec.Key] = spec
	}
	return out
}

// flattenSettingsPatch walks the nested patch object and returns raw values
// keyed by dotted registry key. Descent stops at registry keys (the
// earnings-overrides map value is a terminal object), so registry keys are
// the only writable paths and everything else fails with a targeted error.
func flattenSettingsPatch(patch map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	specs := settingsSpecsByKey()
	prefixes := map[string]bool{}
	for key := range specs {
		parts := strings.Split(key, ".")
		for i := 1; i < len(parts); i++ {
			prefixes[strings.Join(parts[:i], ".")] = true
		}
	}
	flat := map[string]json.RawMessage{}
	var walk func(prefix string, obj map[string]json.RawMessage) error
	walk = func(prefix string, obj map[string]json.RawMessage) error {
		for key, raw := range obj {
			path := key
			if prefix != "" {
				path = prefix + "." + key
			}
			if _, ok := specs[path]; ok {
				flat[path] = raw
				continue
			}
			if retiredTradingLimitSettings[path] {
				return errBadRequest(retiredTradingLimitMessage(path))
			}
			if path == "trading.limits" {
				// Name the retired key the patch sets, when it sets one.
				var child map[string]json.RawMessage
				_ = json.Unmarshal(raw, &child)
				for _, key := range slices.Sorted(maps.Keys(child)) {
					if retiredTradingLimitSettings[path+"."+key] {
						return errBadRequest(retiredTradingLimitMessage(path + "." + key))
					}
				}
				return errBadRequest(retiredTradingLimitMessage(path))
			}
			if !prefixes[path] {
				if prefix == "trading" {
					// [trading] carries real read-only observed fields
					// (mode, account, ...); name the distinction.
					return errBadRequest("settings field " + path + " is read-only")
				}
				return errBadRequest("unknown settings field " + path)
			}
			var child map[string]json.RawMessage
			if err := json.Unmarshal(raw, &child); err != nil {
				return errBadRequest(path + " must be an object")
			}
			if err := walk(path, child); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk("", patch); err != nil {
		return nil, err
	}
	return flat, nil
}

// applySettingsKey writes one flattened registry key into the store data.
// Every key in the rpc settings registry must have a case here; a key
// without one is refused as an unknown settings field.
func applySettingsKey(next *platformSettingsData, key string, raw json.RawMessage) error {
	boolField := func(dst **bool) error {
		v, err := nullableBool(raw)
		if err != nil {
			return errBadRequest(key + " must be true, false, or null")
		}
		*dst = v
		return nil
	}
	switch key {
	case "cash_sweep.currency_priority":
		v, err := nullableCashSweepPriority(raw)
		if err != nil {
			return err
		}
		next.CashSweep.CurrencyPriority = v
		return nil
	case "display.date_format":
		v, err := nullableString(raw)
		if err != nil || (v != nil && !validDisplayDateFormat(*v)) {
			return errBadRequest("display.date_format must be us, eu, us_weekday, eu_weekday, or null")
		}
		next.Display.DateFormat = v
		return nil
	case "features.stock_protection.enabled":
		return boolField(&next.Features.StockProtection.Enabled)
	case "features.rulebook.enabled":
		return boolField(&next.Features.Rulebook.Enabled)
	case "features.rulebook.earnings_overrides":
		v, err := mergeEarningsOverrides(next.Features.Rulebook.EarningsOverrides, raw)
		if err != nil {
			return err
		}
		next.Features.Rulebook.EarningsOverrides = v
		return nil
	case "trading.freeze":
		return boolField(&next.Trading.Freeze)
	case "trading.tws_order_control.enabled":
		return boolField(&next.Trading.TWSOrderControl.Enabled)
	case "regime.journal.enabled":
		return boolField(&next.Regime.Journal.Enabled)
	case "stress.journal.enabled":
		return boolField(&next.Stress.Journal.Enabled)
	case "chains.recorder.enabled":
		return boolField(&next.Chains.Recorder.Enabled)
	case "chains.recorder.symbols":
		v, err := nullableSymbolList(raw)
		if err != nil {
			return errBadRequest("chains.recorder.symbols " + err.Error())
		}
		next.Chains.Recorder.Symbols = v
		return nil
	default:
		return errBadRequest("unknown settings field " + key)
	}
}

// mergeEarningsOverrides applies a SYMBOL → date patch onto the current
// overrides: null clears all overrides, a null value clears that one symbol,
// and mentioned symbols upsert — unmentioned symbols survive, so a per-symbol
// `settings set` cannot silently drop the rest of the map. Dates must be
// "YYYY-MM-DD" optionally suffixed with "Tamc"/"Tbmo" — a bad override must
// fail loudly here, not silently skew rules 6-8 later. cur is cloned, never
// mutated, so a failed patch leaves the store snapshot intact.
func mergeEarningsOverrides(cur map[string]string, raw json.RawMessage) (map[string]string, error) {
	if string(raw) == "null" {
		return nil, nil
	}
	var m map[string]*string
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, errBadRequest("features.rulebook.earnings_overrides must be an object of SYMBOL to date strings or null")
	}
	out := maps.Clone(cur)
	if out == nil {
		out = map[string]string{}
	}
	for sym, v := range m {
		sym = strings.ToUpper(strings.TrimSpace(sym))
		if sym == "" {
			return nil, errBadRequest("features.rulebook.earnings_overrides keys must be symbols")
		}
		if v == nil {
			delete(out, sym)
			continue
		}
		date, half, hasHalf := strings.Cut(*v, "T")
		if hasHalf {
			h := strings.ToLower(half)
			if h != "amc" && h != "bmo" {
				return nil, errBadRequest("features.rulebook.earnings_overrides." + sym + " suffix must be Tamc or Tbmo")
			}
		}
		if _, err := time.Parse("2006-01-02", date); err != nil {
			return nil, errBadRequest("features.rulebook.earnings_overrides." + sym + " must be YYYY-MM-DD with optional Tamc/Tbmo suffix")
		}
		out[sym] = *v
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func nullableBool(raw json.RawMessage) (*bool, error) {
	if string(bytes.TrimSpace(raw)) == "null" {
		return nil, nil
	}
	var v bool
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	return &v, nil
}

// nullableSymbolList decodes a list of underlying symbols or null. The list
// is validated, upper-cased and de-duplicated; an empty list is kept.
func nullableSymbolList(raw json.RawMessage) (*[]string, error) {
	if string(bytes.TrimSpace(raw)) == "null" {
		return nil, nil
	}
	var v []string
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, errors.New("must be a list of symbols or null")
	}
	out, err := chainrec.NormalizeSymbols(v)
	if err != nil {
		return nil, errors.New("must be a list of symbols or null: " + err.Error())
	}
	return &out, nil
}

func nullableString(raw json.RawMessage) (*string, error) {
	if string(bytes.TrimSpace(raw)) == "null" {
		return nil, nil
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	return &v, nil
}

func validDisplayDateFormat(value string) bool {
	switch value {
	case rpc.DisplayDateFormatUS, rpc.DisplayDateFormatEU, rpc.DisplayDateFormatUSWeekday, rpc.DisplayDateFormatEUWeekday:
		return true
	default:
		return false
	}
}

func (s *Server) platformSettingsSnapshot(observed *platformSettingsObserved) rpc.PlatformSettings {
	data := s.policies.platformSettings.snapshot()
	autoTrade := config.AutoTrade{}.WithDefaults()
	if s.cfg != nil {
		autoTrade = s.cfg.AutoTrade.WithDefaults()
	}
	status := s.currentTradingStatus()
	stockProtectionEnabled := true
	if data.Features.StockProtection.Enabled != nil {
		stockProtectionEnabled = *data.Features.StockProtection.Enabled
	}
	rulebookEnabled := true
	if data.Features.Rulebook.Enabled != nil {
		rulebookEnabled = *data.Features.Rulebook.Enabled
	}
	limits := s.orderLimitsInForce("")
	out := rpc.PlatformSettings{
		Kind:      "ibkr.platform_settings",
		CashSweep: s.platformCashSweepSettings(data),
		Display: rpc.PlatformDisplaySettings{
			DateFormat: settingsString(displayDateFormatFrom(data), rpc.SettingsAccessWrite, rpc.SettingsSourceRuntime, "calendar-date presentation only; timestamps and market-session authority are unchanged"),
		},
		Features: rpc.PlatformFeatureSettings{
			StockProtection: rpc.StockProtectionSettings{
				Enabled: rpc.SettingsBool{Value: stockProtectionEnabled, Access: rpc.SettingsAccessWrite, Source: rpc.SettingsSourceRuntime},
			},
			Rulebook: rpc.RulebookSettings{
				Enabled: rpc.SettingsBool{Value: rulebookEnabled, Access: rpc.SettingsAccessWrite, Source: rpc.SettingsSourceRuntime},
				EarningsOverrides: rpc.SettingsStringMap{Value: data.Features.Rulebook.EarningsOverrides,
					Access: rpc.SettingsAccessWrite, Source: rpc.SettingsSourceRuntime,
					Reason: "SYMBOL to YYYY-MM-DD (optional Tamc/Tbmo); authoritative over fetched earnings for rules 6-8 and 20"},
			},
		},
		Trading: rpc.PlatformTradingSettings{
			Freeze:               settingsBool(s.tradingFrozen(), rpc.SettingsAccessWrite, rpc.SettingsSourceRuntime, "runtime brake: true blocks new broker writes; cancels stay allowed"),
			Mode:                 settingsString(status.Mode, rpc.SettingsAccessRead, rpc.SettingsSourceConfig, `set [trading].mode in config.toml to "disabled", "paper", or "live"`),
			Account:              settingsString(status.Account, rpc.SettingsAccessRead, rpc.SettingsSourceConfig, "set [gateway].account in config.toml"),
			Endpoint:             settingsString(status.Endpoint, rpc.SettingsAccessRead, rpc.SettingsSourceObserved, "observed from daemon gateway discovery/config"),
			ClientID:             settingsInt(status.ClientID, rpc.SettingsAccessRead, rpc.SettingsSourceConfig, "set [gateway].client_id in config.toml"),
			MCPTrading:           settingsString(status.MCPTrading, rpc.SettingsAccessRead, rpc.SettingsSourceBuild, "no MCP tool sends, changes or cancels an order; an assistant can stage one for you to transmit in TWS"),
			LiveOverride:         settingsString(status.LiveOverride, rpc.SettingsAccessRead, rpc.SettingsSourceConfig, `computed from [trading].mode and active blockers; "ready" only on an unblocked live route`),
			BuildWritesAvailable: settingsBool(orderWritesAvailable, rpc.SettingsAccessRead, rpc.SettingsSourceBuild, "controlled by the Canary build"),
			Limits:               tradingLimitSettingsFrom(limits),
			TWSOrderControl:      s.twsOrderControlSettings(status.Mode),
		},
		AutoTrade: rpc.PlatformAutoTradeSettings{
			ProposalsEnabled: settingsBool(autoTrade.ProposalsEnabledResolved(), rpc.SettingsAccessRead, rpc.SettingsSourceConfig, "set [auto_trade].proposals_enabled in config.toml"),
			FastPathEnabled:  settingsBool(autoTrade.FastPathEnabledResolved(), rpc.SettingsAccessRead, rpc.SettingsSourceConfig, "set [auto_trade].fast_path_enabled in config.toml"),
			PolicyFile:       settingsString(autoTrade.PolicyFile, rpc.SettingsAccessRead, rpc.SettingsSourceConfig, "set [auto_trade].policy_file in config.toml"),
			HotReload:        settingsBool(autoTrade.HotReloadEnabled(), rpc.SettingsAccessRead, rpc.SettingsSourceConfig, "set [auto_trade].hot_reload in config.toml"),
			ReloadInterval:   settingsString(autoTrade.ReloadIntervalDuration().String(), rpc.SettingsAccessRead, rpc.SettingsSourceConfig, "set [auto_trade].reload_interval in config.toml"),
			ProposalCadence:  settingsString(autoTrade.ProposalCadenceDuration().String(), rpc.SettingsAccessRead, rpc.SettingsSourceConfig, "set [auto_trade].proposal_cadence in config.toml"),
		},
		Regime: rpc.PlatformRegimeSettings{
			Journal: rpc.RegimeJournalSettings{
				Enabled: settingsBool(regimeJournalEnabledFrom(data), rpc.SettingsAccessWrite, rpc.SettingsSourceRuntime, "forward regime decision-event collection in daemon.db (calibration corpus); safe to disable"),
			},
		},
		Stress: rpc.PlatformStressSettings{
			Journal: rpc.StressJournalSettings{
				Enabled: settingsBool(stressJournalEnabledFrom(data), rpc.SettingsAccessWrite, rpc.SettingsSourceRuntime, "forward portfolio-stress decision-event collection in daemon.db (calibration corpus); safe to disable"),
			},
		},
		Chains: chainRecorderPlatformSettings(data),
		History: rpc.PlatformHistorySettings{
			Rotation: rpc.HistoryRotationSettings{
				Enabled:       settingsBool(false, rpc.SettingsAccessRead, rpc.SettingsSourceBuild, "retired: daemon.db stores decision events directly and has no journal-rotation layer"),
				KeepRawMonths: settingsInt(0, rpc.SettingsAccessRead, rpc.SettingsSourceBuild, "retired with the legacy JSONL history-index rotation layer"),
			},
		},
		MarketData: rpc.PlatformMarketDataSetting{Quality: observedMarketDataQuality(observed)},
		Build: rpc.PlatformBuildSettings{
			Channel:                settingsString(buildChannel(), rpc.SettingsAccessRead, rpc.SettingsSourceBuild, "controlled by the Canary build"),
			TradingWritesAvailable: settingsBool(orderWritesAvailable, rpc.SettingsAccessRead, rpc.SettingsSourceBuild, "controlled by the Canary build"),
		},
		AsOf: s.orderNow(),
	}
	if orderWritesAvailable {
		out.Build.ExperimentalTradingNote = "experimental trading build; runtime limit overrides are writable only when [trading].mode is paper or live"
	} else {
		out.Build.ExperimentalTradingNote = "stable read-only build; trading limit edits are disabled"
	}
	return out
}

func displayDateFormatFrom(data platformSettingsData) string {
	if data.Display.DateFormat == nil || !validDisplayDateFormat(*data.Display.DateFormat) {
		return rpc.DisplayDateFormatUS
	}
	return *data.Display.DateFormat
}

// regimeJournalEnabledFrom is the single default for forward regime-decision
// collection: the reported setting and the writer's own gate both resolve
// through here, so the settings surface cannot describe a daemon that is
// journaling as disabled.
func regimeJournalEnabledFrom(data platformSettingsData) bool {
	if data.Regime.Journal.Enabled == nil {
		return true
	}
	return *data.Regime.Journal.Enabled
}

// stressJournalEnabledFrom is the same single default for stress decisions.
func stressJournalEnabledFrom(data platformSettingsData) bool {
	if data.Stress.Journal.Enabled == nil {
		return true
	}
	return *data.Stress.Journal.Enabled
}

func buildChannel() string {
	if orderWritesAvailable {
		return "experimental-trading"
	}
	return "stable"
}

func settingsBool(value bool, access, source, reason string) rpc.SettingsBool {
	return rpc.SettingsBool{Value: value, Access: access, Source: source, Reason: reason}
}

func settingsFloat(value float64, access, source, reason string) rpc.SettingsFloat {
	return rpc.SettingsFloat{Value: value, Access: access, Source: source, Reason: reason}
}

func settingsInt(value int, access, source, reason string) rpc.SettingsInt {
	return rpc.SettingsInt{Value: value, Access: access, Source: source, Reason: reason}
}

func settingsString(value, access, source, reason string) rpc.SettingsString {
	return rpc.SettingsString{Value: value, Access: access, Source: source, Reason: reason}
}

// retiredTradingLimitSettings are the retired runtime limit overrides.
var retiredTradingLimitSettings = map[string]bool{
	"trading.limits.max_notional": true, "trading.limits.max_option_contracts": true,
	"trading.limits.allow_stock_short": true, "trading.limits.allow_option_sell_to_open": true,
}

func retiredTradingLimitMessage(key string) string {
	return key + " is retired: the order limits are read from risk-policy.toml [order_limits] only (edit the file with a higher policy_version); " +
		"for a time-bounded larger cap use `canary policy override --control " + risk.OrderLimitFloorOverrideControl + " --reason TEXT --hours N`, which lifts the floor to max_order_ceiling_base until it expires"
}

// tradingLimitSettingsFrom reports the order limits in force as read-only
// settings sourced from the policy: the notional field carries the cap in
// force and its reason says how it is bound.
func tradingLimitSettingsFrom(l risk.OrderLimitsInForce) rpc.TradingLimitSettings {
	reason := "risk-policy.toml [order_limits]: " + l.Summary
	optionUnset := slices.Contains(l.Missing, risk.OrderLimitsTable+"."+risk.OrderLimitMaxOptionContracts)
	options := settingsInt(l.MaxOptionContracts, rpc.SettingsAccessRead, rpc.SettingsSourcePolicy, reason)
	options.Unset = optionUnset
	bond := settingsInt(l.MaxBondMaturityYears, rpc.SettingsAccessRead, rpc.SettingsSourcePolicy, reason)
	bond.Unset = l.BondMaturityUnset
	return rpc.TradingLimitSettings{
		MaxNotional:           settingsFloat(l.CapBase, rpc.SettingsAccessRead, rpc.SettingsSourcePolicy, reason),
		MaxOptionContracts:    options,
		AllowStockShort:       settingsBool(l.AllowStockShort, rpc.SettingsAccessRead, rpc.SettingsSourcePolicy, reason),
		AllowOptionSellToOpen: settingsBool(l.AllowOptionSellToOpen, rpc.SettingsAccessRead, rpc.SettingsSourcePolicy, reason),
		MaxBondMaturityYears:  bond,
	}
}

func (s *Server) effectiveTradingControlSnapshot() (config.Trading, uint64) {
	tr := config.Trading{}.WithDefaults()
	if s == nil {
		return tr, 0
	}
	if s.cfg != nil {
		tr = s.cfg.Trading.WithDefaults()
	}
	return s.policies.platformSettings.tradingControlSnapshot(tr)
}

//lint:ignore U1000 Used by the trading-tagged physical write guard.
func (s *Server) lockEffectiveTradingControlSnapshot() (config.Trading, uint64, bool, func()) {
	tr := config.Trading{}.WithDefaults()
	if s == nil {
		return tr, 0, false, func() {}
	}
	if s.cfg != nil {
		tr = s.cfg.Trading.WithDefaults()
	}
	return s.policies.platformSettings.lockTradingControlSnapshot(tr)
}

func (s *Server) effectiveTradingConfig() config.Trading {
	tr, _ := s.effectiveTradingControlSnapshot()
	return tr
}

func (s *Server) stockProtectionEnabled() bool {
	data := s.policies.platformSettings.snapshot()
	if data.Features.StockProtection.Enabled == nil {
		return true
	}
	return *data.Features.StockProtection.Enabled
}

// tradingFrozen reports the runtime trading brake. Default (unset/null) is
// not frozen; only an explicit trading.freeze=true engages it.
func (s *Server) tradingFrozen() bool {
	if s == nil {
		return false
	}
	data := s.policies.platformSettings.snapshot()
	return data.Trading.Freeze != nil && *data.Trading.Freeze
}

type platformSettingsObserved struct {
	Quotes          map[string]rpc.Quote
	DataQuality     []rpc.DataQualityHealth
	MarketDataReady bool
	ObservedAt      time.Time
}

func platformHealthMarketDataReady(health *rpc.HealthResult) bool {
	if health == nil {
		return false
	}
	for _, subsystem := range health.Subsystems {
		if subsystem.Name == "quote" && subsystem.Status == "ready" {
			return true
		}
	}
	return false
}

func observedMarketDataQuality(observed *platformSettingsObserved) rpc.PlatformMarketDataQuality {
	out := rpc.PlatformMarketDataQuality{
		Status:  "unknown",
		Summary: "no observed market-data snapshot yet",
		Access:  rpc.SettingsAccessRead,
		Source:  rpc.SettingsSourceObserved,
		Reason:  "observed from quote, position, chain, and status surfaces; entitlements are never stored",
	}
	if observed == nil {
		return out
	}
	out.DataQuality = append([]rpc.DataQualityHealth(nil), observed.DataQuality...)
	out.ObservedAt = observed.ObservedAt
	counts := map[string]int{}
	for _, q := range observed.Quotes {
		key := strings.TrimSpace(q.DataType)
		if key == "" {
			key = rpc.MarketDataLive
		}
		counts[key]++
	}
	if len(counts) > 0 {
		out.QuoteCounts = counts
	}
	switch {
	case len(out.DataQuality) > 0:
		out.Status = "degraded"
		out.Summary = "observed decision surfaces report degraded data quality"
	case len(counts) == 0 && observed.MarketDataReady:
		out.Status = "ok"
		out.Summary = "a recent successful quote confirms the market-data path"
	case len(counts) == 0:
		out.Status = "unknown"
		out.Summary = "no quote feed state observed yet"
	case counts[rpc.MarketDataDelayed] > 0 || counts[rpc.MarketDataDelayedFrozen] > 0:
		out.Status = "delayed"
		out.Summary = "one or more observed quotes are delayed"
	default:
		out.Status = "ok"
		out.Summary = "observed quotes look live or usable"
	}
	return out
}
