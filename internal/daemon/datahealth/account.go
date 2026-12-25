// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package datahealth

import (
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Capture successful producer authority without issuing a second read. Market
// values and account identity never enter the health record.
func (state *Ledger) RecordAccountRead(value any, session broker.Session, binding broker.SessionBinding, clock func() time.Time) {
	var authority *rpc.AccountDataAuthority
	var id, name string
	switch r := value.(type) {
	case *rpc.AccountResult:
		if r == nil {
			return
		}
		authority = r.Authority
		id, name = "account", "Account fields"
	case *rpc.PositionsResult:
		if r == nil {
			return
		}
		authority = r.Authority
		id, name = "positions", "Position and valuation data"
	default:
		return
	}
	if authority == nil || session == nil || !session.Current(binding) {
		return
	}
	row := rpc.UnknownDataSource(id, name, "IBKR", "account_data", "Portfolio display and assessments")
	now := clock()
	row.CheckedAt, row.ReceivedAt, row.ValidUntil = now, authority.AsOf, now.Add(time.Minute)
	row.Detail = string(authority.Reason)
	switch {
	case authority.Availability == rpc.AccountDataUnavailable:
		row.State, row.Receiving = "unavailable", "Producer authority unavailable"
	case authority.Availability == rpc.AccountDataAvailable && authority.Freshness == rpc.AccountDataFreshnessCurrent:
		row.State, row.Receiving = "current", "Current producer authority"
	case authority.Freshness == rpc.AccountDataFreshnessStale:
		row.State, row.Receiving = "limited", "Stale producer authority"
	}
	if row.State == "unavailable" || row.State == "limited" {
		row.ProblemIDs = []string{id}
	}
	row.Action = "Managed by Canary's account-data producer"
	state.record(row, session, binding, true, clock())
}
