// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"fmt"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// StagedCommitments adds the cash each waiting staged buy commits, as a
// working buy commits it: quantity x limit x multiplier (a roll's limit is
// its net price paid) and the broker's
// commission bound from its review. A buy without a recorded bound (staged
// by an older build) leaves its currency's commitments
// unknown, as a working buy without one does.
func StagedCommitments(c *Commitments, staged []rpc.StagedOrder) {
	for _, o := range staged {
		if !strings.EqualFold(strings.TrimSpace(o.Action), rpc.OrderActionBuy) {
			continue
		}
		ccy := wording.Code(o.Currency)
		mult := 1.0
		if o.IsOption() || o.IsRoll() {
			mult = float64(o.Multiplier)
		}
		amount := float64(o.Quantity) * o.LimitPrice * mult
		switch {
		case ccy == "":
			c.Unknown[""] = "a staged buy waiting in TWS carries no currency, so committed cash is unknown"
		case o.FeeUpper == nil || !positiveFinite(amount) || !finite(*o.FeeUpper) || *o.FeeUpper < 0:
			c.Unknown[ccy] = fmt.Sprintf("a staged buy waiting in TWS in %s has no commission bound, so committed cash is unknown", ccy)
		default:
			c.ByCurrency[ccy] += amount + *o.FeeUpper
		}
	}
}

// StagedWorkingBuy is a working broker buy the staging record identifies as
// a transmitted staged order, with the record's commission bound.
type StagedWorkingBuy struct {
	Order ibkrlib.OrderLifecycleEvent
	Fee   float64
}

// TransmittedStagedCommitments counts each matched working buy as a working
// buy is counted (CommitmentsFrom): its remainder at its limit,
// with the whole commission bound kept after a partial fill.
func TransmittedStagedCommitments(c *Commitments, buys []StagedWorkingBuy) {
	for _, b := range buys {
		o := b.Order
		ccy := wording.Code(o.Currency)
		mult, ok := cashMultiplier(strings.ToUpper(strings.TrimSpace(o.SecType)), o.Multiplier, ccy)
		amount := orderbook.BrokerOrderRemaining(o) * o.LimitPrice * mult
		if ccy == "" || !ok || o.OrderType != rpc.OrderTypeLMT || !positiveFinite(amount) || !finite(b.Fee) || b.Fee < 0 {
			c.Unknown[ccy] = fmt.Sprintf("a transmitted staged buy in %s has no bounded cash commitment", ccy)
			continue
		}
		c.ByCurrency[ccy] += amount + b.Fee
	}
}
