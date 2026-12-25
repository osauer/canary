// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package settingsdoc is the settings document: the preferences the owner
// changes while the daemon runs, what each stored version of it meant, and what
// a patch to it may say.
//
// The store that holds the document, its revision and its lock is the
// daemon's, because the lock is also what a broker write holds while the
// trading brake is read for the last time. Who may change which key is checked
// there too.
package settingsdoc

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// Persisted shape versions of the platform-settings state document. Version 1
// spelled the portfolio-stress journal preference "canary"; version 2 spells it
// "stress"; versions 3 to 6 each add a block (display, cash sweep, the TWS
// order control, the option-chain recorder). Runtime preferences live in
// daemon.db and change without a restart, so an installed daemon.db may still
// hold an older document: every decode goes through document.upgrade, which
// carries the stored values into the current shape, and the next settings
// write persists it at the current version.
const (
	Version          = 6
	versionTWS       = 5
	versionCashSweep = 4
	versionDisplay   = 3
	versionStress    = 2
	versionCanary    = 1
)

// Data is the settings document at the current version. A nil value is a
// preference the owner never set.
type Data struct {
	Version                  int           `json:"version"`
	TradingControlGeneration uint64        `json:"trading_control_generation"`
	Display                  displayData   `json:"display"`
	CashSweep                cashSweepData `json:"cash_sweep"`
	Features                 featureData   `json:"features"`
	Trading                  tradingData   `json:"trading"`
	Regime                   regimeData    `json:"regime"`
	Stress                   stressData    `json:"stress"`
	History                  historyData   `json:"history"`
	// Chains is the v6 option-chain recorder block.
	Chains chainsData `json:"chains"`
}

// chainsData holds the option-chain recorder's preferences (the chainrec
// package doc). Enabled nil runs and false is the owner's off
// switch; Symbols nil is the default research list, an empty list records
// held option underlyings and declared chains only.
type chainsData struct {
	Recorder chainRecorderData `json:"recorder"`
}

type chainRecorderData struct {
	Enabled *bool     `json:"enabled,omitempty"`
	Symbols *[]string `json:"symbols,omitempty"`
}

type displayData struct {
	DateFormat *string `json:"date_format,omitempty"`
}

type regimeData struct {
	Journal regimeJournalData `json:"journal"`
}

type regimeJournalData struct {
	Enabled *bool `json:"enabled,omitempty"`
}

type stressData struct {
	Journal stressJournalData `json:"journal"`
}

type stressJournalData struct {
	Enabled *bool `json:"enabled,omitempty"`
}

type historyData struct {
	Rotation historyRotationData `json:"rotation"`
}

type historyRotationData struct {
	Enabled *bool `json:"enabled,omitempty"`
	// KeepRawMonths >= 1; nil restores the built-in default of 2.
	KeepRawMonths *int `json:"keep_raw_months,omitempty"`
}

type featureData struct {
	StockProtection stockProtectionData `json:"stock_protection"`
	Rulebook        rulebookData        `json:"rulebook"`
}

// UnmarshalJSON accepts the retired purge_restore preference so v2 settings
// documents remain upgradeable. The field is deliberately discarded and is
// therefore absent from every subsequent write.
func (d *featureData) UnmarshalJSON(raw []byte) error {
	var stored struct {
		StockProtection stockProtectionData `json:"stock_protection"`
		Rulebook        rulebookData        `json:"rulebook"`
		PurgeRestore    json.RawMessage     `json:"purge_restore,omitempty"`
	}
	if err := decodeStrict(raw, &stored); err != nil {
		return err
	}
	d.StockProtection = stored.StockProtection
	d.Rulebook = stored.Rulebook
	return nil
}

type rulebookData struct {
	Enabled *bool `json:"enabled,omitempty"`
	// EarningsOverrides maps SYMBOL → "YYYY-MM-DD" or "YYYY-MM-DDTamc"/
	// "Tbmo"; overrides are authoritative over fetched dates (rules 6-8).
	EarningsOverrides map[string]string `json:"earnings_overrides,omitempty"`
}

type stockProtectionData struct {
	Enabled *bool `json:"enabled,omitempty"`
}

type tradingData struct {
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
	TWSOrderControl twsOrderControlData `json:"tws_order_control"`
}

// twsOrderControlData is the TWS order-control switch and proof. Enabled nil or false is off. PaperProvenAt is written by the daemon
// only, when a control action on the paper account ends confirmed or
// pending; a patch cannot set it.
type twsOrderControlData struct {
	Enabled       *bool      `json:"enabled,omitempty"`
	PaperProvenAt *time.Time `json:"paper_proven_at,omitempty"`
}

type cashSweepData struct {
	CurrencyPriority *string `json:"currency_priority,omitempty"`
}

// AdvanceTradingControls gives next the generation after current when a control
// that can permit or stop a broker write differs between them, else current's.
func AdvanceTradingControls(current Data, next *Data) error {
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

// Value is one key's value as JSON, as a settings event records it.
func Value(data Data, key string) (json.RawMessage, error) {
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
		return nil, errors.New("unknown settings field " + key)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func sameTradingControls(a, b tradingData) bool {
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

// DateFormat is how calendar dates are written: the US form until the owner
// picks another.
func DateFormat(data Data) string {
	if data.Display.DateFormat == nil || !validDisplayDateFormat(*data.Display.DateFormat) {
		return rpc.DisplayDateFormatUS
	}
	return *data.Display.DateFormat
}

// RegimeJournalEnabled is the single default for forward regime-decision
// collection: the reported setting and the writer's own gate both resolve
// through here, so the settings surface cannot describe a daemon that is
// journaling as disabled.
func RegimeJournalEnabled(data Data) bool {
	if data.Regime.Journal.Enabled == nil {
		return true
	}
	return *data.Regime.Journal.Enabled
}

// StressJournalEnabled is the same single default for stress decisions.
func StressJournalEnabled(data Data) bool {
	if data.Stress.Journal.Enabled == nil {
		return true
	}
	return *data.Stress.Journal.Enabled
}
