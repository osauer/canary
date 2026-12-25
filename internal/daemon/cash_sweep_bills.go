// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/bondsource"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// serverBillSource reads the daemon's own list, directory and quotes.
type serverBillSource struct{ s *Server }

func (src serverBillSource) USBills(now time.Time) ([]bondsource.USBill, time.Time, string) {
	u := src.s.billUniverse()
	bills, at, reason := u.Snapshot(now)
	if reason != "" {
		u.RequestRefresh()
	}
	return bills, at, reason
}

func (src serverBillSource) Lines(ctx context.Context, idType, id, ccy string, secTypes []string) ([]ibkrlib.BondContractDetails, error) {
	return src.s.bondDirectory().Lookup(ctx, ibkrlib.BondContractRequest{IDType: idType, ID: id, Currency: ccy, SecTypes: secTypes}, bondline.DetailsWait)
}

func (src serverBillSource) Quote(ctx context.Context, line ibkrlib.BondContractDetails) (rpc.BondQuote, error) {
	return src.s.bondDirectory().QuoteFor(ctx, line)
}

func (src serverBillSource) Held(ctx context.Context, conID int, ccy string, secTypes []string) ([]ibkrlib.BondContractDetails, error) {
	return src.s.bondDirectory().Lookup(ctx, ibkrlib.BondContractRequest{ConID: conID, Currency: ccy, SecTypes: secTypes}, bondline.DetailsWait)
}

// cashSweepBillSourceFor is the bill source the engine reads: the test
// override, else the server's own, else none.
func (e *proposalEngine) cashSweepBillSourceFor() cashplan.BillSource {
	if e == nil || e.server == nil {
		return nil
	}
	b := e.server.bondSupport()
	b.mu.Lock()
	override := b.source
	b.mu.Unlock()
	if override != nil {
		return override
	}
	return serverBillSource{s: e.server}
}
