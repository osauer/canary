package daemon

import (
	"context"
	"fmt"
	"strings"

	"github.com/osauer/canary/v3/internal/rpc"
	ibkrlib "github.com/osauer/canary/v3/pkg/ibkr"
)

// previewUncoveredShortCode marks a hand-placed order refused because it
// would take the cover from a short option.
const previewUncoveredShortCode = "uncovered_short_option"

// uncoveredShortBlocker refuses a single-contract order that would leave more
// short options of a right uncovered than before it: the sale of a long
// option held against a sold one, or of the shares under sold calls (or the
// buy-back of short shares under sold puts).
//
// Owner decision 2026-12-06 15:12 CET, on an outside review's finding that a
// hand-placed order could leg out of a defined-risk spread: "yes" to "have
// Canary refuse it". It goes further than the decision of 2026-10-07 09:51
// CEST ("Keep the cap"), which only withheld the delta-reducing exemption
// from such an order, so one under the cap went out. That rule stays as it
// is for every path; this one is asked only for an order the owner places
// by hand (handleOrderPreview), at preview and again when it is sent or
// modified. The proposal book holds strategy legs itself
// (holdStrategyLegs), and the mandate's forced reduction, the protective
// stops, the owner queue and the exit plans are not judged here.
//
// Cover is counted as the cap rule counts it (uncoveredShares): a long
// option covers a short one of the same right that expires no later, shares
// cover calls. It reads quantities, right and expiry only, so a book with no
// Greeks is judged the same. What an order opens is not this rule's: a sale
// that opens a short option is left to the rules that already judge it. A
// combo is judged by the strategy path. Positions that are not current, or
// not this account's, cannot show the cover, and the order waits for a
// current read.
func uncoveredShortBlocker(pos *rpc.PositionsResult, scope brokerStateScope, draft rpc.OrderDraft) *rpc.TradingBlocker {
	underlying := normSym(draft.Contract.Symbol)
	option := strings.EqualFold(strings.TrimSpace(draft.Contract.SecType), "OPT")
	if draft.StrategyGroup != nil || draft.Quantity <= 0 || draft.Contract.ConID <= 0 || underlying == "" || (!option && !isStockLikeRiskSecType(draft.Contract.SecType)) {
		return nil
	}
	wait := func(why string) *rpc.TradingBlocker {
		message := "Canary cannot tell whether this order takes the cover from a short option: " + why + "; preview again"
		return &rpc.TradingBlocker{Code: previewUncoveredShortCode, Message: message, Action: "Preview the order again once positions are current."}
	}
	switch {
	case pos == nil || !currentPortfolioAuthority(pos.Authority):
		return wait("it has no current positions")
	case !strings.EqualFold(strings.TrimSpace(pos.Authority.Scope.AccountID), strings.TrimSpace(scope.Account)) ||
		!strings.EqualFold(strings.TrimSpace(pos.Authority.Scope.AccountMode), strings.TrimSpace(scope.Mode)):
		return wait("the positions it read are not this account's")
	}
	cover := deltaCoverage{Shares: map[int]float64{}}
	before, held := 0.0, false
	for _, row := range pos.Stocks {
		if normSym(row.Symbol) != underlying || row.Quantity == 0 || ibkrlib.IsBillOrBond(row.SecType) || !rpc.PositionQuotesAsStock(row) {
			continue
		}
		cover.Shares[row.ConID] += row.Quantity
		if !option && row.ConID == draft.Contract.ConID {
			before, held = cover.Shares[row.ConID], true
		}
	}
	for _, row := range pos.Options {
		if normSym(row.Symbol) != underlying || row.Quantity == 0 {
			continue
		}
		cover.Options = append(cover.Options, deltaCoverLeg{ConID: row.ConID, Right: strings.ToUpper(strings.TrimSpace(row.Right)), Expiry: row.Expiry, Quantity: row.Quantity, Multiplier: float64(optionMultiplier(row))})
		if option && row.ConID == draft.Contract.ConID {
			before, held = before+row.Quantity, true
		}
	}
	if !held {
		return nil // nothing held in this contract: the order opens, and takes no cover away
	}
	after := before + float64(draft.Quantity)
	verb := "buy-back"
	if strings.EqualFold(strings.TrimSpace(draft.Action), rpc.OrderActionSell) {
		after, verb = before-float64(draft.Quantity), "sale"
	}
	changes := []deltaChange{{ConID: draft.Contract.ConID, Contract: draft.Contract, Action: draft.Action, Before: before, After: after}}
	callsBefore, putsBefore := cover.uncovered(nil)
	callsAfter, putsAfter := cover.uncovered(changes)
	refuse := func(n float64, kind string) *rpc.TradingBlocker {
		count := deltaContracts(n)
		if count != "1" {
			kind += "s"
		}
		return &rpc.TradingBlocker{Code: previewUncoveredShortCode,
			Message: fmt.Sprintf("this %s would leave %s short %s on %s uncovered; Canary does not send a hand-placed order that takes the cover from a short option", verb, count, kind, underlying),
			Action:  "Close the legs together as one combo order, or buy the short options back first."}
	}
	switch {
	case callsAfter > callsBefore+1e-9:
		return refuse(callsAfter, "call")
	case putsAfter > putsBefore+1e-9:
		return refuse(putsAfter, "put")
	}
	return nil
}

// uncoveredShortRefusal asks uncoveredShortBlocker for a hand-placed order,
// from one current positions read. Only an order that can take cover away
// reaches the read: a sale out of a long position, or a buy-back of short
// shares, by the position the preview itself measured. Every other order (a
// purchase, a sale that opens, an option bought back) is answered without
// one, so an unreadable positions list never stands in its way. A test that
// replaced the broker behind previews without a positions seam keeps the
// rule out of its way, as previewSession does.
func (s *Server) uncoveredShortRefusal(ctx context.Context, status rpc.TradingStatus, draft rpc.OrderDraft, position rpc.OrderPositionImpact, handPlaced bool) error {
	if s == nil || !handPlaced || draft.StrategyGroup != nil || draft.Contract.ConID <= 0 {
		return nil
	}
	sells := strings.EqualFold(strings.TrimSpace(draft.Action), rpc.OrderActionSell)
	sellsLong := sells && position.Before > 0
	buysBackShortShares := !sells && position.Before < 0 && isStockLikeRiskSecType(draft.Contract.SecType)
	if !sellsLong && !buysBackShortShares {
		return nil
	}
	var pos *rpc.PositionsResult
	var err error
	switch {
	case s.orderDeltaPositionsForTest != nil:
		pos, err = s.orderDeltaPositionsForTest(ctx)
	case s.hasOrderPreviewBrokerTestSeam():
		return nil
	default:
		readCtx, cancel := requestCtx(ctx, rpc.MethodPositionsList)
		defer cancel()
		pos, err = s.handlePositionsList(readCtx, &rpc.Request{})
	}
	if err != nil {
		pos = nil
	}
	b := uncoveredShortBlocker(pos, recordScope(status.Broker, status.Account, status.Mode), draft)
	if b == nil {
		return nil
	}
	return refusePreview(errBadRequest(b.Message), *b)
}
