// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"sync/atomic"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// ReportWatch keeps every order report the broker sends while it is open. The
// reader of the broker's socket notes them and never waits for it.
type ReportWatch struct{ latest atomic.Pointer[watchedReport] }

type watchedReport struct {
	event  ibkrlib.OrderLifecycleEvent
	before *watchedReport
}

// Note keeps a report. A nil watch keeps none.
func (w *ReportWatch) Note(ev ibkrlib.OrderLifecycleEvent) {
	if w == nil {
		return
	}
	for report := (&watchedReport{event: ev}); ; {
		report.before = w.latest.Load()
		if w.latest.CompareAndSwap(report.before, report) {
			return
		}
	}
}

// OnlyAnswers reports whether the watch heard at least moved reports and each
// was the broker's answer about one of these orders of Canary's own, as they
// were before the watch: none named another order, and none was a fill.
func (w *ReportWatch) OnlyAnswers(own []rpc.OrderView, moved uint64) bool {
	heard := uint64(0)
	for report := w.latest.Load(); report != nil; report = report.before {
		heard++
		ev, answer := report.event, false
		for _, view := range own {
			answer = answer || ev.OrderID > 0 && ev.OrderID == view.ReservedOrderID && (!ev.ClientIDPresent || ev.ClientID == view.ClientID) &&
				(ev.PermID == 0 || view.PermID == 0 || ev.PermID == view.PermID) && ev.Filled <= view.Filled+1e-9
		}
		if !answer || ev.Type == ibkrlib.OrderLifecycleEventExecDetails {
			return false
		}
	}
	return heard >= moved
}
