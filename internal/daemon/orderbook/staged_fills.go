// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/osauer/canary/v5/internal/rpc"
)

// StagedOrderRefusedPrefix starts the broker status the staging record keeps
// of a refused order.
const StagedOrderRefusedPrefix = "refused by the broker"

// StagedOrderReportedDead reports a staged order the broker itself said is
// over: cancelled or refused. "Inactive" may come back, and an order cleared
// by a person rests on that person's word.
func StagedOrderReportedDead(o rpc.StagedOrder) bool {
	return o.State == rpc.StagedOrderEnded &&
		(strings.EqualFold(o.BrokerStatus, "Cancelled") || strings.EqualFold(o.BrokerStatus, "ApiCancelled") || strings.HasPrefix(o.BrokerStatus, StagedOrderRefusedPrefix))
}

// StagedOrderFills is what a staged order filled: the sum of the executions
// the journal holds under its reference, each counted once. The staging
// record's state is never read for a quantity: the broker reports an order
// reduced in TWS as filled too. The broker's cumulative count must agree with
// the sum, so an execution the journal missed leaves the quantity unknown
// rather than smaller. Zero without an error means no report of a fill.
func StagedOrderFills(rows OrderJournalRows, o rpc.StagedOrder) (float64, error) {
	executions, total, cumulative := map[string]float64{}, 0.0, 0.0
	for ev := range rows.All() {
		if o.OrderRef == "" || ev.OrderRef != o.OrderRef {
			continue
		}
		if ev.Account != "" && !strings.EqualFold(ev.Account, o.Account) || ev.Mode != "" && !strings.EqualFold(ev.Mode, o.Mode) {
			return 0, errors.New("a report of it names another account")
		}
		cumulative = max(cumulative, ev.Filled)
		id := strings.TrimSpace(ev.ExecID)
		if id == "" {
			continue
		}
		if ev.ConID != o.ConID || strings.TrimSpace(ev.ExecSide) == "" || !ExecutionMayBe(ev, o.Action) || !(ev.ExecShares > 0) || math.IsInf(ev.ExecShares, 0) {
			return 0, errors.New("an execution of it does not name its contract, side and quantity")
		}
		if prior, seen := executions[id]; seen {
			if prior != ev.ExecShares {
				return 0, errors.New("an execution of it is reported with two quantities")
			}
			continue
		}
		executions[id] = ev.ExecShares
		total += ev.ExecShares
	}
	if math.Abs(total-cumulative) > 1e-9 {
		return 0, fmt.Errorf("its executions sum to %g and the broker counts %g", total, cumulative)
	}
	return total, nil
}
