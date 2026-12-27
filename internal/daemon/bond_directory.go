// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondfacts"
	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/bondsource"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Read-only bond support (internal-docs/design/cash-sweep.md, Phase B):
// contract details for BILL and BOND lines by ISIN, CUSIP or contract id, a
// short-lived quote per line under the daemon's market-data budget, the
// bill/bond classification of held BILL and BOND rows, and canary market
// --type BILL|BOND. Nothing here builds or sends an order.

// cashSweepBonds holds the daemon's bond directory and US bill universe.
// The zero value is ready; both are built on first use.
type cashSweepBonds struct {
	mu       sync.Mutex
	dir      *bondline.Directory
	universe *bondsource.USBills
	// german keeps the issuer factsheets read for the owner's German bills
	// (bondsource/german_cache.go).
	german bondsource.GermanBills
	// source replaces the bill source the proposal engine reads; nil reads
	// the daemon's own (tests set it).
	source cashplan.BillSource
	// evidence holds the issuer sources a user bond buy is admitted by
	// (bond_evidence.go).
	evidence *bondsource.Issuers
	// yields keeps the daily yield records the console's spread since
	// purchase is read from.
	yields *bondfacts.YieldRecords
}

// Positions wait this long for a cold classification; the lookup goes on
// and the next read finds it.
const bondPositionWait = 1500 * time.Millisecond

// bondSupport returns the server's bond support, building the directory on
// first use.
func (s *Server) bondSupport() *cashSweepBonds {
	if s == nil {
		return nil
	}
	b := &s.accounts.cashSweepB
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.dir == nil {
		b.german.Offline = s.storage.disableMacroSources
		b.dir = bondline.NewDirectory(
			func(ctx context.Context, r ibkrlib.BondContractRequest) ([]ibkrlib.BondContractDetails, *ibkrlib.BondLookupTrace, error) {
				c := s.gatewayConnector()
				if c == nil {
					return nil, nil, ibkrlib.ErrIBKRUnavailable
				}
				lines, trace, err := c.BondContractDetailsTraced(ctx, r, bondline.DetailsWait)
				s.bondEvidenceSupport().NoteFactorPriced(lines)
				return lines, trace, err
			},
			func(ctx context.Context, line ibkrlib.BondContractDetails) (rpc.BondQuote, error) {
				return s.quoteBondLine(ctx, line, bondline.QuoteTimeout)
			},
			nil)
	}
	return b
}

func (s *Server) bondDirectory() *bondline.Directory {
	b := s.bondSupport()
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dir
}

// quoteBondLine reads one quote for a bond line through the subscription
// manager: the line is held only while this read waits, like any snapshot
// quote, and released after. Prices are per 100 of face.
func (s *Server) quoteBondLine(ctx context.Context, line ibkrlib.BondContractDetails, timeout time.Duration) (rpc.BondQuote, error) {
	q := rpc.BondQuote{PriceConvention: rpc.BondPriceConventionPer100}
	c := s.gatewayConnector()
	if c == nil || s.marketCaches.subs == nil {
		return q, ibkrlib.ErrIBKRUnavailable
	}
	contract := ibkrlib.Contract{ConID: line.ConID, Symbol: nonEmptyString(line.Symbol, nonEmptyString(line.CUSIP(), line.ISIN())),
		SecType: ibkrlib.BillOrBondSecType(line.SecType), Exchange: "SMART", Currency: line.Currency}
	key, release, err := s.marketCaches.subs.HoldContract(ctx, contract)
	if err != nil {
		return q, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		release(cleanup)
	}()
	pollErr := ibkrpoll.MarketData(ctx, c, key, time.Now().Add(timeout), func(d *ibkrlib.MarketData) bool {
		return !d.FeedPending && (d.Bid > 0 || d.Ask > 0)
	})
	if d := c.MarketDataSnapshot()[key]; d != nil {
		bondline.FillQuote(&q, d)
	}
	q.AsOf = time.Now().UTC()
	if pollErr != nil && !errors.Is(pollErr, context.DeadlineExceeded) && !q.HasPrice() {
		return q, pollErr
	}
	return q, nil
}

// classifyBondPositions classifies every held BILL or BOND row by its
// contract id, asked as the row's own type first. A row whose details
// cannot be read yet is unresolved and says why.
func (s *Server) classifyBondPositions(ctx context.Context, rows []rpc.PositionView, now time.Time) []rpc.PositionBond {
	var out []rpc.PositionBond
	for _, row := range rows {
		if !ibkrlib.IsBillOrBond(row.SecType) || row.Quantity == 0 {
			continue
		}
		b := rpc.PositionBond{ConID: row.ConID, Symbol: row.Symbol, Currency: normCcy(row.Currency), Class: rpc.BondClassUnresolved,
			Quantity: row.Quantity, Mark: row.Mark, MarketValue: row.MarketValue}
		switch {
		case row.ConID <= 0:
			b.Reason = "the position carries no contract id"
		case b.Currency == "":
			b.Reason = "the position carries no currency"
		default:
			lines, err := s.bondDirectory().Lookup(ctx, ibkrlib.BondContractRequest{ConID: row.ConID, Currency: b.Currency,
				SecTypes: bondline.HeldSecTypes(row.SecType, "")}, bondPositionWait)
			if err == nil {
				var line ibkrlib.BondContractDetails
				if line, _, err = bondline.Pick(lines, b.Currency, row.ConID); err == nil {
					view := bondline.ContractView(line, marketcal.UTCDay(now))
					b.Class, b.ISIN, b.CUSIP, b.Issuer = view.Class, view.ISIN, view.CUSIP, view.Issuer
					b.Maturity, b.DaysToMaturity, b.Coupon = view.Maturity, view.DaysToMaturity, view.Coupon
					if view.Class == rpc.BondClassBill {
						b.Maturity, b.MaturitySource, b.MaturitySourceAsOf, err = cashplan.HeldMaturity(serverBillSource{s}, lines, line, now)
						if err == nil {
							date, _ := time.Parse(time.DateOnly, b.Maturity)
							b.DaysToMaturity = new(marketcal.DaysUntil(marketcal.UTCDay(now), date))
						} else {
							b.Class, b.DaysToMaturity = rpc.BondClassUnresolved, nil
						}
					}
				}
			}
			if b.Currency == "EUR" && row.SecType == ibkrlib.SecTypeBill && b.ISIN == "" {
				if candidate, bindingErr := s.heldGermanBinding(ctx, row, now); bindingErr == nil {
					b.Class, b.ISIN, b.Maturity = rpc.BondClassBill, candidate.ID, candidate.Maturity.Format(time.DateOnly)
					b.ResolutionSource, b.MaturitySource, b.MaturitySourceAsOf = candidate.ResolutionSource, candidate.MaturitySource, candidate.PublicFetchedAt
					b.DaysToMaturity = new(candidate.Days)
					err = nil
				} else {
					b.Class, b.Maturity, b.DaysToMaturity = rpc.BondClassUnresolved, "", nil
					err = bindingErr
				}
			}
			if err != nil {
				b.Reason = "contract details unavailable: " + bondline.LookupReason(err)
			}
		}
		out = append(out, b)
	}
	return out
}

// handleMarketBond resolves one bill or bond by identifier and reads one
// quote: a read-only check. A resolution or quote gap is data (resolved or
// quoted false with a reason), not an error.
func (s *Server) handleMarketBond(ctx context.Context, req *rpc.Request) (*rpc.MarketBondResult, error) {
	var p rpc.MarketBondParams
	if err := decodeFor(api.MarketBond, req.Params, &p); err != nil {
		return nil, err
	}
	idType, id, ccy, err := bondline.IdentifierFor(p.Identifier, p.Currency)
	if err != nil {
		return nil, errBadRequest(err.Error())
	}
	secTypes, note, err := bondline.MarketSecTypes(p.SecType, idType, id)
	if err != nil {
		return nil, errBadRequest(err.Error())
	}
	if s.gatewayConnector() == nil {
		return nil, s.gatewayUnavailableError()
	}
	timeout := bondline.QuoteTimeout
	if p.TimeoutMs > 0 {
		timeout = min(time.Duration(p.TimeoutMs)*time.Millisecond, 10*time.Second)
	}
	res := bondline.MarketCheck(ctx, s.bondDirectory(), idType, id, ccy, secTypes, timeout, time.Now().UTC())
	res.SecTypesNote = note
	return res, nil
}
