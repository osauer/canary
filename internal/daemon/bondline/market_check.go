// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bondline

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The market check waits this long for a lookup that may ask two
// security types; a longer one answers on the next run.
const bondMarketLookupWait = 8 * time.Second

// bondLookupAttemptViews is the wire view of a lookup's attempts: the
// trace's, or, for a lookup that carries none, the attempts its error
// names (without frames).
func bondLookupAttemptViews(trace *ibkrlib.BondLookupTrace, err error) []rpc.BondLookupAttempt {
	var attempts []ibkrlib.BondLookupAttempt
	if trace != nil {
		attempts = trace.Attempts
	} else if lookupErr, ok := errors.AsType[*ibkrlib.BondLookupError](err); ok {
		attempts = lookupErr.Attempts
	}
	if len(attempts) == 0 {
		return nil
	}
	out := make([]rpc.BondLookupAttempt, 0, len(attempts))
	for _, a := range attempts {
		view := rpc.BondLookupAttempt{Form: a.Form, ReqID: a.ReqID, SecType: a.SecType, Symbol: a.Symbol, SecIDType: a.SecIDType, SecID: a.SecID,
			ConID: a.ConID, Exchange: a.Exchange, Currency: a.Currency, Outcome: a.Outcome, Code: a.Code, Message: a.Message, Lines: a.Lines,
			Frames: make([]rpc.BondLookupFrame, 0, len(a.Frames)), FramesOmitted: a.FramesOmitted}
		if view.Outcome == "" {
			view.Outcome = rpc.BondAttemptNoLine
			if a.Code != 0 {
				view.Outcome = rpc.BondAttemptRejected
			}
		}
		for _, f := range a.Frames {
			view.Frames = append(view.Frames, rpc.BondLookupFrame{MsgID: f.MessageID, Kind: f.Kind, Fields: f.Fields, Layout: f.Layout, ConID: f.ConID,
				SecType: f.SecType, Symbol: f.Symbol, CUSIP: f.CUSIP, LocalSymbol: f.LocalSymbol, Exchange: f.Exchange, Currency: f.Currency,
				Maturity: f.Maturity, Code: f.Code, Line: f.Line, Complete: f.Complete, Note: f.Note})
		}
		out = append(out, view)
	}
	return out
}

// MarketSecTypes are the security types the market check asks, in
// order: the requested one (BOND when none), then the types of the
// vocabulary bill the identifier would be, with a note naming why.
func MarketSecTypes(requested, idType, id string) ([]string, string, error) {
	first := strings.ToUpper(strings.TrimSpace(requested))
	if first == "" {
		first = ibkrlib.SecTypeBond
	}
	if !ibkrlib.IsBillOrBond(first) {
		return nil, "", fmt.Errorf("security type %q is neither BILL nor BOND", requested)
	}
	secTypes := []string{first}
	instrument := IdentifierInstrument(idType, id)
	if instrument == "" {
		return secTypes, "", nil
	}
	var added []string
	for _, secType := range InstrumentSecTypes(instrument) {
		if !slices.Contains(secTypes, secType) {
			secTypes = append(secTypes, secType)
			added = append(added, secType)
		}
	}
	if len(added) == 0 {
		return secTypes, "", nil
	}
	return secTypes, fmt.Sprintf("asked as %s, then as %s: %s %s reads as a %s bill, which Canary asks as %s", first, strings.Join(added, " and "),
		idType, id, instrument, strings.Join(InstrumentSecTypes(instrument), " then ")), nil
}

// MarketCheck is the handler's read: contract details, then one quote.
func MarketCheck(ctx context.Context, dir *Directory, idType, id, ccy string, secTypes []string, timeout time.Duration, now time.Time) *rpc.MarketBondResult {
	res := &rpc.MarketBondResult{Identifier: id, IdentifierType: idType, Currency: ccy, SecTypes: slices.Clone(secTypes), AsOf: now}
	entry, err := dir.lookupEntry(ctx, ibkrlib.BondContractRequest{IDType: idType, ID: id, Currency: ccy, SecTypes: secTypes}, bondMarketLookupWait)
	res.Attempts = bondLookupAttemptViews(entry.trace, err)
	res.LookupAsOf = entry.at
	if entry.trace != nil {
		res.ServerVersion = entry.trace.ServerVersion
	}
	if err != nil {
		res.Reason = "contract details: " + LookupReason(err)
		return res
	}
	line, n, err := Pick(entry.lines, ccy, 0)
	res.Lines = n
	if err != nil {
		res.Reason = "contract details: " + err.Error()
		return res
	}
	res.Resolved = true
	view := ContractView(line, marketcal.UTCDay(now))
	res.Contract = &view
	res.Session = SessionOf(&line, InstrumentOf(line), now)
	quoteCtx, cancel := context.WithTimeout(ctx, timeout+2*time.Second)
	defer cancel()
	q, err := dir.QuoteFor(quoteCtx, line)
	if err != nil {
		res.Reason = "quote: " + LookupReason(err)
		return res
	}
	res.Quote, res.Quoted = &q, q.HasPrice()
	if !res.Quoted {
		res.Reason = "quote: " + q.StaleReason
	}
	return res
}
