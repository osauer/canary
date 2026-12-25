// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderprice

import (
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Volatility is how far a stock moves in a day, and what was missing when that
// could not be measured.
type Volatility struct {
	ATR14          *float64
	ATRPct         *float64
	AsOf           time.Time
	MissingReasons []string
}

const (
	sizingMethod     = "atr-spread-policy"
	sizingVersion    = "stock-trail-sizing-v1"
	atrMultiplier    = 1.2
	spreadMultiplier = 3.0
)

// StockTrailSizing works out how wide a stock's stop trails: the policy's
// default, the average true range or the spread, whichever asks for most,
// inside the policy's bounds.
func StockTrailSizing(cfg policyfiles.TrailAsset, row rpc.PositionView, reference float64, source string, refAt time.Time, vol Volatility, now time.Time) *rpc.TradeProposalTrailSizing {
	fallbackPct := cfg.FallbackPct
	if fallbackPct <= 0 {
		fallbackPct = 10
	}
	sizing := &rpc.TradeProposalTrailSizing{
		Method:            sizingMethod,
		Version:           sizingVersion,
		ReferenceSource:   source,
		ReferenceAsOf:     refAt,
		PolicyMinPct:      cfg.MinPct,
		PolicyDefaultPct:  cfg.DefaultPct,
		PolicyFallbackPct: fallbackPct,
		PolicyMaxPct:      cfg.MaxPct,
		ATRMultiplier:     new(atrMultiplier),
		SpreadMultiplier:  new(spreadMultiplier),
		SpreadPct:         cloneFloat64Ptr(row.SpreadPct),
		MissingReasons:    append([]string(nil), vol.MissingReasons...),
		AsOf:              now,
	}
	if reference > 0 {
		sizing.ReferencePrice = new(reference)
	}
	if vol.ATR14 != nil && vol.ATRPct != nil && *vol.ATRPct > 0 {
		sizing.ATR14 = cloneFloat64Ptr(vol.ATR14)
		sizing.ATRPct = cloneFloat64Ptr(vol.ATRPct)
		sizing.AsOf = nonZeroTime(vol.AsOf, now)
		atrCandidate := *vol.ATRPct * atrMultiplier
		sizing.ATRCandidatePct = new(atrCandidate)
	}
	if row.SpreadPct != nil && *row.SpreadPct > 0 {
		spreadFloor := *row.SpreadPct * spreadMultiplier
		sizing.SpreadFloorPct = new(spreadFloor)
	}
	chosen, selected := fallbackPct, "fallback"
	if sizing.ATRCandidatePct != nil {
		chosen, selected = cfg.DefaultPct, "policy_default"
		if *sizing.ATRCandidatePct > chosen {
			chosen, selected = *sizing.ATRCandidatePct, "atr"
		}
	}
	if sizing.SpreadFloorPct != nil && *sizing.SpreadFloorPct > chosen {
		chosen, selected = *sizing.SpreadFloorPct, "spread_floor"
	}
	if chosen < cfg.MinPct {
		chosen = cfg.MinPct
		selected = "policy_min"
	}
	if chosen > cfg.MaxPct {
		chosen = cfg.MaxPct
		sizing.Capped = true
	}
	sizing.ChosenPct = chosen
	sizing.SelectedBy = selected
	sizing.Fallback = selected == "fallback"
	if sizing.Fallback {
		sizing.DataQuality = "fallback"
		if len(sizing.MissingReasons) == 0 {
			sizing.MissingReasons = append(sizing.MissingReasons, "atr_14_unavailable")
		}
	} else if len(sizing.MissingReasons) > 0 {
		sizing.DataQuality = "partial"
	} else {
		sizing.DataQuality = "ok"
	}
	return sizing
}

func nonZeroTime(v, fallback time.Time) time.Time {
	if v.IsZero() {
		return fallback
	}
	return v
}

// FirstSizing is a copy of the first sizing given, or nil.
func FirstSizing(in []*rpc.TradeProposalTrailSizing) *rpc.TradeProposalTrailSizing {
	if len(in) == 0 {
		return nil
	}
	return CloneSizing(in[0])
}

// ApplyPercentTrail sends the option profit-lock distance as
// IBKR's broker-managed percentage trail. initialAmount is the exact-tick
// activation distance used to seed and verify the initial stop; it is not sent
// as a second trail field because IBKR requires amount xor percentage.
func ApplyPercentTrail(p *rpc.TradeProposal, orderType string, pct, initialAmount, reference float64, action string, limitOffset float64) {
	if p == nil {
		return
	}
	p.OrderType = strings.ToUpper(strings.TrimSpace(orderType))
	p.Trail = &rpc.OrderTrailSpec{
		Basis:            rpc.OrderTrailBasisInstrumentPrice,
		OffsetType:       rpc.OrderTrailOffsetPercent,
		TrailingPercent:  cloneFloat64Ptr(&pct),
		InitialStopPrice: TrailStart(action, reference, initialAmount, p.Contract),
	}
	if strings.EqualFold(p.OrderType, rpc.OrderTypeTRAILLIMIT) && limitOffset > 0 {
		p.Trail.LimitOffset = cloneFloat64Ptr(&limitOffset)
	}
	p.LimitPrice = nil
}

// ApplyTrail puts a trail of pct of the reference on a proposal, as an amount
// on the venue's grid; without a reference the percentage itself trails.
func ApplyTrail(p *rpc.TradeProposal, orderType string, pct, reference float64, action string, limitOffset float64) {
	if p == nil {
		return
	}
	p.OrderType = strings.ToUpper(strings.TrimSpace(orderType))
	if p.OrderType == "" {
		p.OrderType = rpc.OrderTypeTRAIL
	}
	trail := &rpc.OrderTrailSpec{
		Basis:      rpc.OrderTrailBasisInstrumentPrice,
		OffsetType: rpc.OrderTrailOffsetPercent,
	}
	if reference > 0 {
		amount := CeilToTick(reference*pct/100, StopTick(p.Contract, reference))
		trail.OffsetType = rpc.OrderTrailOffsetAmount
		trail.TrailingAmount = cloneFloat64Ptr(&amount)
		trail.InitialStopPrice = TrailStart(action, reference, amount, p.Contract)
	} else {
		trail.TrailingPercent = cloneFloat64Ptr(&pct)
	}
	if strings.EqualFold(p.OrderType, rpc.OrderTypeTRAILLIMIT) && limitOffset > 0 {
		trail.LimitOffset = cloneFloat64Ptr(&limitOffset)
	}
	p.Trail = trail
	if IsTrail(p.OrderType) {
		p.LimitPrice = nil
	}
}

// TrailDetail is the detail line that names a trail.
func TrailDetail(pct float64, trail *rpc.OrderTrailSpec, currency string) string {
	return trailDetail("trail", pct, trail, currency)
}

// PremiumTrailDetail is TrailDetail for a trail on an option's premium.
func PremiumTrailDetail(pct float64, trail *rpc.OrderTrailSpec, currency string) string {
	return trailDetail("premium trail", pct, trail, currency)
}

func trailDetail(label string, pct float64, trail *rpc.OrderTrailSpec, currency string) string {
	if trail != nil && trail.TrailingAmount != nil {
		unit := strings.ToUpper(strings.TrimSpace(currency))
		if unit == "" {
			unit = "currency"
		}
		return fmt.Sprintf("%s=%.1f%% initial -> fixed %.2f %s broker trail", label, pct, *trail.TrailingAmount, unit)
	}
	return fmt.Sprintf("%s=%.1f%%", label, pct)
}

// StopReference is the price a stop on a held row is measured from, where it
// comes from and when it was read: the side of the market the stop would trade
// against, else the last price known.
func StopReference(row rpc.PositionView, action string) (float64, string, time.Time) {
	at := row.QuotePriceAt
	if at.IsZero() {
		at = row.PriceAt
	}
	if strings.EqualFold(action, rpc.OrderActionBuy) {
		if row.Ask != nil && *row.Ask > 0 {
			return *row.Ask, "ask", at
		}
	} else if row.Bid != nil && *row.Bid > 0 {
		return *row.Bid, "bid", at
	}
	if row.QuotePrice != nil && *row.QuotePrice > 0 {
		source := strings.TrimSpace(row.QuotePriceSource)
		if source == "" {
			source = "quote_price"
		}
		return *row.QuotePrice, source, row.QuotePriceAt
	}
	if row.Mark > 0 {
		return row.Mark, "mark", row.PriceAt
	}
	if row.ValuationMark > 0 {
		return row.ValuationMark, "valuation_mark", row.PriceAt
	}
	return 0, "", time.Time{}
}

// CompleteSizing records in a sizing the amount and the first stop its trail
// landed on.
func CompleteSizing(sizing *rpc.TradeProposalTrailSizing, trail *rpc.OrderTrailSpec) {
	if sizing == nil || trail == nil {
		return
	}
	sizing.ChosenAmount = cloneFloat64Ptr(trail.TrailingAmount)
	if trail.InitialStopPrice > 0 {
		sizing.InitialStopPrice = new(trail.InitialStopPrice)
	}
}

// SizingDetail is the detail line that says what set the width of a trail.
func SizingDetail(sizing *rpc.TradeProposalTrailSizing) string {
	if sizing == nil {
		return ""
	}
	if sizing.Fallback {
		fallbackPct := sizing.PolicyFallbackPct
		if fallbackPct <= 0 {
			fallbackPct = sizing.ChosenPct
		}
		return fmt.Sprintf("trail_sizing=fallback %.1f%%: ATR unavailable, %.1f%% policy fallback used", sizing.ChosenPct, fallbackPct)
	}
	if sizing.Capped {
		return fmt.Sprintf("trail_sizing=%s %.1f%% capped at policy max %.1f%%", sizing.SelectedBy, sizing.ChosenPct, sizing.PolicyMaxPct)
	}
	if sizing.SelectedBy != "" {
		return fmt.Sprintf("trail_sizing=%s %.1f%%", sizing.SelectedBy, sizing.ChosenPct)
	}
	return ""
}

func optionTrailReference(row rpc.PositionView, action string) (reference float64, spreadAbs float64, ok bool) {
	if row.OptionBid == nil || row.OptionAsk == nil || *row.OptionBid <= 0 || *row.OptionAsk <= 0 || *row.OptionAsk < *row.OptionBid {
		return 0, 0, false
	}
	spreadAbs = *row.OptionAsk - *row.OptionBid
	if strings.EqualFold(action, rpc.OrderActionBuy) {
		return *row.OptionAsk, spreadAbs, true
	}
	return *row.OptionBid, spreadAbs, true
}

// IsTrail reports whether an order type trails.
func IsTrail(orderType string) bool {
	switch strings.ToUpper(strings.TrimSpace(orderType)) {
	case rpc.OrderTypeTRAIL, rpc.OrderTypeTRAILLIMIT:
		return true
	default:
		return false
	}
}

// CloneSizing copies a sizing.
func CloneSizing(in *rpc.TradeProposalTrailSizing) *rpc.TradeProposalTrailSizing {
	if in == nil {
		return nil
	}
	out := *in
	out.ReferencePrice = cloneFloat64Ptr(in.ReferencePrice)
	out.ChosenAmount = cloneFloat64Ptr(in.ChosenAmount)
	out.InitialStopPrice = cloneFloat64Ptr(in.InitialStopPrice)
	out.ATR14 = cloneFloat64Ptr(in.ATR14)
	out.ATRPct = cloneFloat64Ptr(in.ATRPct)
	out.ATRMultiplier = cloneFloat64Ptr(in.ATRMultiplier)
	out.ATRCandidatePct = cloneFloat64Ptr(in.ATRCandidatePct)
	out.SpreadPct = cloneFloat64Ptr(in.SpreadPct)
	out.SpreadMultiplier = cloneFloat64Ptr(in.SpreadMultiplier)
	out.SpreadFloorPct = cloneFloat64Ptr(in.SpreadFloorPct)
	out.MissingReasons = append([]string(nil), in.MissingReasons...)
	return &out
}

// TIFDetail spells out the lifetime consequence of the bucket
// TIF on the proposal itself, where the operator reviews it.
func TIFDetail(tif string, optionPremiumTrail bool) string {
	if strings.EqualFold(tif, rpc.OrderTIFGTC) {
		if optionPremiumTrail {
			return "tif=GTC: stop persists until filled or cancelled; theta decay alone walks the premium into the stop eventually"
		}
		return "tif=GTC: stop persists across sessions until filled or cancelled"
	}
	if optionPremiumTrail {
		return "tif=DAY: option trail expires at the session close and provides no overnight order; GTC is unsupported in option-exit V1"
	}
	return "tif=DAY: stop expires at the session close and does not cover overnight gaps; set tif = \"GTC\" in [buckets.trailing_stop] to persist"
}
