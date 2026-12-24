// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import "encoding/json"

// MarshalJSON writes null for each amount the broker did not send, as
// Authority.Fields records it, and never the zero its Go field holds. Without
// Authority.Fields nothing says which amounts were sent, and they are written
// as they are. Decoding null leaves the Go field zero; read Authority.Fields.
func (a AccountResult) MarshalJSON() ([]byte, error) {
	type plain AccountResult
	if a.Authority == nil || a.Authority.Fields == nil {
		return json.Marshal(plain(a))
	}
	f := a.Authority.Fields
	sent := func(ok bool, v float64) *float64 {
		if !ok {
			return nil
		}
		return &v
	}
	return json.Marshal(struct {
		plain
		NetLiquidation       *float64 `json:"net_liquidation"`
		BuyingPower          *float64 `json:"buying_power"`
		AvailableFunds       *float64 `json:"available_funds"`
		ExcessLiquidity      *float64 `json:"excess_liquidity"`
		TotalCash            *float64 `json:"total_cash"`
		MaintenanceMargin    *float64 `json:"maintenance_margin"`
		InitialMargin        *float64 `json:"initial_margin"`
		GrossPositionValue   *float64 `json:"gross_position_value"`
		UnrealizedPnL        *float64 `json:"unrealized_pnl"`
		RealizedPnL          *float64 `json:"realized_pnl"`
		Cushion              *float64 `json:"cushion"`
		LookAheadInitMargin  *float64 `json:"look_ahead_init_margin"`
		LookAheadMaintMargin *float64 `json:"look_ahead_maint_margin"`
		LookAheadAvailable   *float64 `json:"look_ahead_available_funds"`
		LookAheadExcess      *float64 `json:"look_ahead_excess_liquidity"`
	}{
		plain:                plain(a),
		NetLiquidation:       sent(f.NetLiquidation, a.NetLiquidation),
		BuyingPower:          sent(f.BuyingPower, a.BuyingPower),
		AvailableFunds:       sent(f.AvailableFunds, a.AvailableFunds),
		ExcessLiquidity:      sent(f.ExcessLiquidity, a.ExcessLiquidity),
		TotalCash:            sent(f.TotalCash, a.TotalCash),
		MaintenanceMargin:    sent(f.MaintenanceMargin, a.MaintenanceMargin),
		InitialMargin:        sent(f.InitialMargin, a.InitialMargin),
		GrossPositionValue:   sent(f.GrossPositionValue, a.GrossPositionValue),
		UnrealizedPnL:        sent(f.UnrealizedPnL, a.UnrealizedPnL),
		RealizedPnL:          sent(f.RealizedPnL, a.RealizedPnL),
		Cushion:              sent(f.Cushion, a.Cushion),
		LookAheadInitMargin:  sent(f.LookAheadInitMargin, a.LookAheadInitMargin),
		LookAheadMaintMargin: sent(f.LookAheadMaintMargin, a.LookAheadMaintMargin),
		LookAheadAvailable:   sent(f.LookAheadAvailable, a.LookAheadAvailable),
		LookAheadExcess:      sent(f.LookAheadExcess, a.LookAheadExcess),
	})
}

// AccountCushionPct is excess liquidity as a percentage of net liquidation:
// the broker's own ratio, else the two amounts. Nil means the broker sent
// neither.
func AccountCushionPct(a AccountResult) *float64 {
	if !(a.NetLiquidation > 0) {
		return nil
	}
	ratio, excess := a.Cushion != 0, a.ExcessLiquidity != 0
	if a.Authority != nil && a.Authority.Fields != nil {
		ratio, excess = a.Authority.Fields.Cushion, a.Authority.Fields.ExcessLiquidity
	}
	switch {
	case ratio:
		return new(a.Cushion * 100)
	case excess:
		return new(a.ExcessLiquidity / a.NetLiquidation * 100)
	}
	return nil
}

// AccountLookAheadCushionPct is AccountCushionPct after the next margin
// change. Nil means the broker did not send the look-ahead excess; other
// look-ahead amounts say nothing about it.
func AccountLookAheadCushionPct(a AccountResult) *float64 {
	if !(a.NetLiquidation > 0) {
		return nil
	}
	excess := a.LookAheadExcess != 0
	if a.Authority != nil && a.Authority.Fields != nil {
		excess = a.Authority.Fields.LookAheadExcess
	}
	if !excess {
		return nil
	}
	return new(a.LookAheadExcess / a.NetLiquidation * 100)
}
