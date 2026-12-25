// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionchain

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/gammastore"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

type surface struct {
	tradingClass string
	strikes      []rpc.ChainStrike
	// listed is every strike the broker lists for the class (across its
	// expiries); nil for the generic grid.
	listed   []float64
	warnings []rpc.DataWarning
}

// selectSurface picks the trading class and the listed strikes,
// width either side of the one nearest centre; is_atm stays on the strike
// nearest spot.
func selectSurface(c *ibkrlib.Connector, symbol, expiryYMD, requestedClass string, spot, centre float64, width int, now time.Time) (surface, error) {
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	class := strings.ToUpper(strings.TrimSpace(requestedClass))
	if class == "" {
		class = sym
	}

	if sym != "SPX" {
		classed, err := c.FetchOptionExpiryStrikesClassed(sym, 10*time.Second)
		if err != nil {
			step := strikeStep(spot)
			atm := math.Round(spot/step) * step
			return surface{
				tradingClass: class,
				strikes:      genericRows(atm, step, centre, width),
				warnings: []rpc.DataWarning{{
					Code:     "classed_chain_unavailable",
					Scope:    sym,
					Severity: "data_quality",
					Message:  "Option-chain strike enumeration was unavailable; falling back to a generic strike grid.",
					Impact:   "The displayed strikes may skip actively listed contracts near the money.",
					Action:   "Retry after the security-definition farm recovers; compare the strike grid against TWS.",
				}},
			}, nil
		}
		expiryDate := gammastore.DisplayExpiry(expiryYMD)
		entries := gammastore.NormalisedClassStrikes(classed[expiryDate], sym)
		if len(entries) == 0 {
			return surface{}, badRequest(fmt.Sprintf("expiry %s is not listed for %s", expiryDate, sym))
		}
		entry, auto, err := selectClass(sym, entries, class, requestedClass != "", expiryDate)
		if err != nil {
			return surface{}, err
		}
		out := surface{
			tradingClass: entry.TradingClass,
			strikes:      rowsAround(entry.Strikes, spot, centre, width),
			listed:       entry.Strikes,
		}
		if auto {
			out.warnings = append(out.warnings, rpc.DataWarning{
				Code:     "trading_class_auto",
				Scope:    sym,
				Severity: "info",
				Message:  fmt.Sprintf("%s expiry %s lists multiple trading classes; selected %s automatically.", sym, expiryDate, entry.TradingClass),
				Impact:   "Trading classes can have different listed strikes or session behavior on the same date.",
				Action:   "Pass trading_class when you need a specific class.",
			})
		}
		return out, nil
	}

	expiryDate := gammastore.DisplayExpiry(expiryYMD)
	classed, err := c.FetchOptionExpiryStrikesClassed(sym, 10*time.Second)
	if err != nil {
		step := strikeStep(spot)
		atm := math.Round(spot/step) * step
		return surface{
			tradingClass: class,
			strikes:      genericRows(atm, step, centre, width),
			warnings: []rpc.DataWarning{{
				Code:     "spx_classed_chain_unavailable",
				Scope:    sym,
				Severity: "data_quality",
				Message:  "SPX classed option-chain enumeration was unavailable; falling back to the generic strike grid.",
				Impact:   "SPX/SPXW contract selection may be wrong for daily, weekly, or same-date classed expiries.",
				Action:   "Retry after the security-definition farm recovers; compare the selected trading_class against TWS.",
			}},
		}, nil
	}

	entries := gammastore.NormalisedClassStrikes(classed[expiryDate], sym)
	if len(entries) == 0 {
		return surface{}, badRequest(fmt.Sprintf("expiry %s is not listed for %s", expiryDate, sym))
	}
	entry, auto, err := selectSPXClass(entries, class, requestedClass != "", expiryDate, now)
	if err != nil {
		return surface{}, err
	}
	out := surface{
		tradingClass: entry.TradingClass,
		strikes:      rowsAround(entry.Strikes, spot, centre, width),
		listed:       entry.Strikes,
	}
	if auto {
		out.warnings = append(out.warnings, rpc.DataWarning{
			Code:     "spx_trading_class_auto",
			Scope:    sym,
			Severity: "info",
			Message:  fmt.Sprintf("SPX expiry %s lists multiple trading classes; selected %s automatically.", expiryDate, entry.TradingClass),
			Impact:   "SPX and SPXW can have different settlement conventions and ConIDs on the same date.",
			Action:   "Pass trading_class when you need a specific SPX class.",
		})
	}
	return out, nil
}

func selectClass(symbol string, entries []ibkrlib.ExpiryClassedStrikes, class string, explicit bool, expiryDate string) (ibkrlib.ExpiryClassedStrikes, bool, error) {
	if explicit {
		for _, entry := range entries {
			if entry.TradingClass == class {
				return entry, false, nil
			}
		}
		return ibkrlib.ExpiryClassedStrikes{}, false, badRequest(fmt.Sprintf("trading_class %s is not listed for %s expiry %s; available classes: %s", class, symbol, expiryDate, strings.Join(classNames(entries), ", ")))
	}
	entry, auto := gammastore.DefaultClassStrikes(entries, class, symbol)
	return entry, auto, nil
}

func selectSPXClass(entries []ibkrlib.ExpiryClassedStrikes, class string, explicit bool, expiryDate string, now time.Time) (ibkrlib.ExpiryClassedStrikes, bool, error) {
	if explicit {
		for _, entry := range entries {
			if entry.TradingClass == class {
				return entry, false, nil
			}
		}
		return ibkrlib.ExpiryClassedStrikes{}, false, badRequest(fmt.Sprintf("trading_class %s is not listed for SPX expiry %s; available classes: %s", class, expiryDate, strings.Join(classNames(entries), ", ")))
	}
	if len(entries) == 1 {
		return entries[0], false, nil
	}

	loc := marketcal.NewYork()
	if day, parseErr := time.ParseInLocation("2006-01-02", expiryDate, loc); parseErr == nil && now.In(loc).Format("2006-01-02") == expiryDate {
		spxCutoff := gammastore.ClassSettlementInstant("SPX", day.Year(), day.Month(), day.Day(), loc).Add(gammastore.ClassSettlementBuffer)
		if now.In(loc).After(spxCutoff) {
			if entry, ok := gammastore.ClassStrikes(entries, "SPXW"); ok {
				return entry, true, nil
			}
		}
	}
	if entry, ok := gammastore.ClassStrikes(entries, "SPX"); ok {
		return entry, true, nil
	}
	if entry, ok := gammastore.ClassStrikes(entries, "SPXW"); ok {
		return entry, true, nil
	}
	return entries[0], true, nil
}

// strikeStep picks a sensible strike interval based on spot. Mirrors common
// IBKR option spacings; refined chains use whatever IBKR returns.
func strikeStep(spot float64) float64 {
	switch {
	case spot < 25:
		return 1
	case spot < 100:
		return 2.5
	case spot < 250:
		return 5
	default:
		return 10
	}
}
