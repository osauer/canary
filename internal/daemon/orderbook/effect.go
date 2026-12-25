// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"math"

	"github.com/osauer/canary/v5/internal/rpc"
)

// ClassifyPositionEffect names what taking a position from before to after does
// to it.
func ClassifyPositionEffect(before, after float64) string {
	switch {
	case before == 0 && after > 0:
		return rpc.OrderPositionEffectOpen
	case before > 0 && after > before:
		return rpc.OrderPositionEffectIncrease
	case before > 0 && after > 0 && after < before:
		return rpc.OrderPositionEffectReduce
	case before > 0 && after == 0:
		return rpc.OrderPositionEffectClose
	case before == 0 && after < 0:
		return rpc.OrderPositionEffectOpenShort
	case before >= 0 && after < 0:
		return rpc.OrderPositionEffectFlip
	case before < 0 && after > 0:
		return rpc.OrderPositionEffectFlip
	case before < 0 && after == 0:
		return rpc.OrderPositionEffectClose
	case before < 0 && after < 0 && math.Abs(after) < math.Abs(before):
		return rpc.OrderPositionEffectReduce
	case before < 0 && after < before:
		return rpc.OrderPositionEffectIncrease
	default:
		return rpc.OrderPositionEffectIncrease
	}
}

// StockShortOrFlip reports an effect that leaves a short position where none was.
func StockShortOrFlip(effect string) bool {
	return effect == rpc.OrderPositionEffectFlip || effect == rpc.OrderPositionEffectOpenShort
}

// IsRiskReducing describes the arithmetic effect against the current position.
// It does not itself grant a control exemption: validateOrderRiskAuthority
// admits an apparent exit past a cap only with the evidence it requires,
// including a current all-client open-order snapshot.
func IsRiskReducing(effect string) bool {
	return effect == rpc.OrderPositionEffectClose || effect == rpc.OrderPositionEffectReduce
}

// OptionSellToOpen reports a sale that writes an option.
func OptionSellToOpen(action, effect string) bool {
	return action == rpc.OrderActionSell && (effect == rpc.OrderPositionEffectOpenShort || effect == rpc.OrderPositionEffectFlip)
}

// OrderOpenCloseForEffect is the broker's open or close mark for an effect.
func OrderOpenCloseForEffect(effect string) string {
	switch effect {
	case rpc.OrderPositionEffectClose, rpc.OrderPositionEffectReduce:
		return "C"
	default:
		return "O"
	}
}
