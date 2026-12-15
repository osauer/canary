// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"github.com/osauer/canary/v3/internal/broker"
	"github.com/osauer/canary/v3/internal/rpc"
)

func accountSettlementObservation(in *broker.SettlementObservation, provenance broker.Provenance) *rpc.AccountSettlementObservation {
	if in == nil || provenance != broker.ProvenanceRequest {
		return nil
	}
	out := &rpc.AccountSettlementObservation{AsOf: in.AsOf, Callbacks: in.Callbacks, Rows: make([]rpc.AccountSettlementRow, 0, len(in.Rows))}
	for _, row := range in.Rows {
		out.Rows = append(out.Rows, rpc.AccountSettlementRow{Currency: row.Currency, Source: row.Source, Finite: row.Finite})
	}
	return out
}
