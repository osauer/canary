// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// previewUncoveredShortCode marks a hand-placed order refused because it
// would take the cover from a short option.
const previewUncoveredShortCode = "uncovered_short_option"

// uncoveredShortBlocker refuses a single-contract order that would leave more
// short options of a right uncovered than before it: the sale of a long
// option held against a sold one, or of the shares under sold calls (or the
// buy-back of short shares under sold puts).
//
// A hand-placed order could otherwise leg out of a defined-risk spread. The
// cap rule only withholds the delta-reducing exemption from such an order,
// so one under the cap would go out. That rule stays as it is for every
// path; this one is asked only for an order the owner places
// by hand (handleOrderPreview), at preview and again when it is sent or
// modified. The proposal book holds strategy legs itself
// (optionexit.HoldStrategyLegs), and the mandate's forced reduction, the protective
// stops, the owner queue and the exit plans are not judged here.
//
// Cover is counted as the cap rule counts it (uncoveredShares): a long option
// covers a short one of the same right that expires no later, shares cover
// calls. It reads quantities, right and expiry only, so a book with no Greeks
// is judged the same. What an order opens is not this rule's: a sale that
// opens a short option is left to the rules that already judge it. A combo is
// judged by the strategy path. Every other working order on the underlying
// that takes cover away counts as filled; open orders that cannot be read ask
// for a new preview. Positions that are not current, or not this account's,
// cannot show the cover, and the order waits for a current read.
func uncoveredShortBlocker(pos *rpc.PositionsResult, scope stateio.BrokerScope, draft rpc.OrderDraft, inv protectiveExitInventory) *rpc.TradingBlocker {
	underlying := normSym(draft.Contract.Symbol)
	option := strings.EqualFold(strings.TrimSpace(draft.Contract.SecType), "OPT")
	if draft.StrategyGroup != nil || draft.Quantity <= 0 || draft.Contract.ConID <= 0 || underlying == "" || (!option && !bookdelta.IsStockType(draft.Contract.SecType)) {
		return nil
	}
	wait := func(why string) *rpc.TradingBlocker {
		message := "Canary cannot tell whether this order takes the cover from a short option: " + why + "; preview again"
		return &rpc.TradingBlocker{Code: previewUncoveredShortCode, Message: message, Action: "Preview the order again once positions are current."}
	}
	switch {
	case pos == nil || !stateio.AccountDataCurrent(pos.Authority):
		return wait("it has no current positions")
	case !strings.EqualFold(strings.TrimSpace(pos.Authority.Scope.AccountID), strings.TrimSpace(scope.Account)) ||
		!strings.EqualFold(strings.TrimSpace(pos.Authority.Scope.AccountMode), strings.TrimSpace(scope.Mode)):
		return wait("the positions it read are not this account's")
	}
	cover := underlyingCover(pos, underlying)
	before, held := 0.0, false
	if option {
		for _, leg := range cover.Options {
			if leg.ConID == draft.Contract.ConID {
				before, held = before+leg.Quantity, true
			}
		}
	} else {
		before, held = cover.Shares[draft.Contract.ConID], cover.Shares[draft.Contract.ConID] != 0
	}
	if !held {
		return nil // nothing held in this contract: the order opens, and takes no cover away
	}
	// Every other working order on the name that takes cover away counts as
	// filled; the order is judged on what it adds to that.
	pending, working, told := workingCoverChanges(cover, underlying, inv)
	if !told {
		return wait("it cannot read every open order on " + underlying)
	}
	after, verb := before+float64(draft.Quantity), "buy-back"
	if strings.EqualFold(strings.TrimSpace(draft.Action), rpc.OrderActionSell) {
		after, verb = before-float64(draft.Quantity), "sale"
	}
	orderChange := bookdelta.Change{ConID: draft.Contract.ConID, Contract: draft.Contract, Action: draft.Action, Before: before, After: after}
	with := bookdelta.WithChanges(pending, []bookdelta.Change{orderChange})
	callsBefore, putsBefore := cover.Uncovered(pending)
	callsAfter, putsAfter := cover.Uncovered(with)
	// Also compare the order directly against held positions alone: when a
	// far-away resting working order already exhausts share cover, callsBefore
	// is already positive and clamping shares at zero would otherwise let a
	// second marketable sale pass with callsAfter == callsBefore.
	callsHeld, putsHeld := cover.Uncovered(nil)
	callsAlone, putsAlone := cover.Uncovered([]bookdelta.Change{orderChange})
	refuse := func(n float64, kind string, fromWorking bool) *rpc.TradingBlocker {
		count := bookdelta.ContractCount(n)
		if count != "1" {
			kind += "s"
		}
		message := fmt.Sprintf("this %s would leave %s short %s on %s uncovered", verb, count, kind, underlying)
		if fromWorking {
			message += ", counting the orders already working on " + underlying
		}
		return &rpc.TradingBlocker{Code: previewUncoveredShortCode,
			Message: message + "; Canary does not send a hand-placed order that takes the cover from a short option",
			Action:  "Close the legs together as one combo order, or buy the short options back first."}
	}
	switch {
	case callsAfter > callsBefore+1e-9:
		return refuse(callsAfter, "call", working)
	case callsAlone > callsHeld+1e-9:
		return refuse(callsAlone, "call", false)
	case putsAfter > putsBefore+1e-9:
		return refuse(putsAfter, "put", working)
	case putsAlone > putsHeld+1e-9:
		return refuse(putsAlone, "put", false)
	}
	return nil
}

// underlyingCover collects the stock and option lines of one underlying as
// the cover rule counts them.
func underlyingCover(pos *rpc.PositionsResult, underlying string) bookdelta.Coverage {
	cover := bookdelta.Coverage{Shares: map[int]float64{}}
	if pos == nil {
		return cover
	}
	for _, row := range pos.Stocks {
		if normSym(row.Symbol) != underlying || row.Quantity == 0 || row.ConID <= 0 || ibkrlib.IsBillOrBond(row.SecType) || !rpc.PositionQuotesAsStock(row) {
			continue
		}
		cover.Shares[row.ConID] += row.Quantity
	}
	for _, row := range pos.Options {
		if normSym(row.Symbol) != underlying || row.Quantity == 0 {
			continue
		}
		cover.Options = append(cover.Options, bookdelta.CoverLeg{ConID: row.ConID, Right: strings.ToUpper(strings.TrimSpace(row.Right)), Expiry: row.Expiry, Quantity: row.Quantity, Multiplier: float64(bookdelta.OptionMultiplier(row))})
	}
	return cover
}

// sharesCoveringShortOptions is how many of a stock line's shares the cover
// rule counts against short options of its underlying: long shares under
// sold calls no long call covers, short shares under sold puts. Zero when
// the book holds none.
//
// A symbol held on several stock lines (a dual listing): each line holds back
// the full number the options need, up to its own size. Were each line to
// take the others as the cover and hold back only the rest, 100 and 100
// shares under one sold call would hold back nothing on either line. Across
// the lines this holds back more than the options need; no pair of stops can
// leave one uncovered.
func sharesCoveringShortOptions(pos *rpc.PositionsResult, row rpc.PositionView) float64 {
	cover := underlyingCover(pos, normSym(row.Symbol))
	if cover.Shares[row.ConID] == 0 {
		return 0
	}
	// Without any shares, what stays uncovered is what the shares cover.
	var flat []bookdelta.Change
	for conID, quantity := range cover.Shares {
		flat = append(flat, bookdelta.Change{ConID: conID, Before: quantity, After: 0})
	}
	// In shares, not contracts: short legs of one right can differ in their
	// multiplier, and a contract count converted back at one of them (the
	// largest) overstated the shares needed.
	callShares, putShares, _, _ := cover.UncoveredShareCounts(flat)
	need := 0.0
	if row.Quantity > 0 {
		need = callShares
	} else if row.Quantity < 0 {
		need = putShares
	}
	return min(math.Abs(row.Quantity), need)
}

// uncoveredShortRefusal asks uncoveredShortBlocker for a hand-placed order,
// from one current positions read. Only an order that can take cover away
// reaches the read: a sale out of a long position, or a buy-back of short
// shares, by the position the preview itself measured. Every other order (a
// purchase, a sale that opens, an option bought back) is answered without
// one, so an unreadable positions list never stands in its way. A test that
// replaced the broker behind previews without a positions seam keeps the
// rule out of its way, as previewSession does.
func (s *Server) uncoveredShortRefusal(ctx context.Context, status rpc.TradingStatus, draft rpc.OrderDraft, position rpc.OrderPositionImpact, handPlaced bool, target orderPreviewReplaceTarget) error {
	if s == nil || (!handPlaced && strings.TrimSpace(draft.Source) != orderbook.SourceReduction) || draft.StrategyGroup != nil || draft.Contract.ConID <= 0 {
		return nil
	}
	sells := strings.EqualFold(strings.TrimSpace(draft.Action), rpc.OrderActionSell)
	sellsLong := sells && position.Before > 0
	buysBackShortShares := !sells && position.Before < 0 && bookdelta.IsStockType(draft.Contract.SecType)
	if !sellsLong && !buysBackShortShares {
		return nil
	}
	pos, skip := s.coverPositions(ctx)
	if skip {
		return nil
	}
	scope := stateio.RecordScope(status.Broker, status.Account, status.Mode)
	// The working orders are read fresh here, at preview and again at the
	// send; the order being changed is left out of them.
	var inv protectiveExitInventory
	var orders []ibkrlib.OrderLifecycleEvent
	journal, journaled := s.journalOrderViewsForInventory()
	if snapshot, got, ierr := s.brokerOpenOrderInventory(ctx, !journaled); ierr == nil && sameBrokerScope(got, scope) {
		inv = protectiveExitInventoryFromSnapshot(snapshot, journal, got, draft, target)
		orders = snapshot.Orders
	}
	// Sold calls working at the broker or waiting staged on the underlying
	// need the shares as held ones do; when what waits cannot be read, the
	// order waits too.
	staged, err := s.waitingStagedOrders(scope, draft.OrderRef, stagedOrderListedRefs(orders, journal.views))
	if err != nil {
		b := rpc.TradingBlocker{Code: previewUncoveredShortCode, Message: "Canary cannot tell whether this order takes the cover from a short option: " + err.Error() + "; preview again",
			Action: "Preview the order again once the record of staged orders can be read."}
		return refusePreview(errBadRequest(b.Message), b)
	}
	pos = withPendingSoldCalls(pos, draft.Contract.Symbol, scope, orders, staged)
	b := uncoveredShortBlocker(pos, scope, draft, inv)
	if b == nil {
		return nil
	}
	return refusePreview(errBadRequest(b.Message), *b)
}

// withPendingSoldCalls returns the positions with every sold call that is
// working at the broker, or waiting staged, on a contract not held long added
// as a short line: once it fills it needs the shares (or a long call) as a
// held short call does. When symbol is non-empty only that underlying is
// added; empty adds every underlying. A working sale of a held long call is
// workingCoverChanges'. Sold puts need no shares and are left out.
func withPendingSoldCalls(pos *rpc.PositionsResult, symbol string, scope stateio.BrokerScope, orders []ibkrlib.OrderLifecycleEvent, staged []rpc.StagedOrder) *rpc.PositionsResult {
	if pos == nil {
		return pos
	}
	filter := normSym(symbol)
	long := map[int]bool{}
	for _, row := range pos.Options {
		if row.Quantity > 0 {
			long[row.ConID] = true
		}
	}
	var add []rpc.PositionView
	pending := func(sym string, conID int, right, expiry string, multiplier int, quantity float64) {
		u := normSym(sym)
		if u == "" || (filter != "" && u != filter) || conID <= 0 || long[conID] || !strings.EqualFold(strings.TrimSpace(right), "C") || !(quantity > 0) {
			return
		}
		add = append(add, rpc.PositionView{Symbol: u, SecType: rpc.SecTypeOption, ConID: conID, Right: "C", Expiry: expiry, Multiplier: multiplier, Quantity: -quantity})
	}
	for _, o := range orders {
		if !orderbook.BrokerOrderWorking(o) || !strings.EqualFold(o.Account, scope.Account) ||
			!strings.EqualFold(o.SecType, "OPT") || !strings.EqualFold(o.Action, rpc.OrderActionSell) {
			continue
		}
		pending(o.Symbol, o.ConID, o.Right, o.Expiry, o.Multiplier, orderbook.BrokerOrderRemaining(o))
	}
	for _, o := range staged {
		if o.IsOption() && strings.EqualFold(o.Action, rpc.OrderActionSell) {
			pending(o.Symbol, o.ConID, o.Right, o.Expiry, o.Multiplier, float64(o.Quantity))
		}
	}
	if len(add) == 0 {
		return pos
	}
	out := *pos
	out.Options = append(slices.Clone(pos.Options), add...)
	return &out
}

// positionsWithPendingSoldCalls returns pos enriched with every working or
// waiting staged sold call on scope so sharesCoveringShortOptions holds back
// their share cover too. Callers pass the result only to cover checks, never
// as held positions for sizing or delta. When book is provided it reuses (or
// populates) the shared open-order read. Fails closed when a connected broker
// (or open-order test seam) cannot read open orders or when the staging record
// cannot be read.
func (s *Server) positionsWithPendingSoldCalls(ctx context.Context, pos *rpc.PositionsResult, scope stateio.BrokerScope, book *protectiveExitBook) (*rpc.PositionsResult, error) {
	if s == nil || pos == nil {
		return pos, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	journal, _ := s.journalOrderViewsForInventory()
	var orders []ibkrlib.OrderLifecycleEvent
	hasBroker := s.testSeams.openOrderInventoryForTest != nil || (s.opendBroker.opend == nil && s.brokerSession() != nil)
	if book != nil {
		if !book.read && hasBroker {
			book.read = true
			waitCtx, cancel := context.WithTimeout(ctx, ordersOpenInventoryWait)
			snapshot, got, err := s.brokerOpenOrderInventory(waitCtx, false)
			cancel()
			if err == nil && sameBrokerScope(got, scope) {
				book.ok, book.snapshot, book.scope = true, snapshot, got
			}
		}
		if hasBroker {
			if !book.ok {
				return nil, fmt.Errorf("the broker's open orders cannot be read")
			}
			orders = book.snapshot.Orders
		}
	} else if hasBroker {
		waitCtx, cancel := context.WithTimeout(ctx, ordersOpenInventoryWait)
		snapshot, got, err := s.brokerOpenOrderInventory(waitCtx, false)
		cancel()
		if err != nil || !sameBrokerScope(got, scope) {
			return nil, fmt.Errorf("the broker's open orders cannot be read")
		}
		orders = snapshot.Orders
	}
	staged, err := s.waitingStagedOrders(scope, "", stagedOrderListedRefs(orders, journal.views))
	if err != nil {
		return nil, err
	}
	return withPendingSoldCalls(pos, "", scope, orders, staged), nil
}

// coverPositions is the current positions read the cover rule judges on;
// nil when it cannot be read. skip is true only for a test that replaced the
// broker behind previews without a positions seam, as previewSession does.
func (s *Server) coverPositions(ctx context.Context) (pos *rpc.PositionsResult, skip bool) {
	var err error
	switch {
	case s.testSeams.orderDeltaPositionsForTest != nil:
		pos, err = s.testSeams.orderDeltaPositionsForTest(ctx)
	case s.hasOrderPreviewBrokerTestSeam():
		return nil, true
	default:
		readCtx, cancel := requestCtx(ctx, rpc.MethodPositionsList)
		defer cancel()
		pos, err = s.handlePositionsList(readCtx, &rpc.Request{})
	}
	if err != nil {
		return nil, false
	}
	return pos, false
}
