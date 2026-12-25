// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package settingsdoc

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/chainrec"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Keys is the settings registry by key.
func Keys() map[string]rpc.SettingsKeySpec {
	out := map[string]rpc.SettingsKeySpec{}
	for _, spec := range rpc.SettingsKeys() {
		out[spec.Key] = spec
	}
	return out
}

// Flatten walks a nested patch object and returns raw values keyed by dotted
// registry key. Descent stops at registry keys (the
// earnings-overrides map value is a terminal object), so registry keys are
// the only writable paths and everything else fails with a targeted error.
func Flatten(patch map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	specs := Keys()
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
				return errors.New(retiredTradingLimitMessage(path))
			}
			if path == "trading.limits" {
				// Name the retired key the patch sets, when it sets one.
				var child map[string]json.RawMessage
				_ = json.Unmarshal(raw, &child)
				for _, key := range slices.Sorted(maps.Keys(child)) {
					if retiredTradingLimitSettings[path+"."+key] {
						return errors.New(retiredTradingLimitMessage(path + "." + key))
					}
				}
				return errors.New(retiredTradingLimitMessage(path))
			}
			if !prefixes[path] {
				if prefix == "trading" {
					// [trading] carries real read-only observed fields
					// (mode, account, ...); name the distinction.
					return errors.New("settings field " + path + " is read-only")
				}
				return errors.New("unknown settings field " + path)
			}
			var child map[string]json.RawMessage
			if err := json.Unmarshal(raw, &child); err != nil {
				return errors.New(path + " must be an object")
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

// Apply writes one flattened registry key into the document.
// Every key in the rpc settings registry must have a case here; a key
// without one is refused as an unknown settings field.
func Apply(next *Data, key string, raw json.RawMessage) error {
	boolField := func(dst **bool) error {
		v, err := nullableBool(raw)
		if err != nil {
			return errors.New(key + " must be true, false, or null")
		}
		*dst = v
		return nil
	}
	switch key {
	case "cash_sweep.currency_priority":
		v, err := CashPriority(raw)
		if err != nil {
			return err
		}
		next.CashSweep.CurrencyPriority = v
		return nil
	case "display.date_format":
		v, err := nullableString(raw)
		if err != nil || (v != nil && !validDisplayDateFormat(*v)) {
			return errors.New("display.date_format must be us, eu, us_weekday, eu_weekday, or null")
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
			return errors.New("chains.recorder.symbols " + err.Error())
		}
		next.Chains.Recorder.Symbols = v
		return nil
	default:
		return errors.New("unknown settings field " + key)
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
		return nil, errors.New("features.rulebook.earnings_overrides must be an object of SYMBOL to date strings or null")
	}
	out := maps.Clone(cur)
	if out == nil {
		out = map[string]string{}
	}
	for sym, v := range m {
		sym = strings.ToUpper(strings.TrimSpace(sym))
		if sym == "" {
			return nil, errors.New("features.rulebook.earnings_overrides keys must be symbols")
		}
		if v == nil {
			delete(out, sym)
			continue
		}
		date, half, hasHalf := strings.Cut(*v, "T")
		if hasHalf {
			h := strings.ToLower(half)
			if h != "amc" && h != "bmo" {
				return nil, errors.New("features.rulebook.earnings_overrides." + sym + " suffix must be Tamc or Tbmo")
			}
		}
		if _, err := time.Parse("2006-01-02", date); err != nil {
			return nil, errors.New("features.rulebook.earnings_overrides." + sym + " must be YYYY-MM-DD with optional Tamc/Tbmo suffix")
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

// retiredTradingLimitSettings are the retired runtime limit overrides.
var retiredTradingLimitSettings = map[string]bool{
	"trading.limits.max_notional": true, "trading.limits.max_option_contracts": true,
	"trading.limits.allow_stock_short": true, "trading.limits.allow_option_sell_to_open": true,
}

func retiredTradingLimitMessage(key string) string {
	return key + " is retired: the order limits are read from risk-policy.toml [order_limits] only (edit the file with a higher policy_version); " +
		"for a time-bounded larger cap use `canary policy override --control " + risk.OrderLimitFloorOverrideControl + " --reason TEXT --hours N`, which lifts the floor to max_order_ceiling_base until it expires"
}

// CashPriority decodes the currency the cash sweep fills first, or null.
func CashPriority(raw json.RawMessage) (*string, error) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, errors.New("cash_sweep.currency_priority must be usd_first, balanced, eur_first, or null")
	}
	switch value {
	case rpc.CashSweepPriorityUSDFirst, rpc.CashSweepPriorityBalanced, rpc.CashSweepPriorityEURFirst:
		return &value, nil
	}
	return nil, errors.New("cash_sweep.currency_priority must be usd_first, balanced, eur_first, or null")
}
