// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package settingsdoc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// document is the decode shape of a persisted settings
// document: the current fields plus version 1's "canary" spelling of Stress.
// The legacy field lives here rather than on Data so the stored
// shape never carries a transitional field — and so the strict cutover decoder
// still accepts a pre-rename file instead of rejecting "canary" as unknown.
type document struct {
	Data
	LegacyCanary *stressData `json:"canary,omitempty"`
}

// documentV1 is the complete persisted version-1 shape.
// Keeping it separate from Data is what makes the spelling
// boundary enforceable: a v1 document cannot smuggle in "stress", and a v2
// document cannot retain "canary".
type documentV1 struct {
	Version                  int           `json:"version,omitempty"`
	TradingControlGeneration uint64        `json:"trading_control_generation"`
	Features                 featureData   `json:"features"`
	Trading                  tradingDataV4 `json:"trading"`
	Regime                   regimeData    `json:"regime"`
	Canary                   *stressData   `json:"canary,omitempty"`
	History                  historyData   `json:"history"`
}

// documentV2 is the complete persisted version-2 shape. The
// v3 display block is added only after this strict decode succeeds, so a new
// preference cannot be mistaken for an old document during rollback.
type documentV2 struct {
	Version                  int           `json:"version"`
	TradingControlGeneration uint64        `json:"trading_control_generation"`
	Features                 featureData   `json:"features"`
	Trading                  tradingDataV4 `json:"trading"`
	Regime                   regimeData    `json:"regime"`
	Stress                   stressData    `json:"stress"`
	History                  historyData   `json:"history"`
}

// documentV3 keeps new preference fields out of the strict old decoder.
type documentV3 struct {
	Version                  int           `json:"version"`
	TradingControlGeneration uint64        `json:"trading_control_generation"`
	Display                  displayData   `json:"display"`
	Features                 featureData   `json:"features"`
	Trading                  tradingDataV4 `json:"trading"`
	Regime                   regimeData    `json:"regime"`
	Stress                   stressData    `json:"stress"`
	History                  historyData   `json:"history"`
}

// documentV4 is the complete persisted version-4 shape: the
// cash-sweep block, and a trading block without the v5 TWS order control.
type documentV4 struct {
	Version                  int           `json:"version"`
	TradingControlGeneration uint64        `json:"trading_control_generation"`
	Display                  displayData   `json:"display"`
	CashSweep                cashSweepData `json:"cash_sweep"`
	Features                 featureData   `json:"features"`
	Trading                  tradingDataV4 `json:"trading"`
	Regime                   regimeData    `json:"regime"`
	Stress                   stressData    `json:"stress"`
	History                  historyData   `json:"history"`
}

// documentV5 is the complete persisted version-5 shape, before
// the option-chain recorder block.
type documentV5 struct {
	Version                  int           `json:"version"`
	TradingControlGeneration uint64        `json:"trading_control_generation"`
	Display                  displayData   `json:"display"`
	CashSweep                cashSweepData `json:"cash_sweep"`
	Features                 featureData   `json:"features"`
	Trading                  tradingData   `json:"trading"`
	Regime                   regimeData    `json:"regime"`
	Stress                   stressData    `json:"stress"`
	History                  historyData   `json:"history"`
}

// UnmarshalJSON decodes through the version-specific shapes
// (decodeDocument), for the legacy file and daemon.db reads
// alike. A plain strict decode against the transitional union above would
// still accept both spellings in one document.
func (d *document) UnmarshalJSON(raw []byte) error {
	doc, err := decodeDocument(raw)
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
func (d document) upgrade() (Data, error) {
	data := d.Data
	if data.Version == 0 {
		data.Version = versionCanary
	}
	switch data.Version {
	case versionCanary:
		if d.LegacyCanary != nil {
			data.Stress = *d.LegacyCanary
		}
		data.Version = versionStress
		fallthrough
	case versionStress, versionDisplay, versionCashSweep, versionTWS:
		data.Version = Version
	case Version:
	default:
		return Data{}, fmt.Errorf("unsupported version %d", data.Version)
	}
	return data, nil
}

func decodeDocument(raw []byte) (document, error) {
	var fields map[string]json.RawMessage
	if err := decodeStrict(raw, &fields); err != nil {
		return document{}, err
	}
	if fields == nil {
		return document{}, errors.New("platform settings document must be an object")
	}

	version := versionCanary
	versionRaw, versioned := fields["version"]
	if versioned {
		if bytes.Equal(bytes.TrimSpace(versionRaw), []byte("null")) {
			return document{}, errors.New("platform settings version must be an integer")
		}
		if err := json.Unmarshal(versionRaw, &version); err != nil {
			return document{}, fmt.Errorf("decode platform settings version: %w", err)
		}
	}

	switch version {
	case versionCanary:
		var legacy documentV1
		if err := decodeStrict(raw, &legacy); err != nil {
			return document{}, err
		}
		if versioned && legacy.Version != versionCanary {
			return document{}, fmt.Errorf("unsupported version %d", legacy.Version)
		}
		return document{
			Version:                  legacy.Version,
			TradingControlGeneration: legacy.TradingControlGeneration,
			Features:                 legacy.Features,
			Trading:                  legacy.Trading.upgrade(),
			Regime:                   legacy.Regime,
			History:                  legacy.History,
			LegacyCanary:             legacy.Canary,
		}, nil
	case versionStress:
		var prior documentV2
		if err := decodeStrict(raw, &prior); err != nil {
			return document{}, err
		}
		if prior.Version != versionStress {
			return document{}, fmt.Errorf("unsupported version %d", prior.Version)
		}
		return document{
			Version:                  prior.Version,
			TradingControlGeneration: prior.TradingControlGeneration,
			Features:                 prior.Features,
			Trading:                  prior.Trading.upgrade(),
			Regime:                   prior.Regime,
			Stress:                   prior.Stress,
			History:                  prior.History}, nil
	case versionDisplay:
		var prior documentV3
		if err := decodeStrict(raw, &prior); err != nil {
			return document{}, err
		}
		return document{Version: prior.Version, TradingControlGeneration: prior.TradingControlGeneration,
			Display: prior.Display, Features: prior.Features, Trading: prior.Trading.upgrade(), Regime: prior.Regime, Stress: prior.Stress, History: prior.History}, nil
	case versionCashSweep:
		var prior documentV4
		if err := decodeStrict(raw, &prior); err != nil {
			return document{}, err
		}
		if prior.Version != versionCashSweep {
			return document{}, fmt.Errorf("unsupported version %d", prior.Version)
		}
		return document{Version: prior.Version, TradingControlGeneration: prior.TradingControlGeneration,
			Display: prior.Display, CashSweep: prior.CashSweep, Features: prior.Features, Trading: prior.Trading.upgrade(),
			Regime: prior.Regime, Stress: prior.Stress, History: prior.History}, nil
	case versionTWS:
		var prior documentV5
		if err := decodeStrict(raw, &prior); err != nil {
			return document{}, err
		}
		if prior.Version != versionTWS {
			return document{}, fmt.Errorf("unsupported version %d", prior.Version)
		}
		return document{Version: prior.Version,
			TradingControlGeneration: prior.TradingControlGeneration, Display: prior.Display, CashSweep: prior.CashSweep,
			Features: prior.Features, Trading: prior.Trading, Regime: prior.Regime, Stress: prior.Stress, History: prior.History}, nil
	case Version:
		var current Data
		if err := decodeStrict(raw, &current); err != nil {
			return document{}, err
		}
		if current.Version != Version {
			return document{}, fmt.Errorf("unsupported version %d", current.Version)
		}
		return document{Data: current}, nil
	default:
		return document{}, fmt.Errorf("unsupported version %d", version)
	}
}

func decodeStrict(raw []byte, dst any) error {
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

// Decode decodes one persisted settings document and upgrades
// it to the current version.
func Decode(raw []byte) (Data, error) {
	var doc document
	if err := doc.UnmarshalJSON(raw); err != nil {
		return Data{}, err
	}
	return doc.upgrade()
}

// tradingDataV4 is the trading block as versions 1 to 4
// persisted it, before the TWS order control.
type tradingDataV4 struct {
	MaxNotional           *float64 `json:"max_notional,omitempty"`
	MaxOptionContracts    *int     `json:"max_option_contracts,omitempty"`
	AllowStockShort       *bool    `json:"allow_stock_short,omitempty"`
	AllowOptionSellToOpen *bool    `json:"allow_option_sell_to_open,omitempty"`
	Freeze                *bool    `json:"freeze,omitempty"`
}

func (d tradingDataV4) upgrade() tradingData {
	return tradingData{MaxNotional: d.MaxNotional, MaxOptionContracts: d.MaxOptionContracts,
		AllowStockShort: d.AllowStockShort, AllowOptionSellToOpen: d.AllowOptionSellToOpen, Freeze: d.Freeze}
}

func (d *cashSweepData) UnmarshalJSON(raw []byte) error {
	var fields struct {
		CurrencyPriority json.RawMessage `json:"currency_priority"`
	}
	if err := decodeStrict(raw, &fields); err != nil {
		return err
	}
	if len(fields.CurrencyPriority) == 0 {
		d.CurrencyPriority = nil
		return nil
	}
	v, err := CashPriority(fields.CurrencyPriority)
	if err != nil {
		return err
	}
	d.CurrencyPriority = v
	return nil
}
