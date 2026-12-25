// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bondfacts

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// benchmarkInstrument names the sovereign bill a vocabulary bill's
// yield is compared against: a BTF against the Bubill nearest in maturity.
// US bills are the USD benchmark and the Bubill the EUR one; UK and
// Canadian bills have no benchmark defined.
var benchmarkInstrument = map[string]string{policyfiles.SweepFRBTF: policyfiles.SweepDEBubill}

// benchmark is the benchmark read for one line: its identity and yield
// now, or why there is none.
type benchmark struct {
	conID       int
	isin        string
	yieldNow    *float64
	view        *rpc.BondBenchmark
	unavailable string
}

// benchmarkStaticReason says why a line has no benchmark at all, before
// any lookup: a coupon bond, a bill outside the vocabulary, a bill that is
// itself its currency's benchmark, or one with no benchmark defined. Empty
// when a benchmark instrument exists.
func benchmarkStaticReason(class, instrument string) string {
	_, ok := benchmarkInstrument[instrument]
	switch {
	case class != rpc.BondClassBill:
		return "no benchmark is read for a coupon bond"
	case instrument == "":
		return "the bill is not one Canary knows a benchmark for"
	case instrument == policyfiles.SweepUSTBill:
		return "US Treasury bills are the USD benchmark; spread does not apply"
	case instrument == policyfiles.SweepDEBubill:
		return "Bubills are the EUR benchmark; spread does not apply"
	case !ok:
		return fmt.Sprintf("no benchmark instrument is defined for %s", instrument)
	}
	return ""
}

// benchmarkFor finds the benchmark bill nearest in maturity, among the
// held book and the sweep policy's EUR bills, and reads its cached quote.
// Only the lines' cached lookups and quotes are read; what is missing is
// requested detached, within the same market-data budget as any bond quote.
func benchmarkFor(ctx context.Context, in Input, b *rpc.PositionBond, instrument string, maturity time.Time, model yieldModel, today time.Time) benchmark {
	if reason := benchmarkStaticReason(b.Class, instrument); reason != "" {
		return benchmark{unavailable: reason}
	}
	benchInstrument := benchmarkInstrument[instrument]
	conv := bondline.ConventionOf(benchInstrument)
	ccy := policyfiles.SweepBillCurrency[benchInstrument]
	type candidate struct {
		line ibkrlib.BondContractDetails
		gap  time.Duration
	}
	var best *candidate
	consider := func(line ibkrlib.BondContractDetails) {
		lineMaturity, ok := line.MaturityDate()
		if !ok || !lineMaturity.After(today) || line.ConID == b.ConID {
			return
		}
		gap := lineMaturity.Sub(maturity)
		if gap < 0 {
			gap = -gap
		}
		if best == nil || gap < best.gap || (gap == best.gap && line.ConID < best.line.ConID) {
			best = &candidate{line: line, gap: gap}
		}
	}
	pending := 0
	for _, held := range in.Held {
		if held.Class != rpc.BondClassBill || held.ConID == b.ConID || bondline.HeldBillInstrument(held, held.Currency) != benchInstrument {
			continue
		}
		lines, err := in.Dir.Lookup(ctx, ibkrlib.BondContractRequest{ConID: held.ConID, Currency: ccy, SecTypes: conv.SecTypes}, lookupWait)
		if err != nil {
			pending++
			continue
		}
		if line, _, err := bondline.Pick(lines, ccy, held.ConID); err == nil {
			consider(line)
		}
	}
	for _, isin := range in.PolicyISINs {
		isin = strings.ToUpper(strings.TrimSpace(isin))
		if bondline.IdentifierInstrument(ibkrlib.BondIdentifierISIN, isin) != benchInstrument {
			continue
		}
		lines, err := in.Dir.Lookup(ctx, ibkrlib.BondContractRequest{IDType: ibkrlib.BondIdentifierISIN, ID: isin, Currency: ccy, SecTypes: conv.SecTypes}, lookupWait)
		if err != nil {
			pending++
			continue
		}
		if line, _, err := bondline.Pick(lines, ccy, 0); err == nil {
			consider(line)
		}
	}
	if best == nil {
		if pending > 0 {
			return benchmark{unavailable: fmt.Sprintf("%d benchmark %s lookup(s) still running; the next read may carry one", pending, conv.SessionLabel)}
		}
		return benchmark{unavailable: fmt.Sprintf("no %s is held or named in the sweep policy to serve as the benchmark", conv.SessionLabel)}
	}
	line := best.line
	view := &rpc.BondBenchmark{ConID: line.ConID, ISIN: line.ISIN(), Issuer: nonEmptyString(line.LongName, line.DescAppend), YieldBasis: model.basis(), Source: benchInstrument}
	if m, ok := line.MaturityDate(); ok {
		view.Maturity = m.Format(time.DateOnly)
	}
	out := benchmark{conID: line.ConID, isin: view.ISIN, view: view}
	quote, have := in.Dir.CachedQuote(line.ConID)
	if !have || quote.AsOf.Before(in.Now.Add(-bondline.QuoteTTL)) {
		in.Dir.RefreshQuoteDetached(line)
	}
	if !have {
		out.unavailable = fmt.Sprintf("benchmark %s quote requested; the next read carries it", view.ISIN)
		view.Note = out.unavailable
		return out
	}
	view.QuoteAsOf = quote.AsOf
	price, source := 0.0, ""
	switch {
	case quote.Bid != nil:
		price, source = *quote.Bid, rpc.BondPriceSourceBid
	case quote.Ask != nil:
		price, source = *quote.Ask, rpc.BondPriceSourceAsk
	case quote.Last != nil:
		price, source = *quote.Last, rpc.BondPriceSourceLast
	default:
		out.unavailable = fmt.Sprintf("benchmark %s quote carries no price: %s", view.ISIN, nonEmptyString(quote.StaleReason, "no price arrived"))
		view.Note = out.unavailable
		return out
	}
	benchModel := yieldModel{class: rpc.BondClassBill, currency: ccy}
	benchModel.maturity, _ = line.MaturityDate()
	y, err := benchModel.yield(price, today)
	if err != nil {
		out.unavailable = fmt.Sprintf("benchmark %s yield cannot be read: %v", view.ISIN, err)
		view.Note = out.unavailable
		return out
	}
	view.YieldPct = &y
	view.Note = "yield read at the benchmark's " + source
	if !quote.Fresh && quote.StaleReason != "" {
		view.Note += "; " + quote.StaleReason
	}
	out.yieldNow = &y
	return out
}
