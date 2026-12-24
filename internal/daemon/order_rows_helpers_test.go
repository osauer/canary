// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import "github.com/osauer/canary/v5/internal/rpc"

// journalRowsOf retains events as a journal read would, each with a body of
// its own.
func journalRowsOf(events ...orderJournalEvent) orderJournalRows {
	var rows orderJournalRows
	for _, ev := range events {
		at := ev.At
		rows = append(rows, timedRow[orderJournalEvent]{at: at, body: &ev})
	}
	return rows
}

// orderRowsOf retains each order's events as a journal read would.
func orderRowsOf(events map[string][]rpc.OrderEvent) orderEventRows {
	out := orderEventRows{}
	for key, list := range events {
		for _, ev := range list {
			out[key] = append(out[key], timedRow[rpc.OrderEvent]{at: ev.At, body: &ev})
		}
	}
	return out
}
