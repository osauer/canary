// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

type reduceHeldPosition struct {
	contract rpc.ContractParams
	quantity float64
}

func (s *Server) reduceFillBinding() protectionOrderSnapshotBinding {
	binding := s.currentProtectionOrderSnapshotBinding()
	if s.testSeams.reduceFillGenerationForTest != nil {
		binding.generation = s.testSeams.reduceFillGenerationForTest()
	}
	return binding
}

func (s *Server) reduceFillBindingCurrent(binding protectionOrderSnapshotBinding) bool {
	return binding == s.reduceFillBinding() && s.reduceFillSessionCurrent(binding)
}

func (s *Server) reduceFillSessionCurrent(binding protectionOrderSnapshotBinding) bool {
	if s.testSeams.reduceFillSnapshotForTest != nil || (binding.connector == nil && s.hasOrderPreviewBrokerTestSeam()) {
		return true
	}
	return binding.connector != nil && binding.connector.SessionCurrent(binding.session)
}

// fillFrontierError returns err, the refusal of an order whose fill evidence
// is no longer current, as a portfolioMovedError when only the frontier moved:
// the broker reported on some order. A changed session, connection or account
// is not that.
func (s *Server) fillFrontierError(binding protectionOrderSnapshotBinding, err error) error {
	if s.fillFrontierMoved(binding) {
		return &portfolioMovedError{err: err}
	}
	return err
}

// fillFrontierMoved reports that the broker reported on some order since
// binding was taken and that nothing else about it changed.
func (s *Server) fillFrontierMoved(binding protectionOrderSnapshotBinding) bool {
	current := s.reduceFillBinding()
	moved := binding.generation != current.generation
	binding.generation = current.generation
	return moved && binding == current && s.reduceFillSessionCurrent(binding)
}

// A fill can arrive before updatePortfolio changes the held quantity. A new
// valuation tick is not proof that the fill is reflected. For affected lines,
// require a completed, request-correlated positions receipt to agree with
// the stream; do not release filled capacity against an older quantity. The
// lifecycle frontier also binds the read and the eventual first broker byte.
func (s *Server) ensureReduceFillCoherence(ctx context.Context, held []reduceHeldPosition, timeoutMs int) (protectionOrderSnapshotBinding, error) {
	return s.ensureOrderFillCoherence(ctx, held, timeoutMs, "")
}

// ensureOrderFillCoherence also checks purchase fills for premium admission.
// Empty action retains the reducing side selected from each held quantity.
func (s *Server) ensureOrderFillCoherence(ctx context.Context, held []reduceHeldPosition, timeoutMs int, requestedAction string) (protectionOrderSnapshotBinding, error) {
	binding := s.reduceFillBinding()
	inventory, loaded := s.fillJournalAt(binding)
	if !loaded {
		return binding, s.fillFrontierError(binding, fmt.Errorf("%w: reduction fill evidence changed or cannot be read; preview again", ErrTradingDisabled))
	}
	check := make(map[int]float64)
	// Purchase callers supply exactly the contracts with observed fills,
	// including all-client snapshot rows that have no local order token.
	if requestedAction != "" {
		for _, row := range held {
			check[row.contract.ConID] = row.quantity
		}
	}
	for i := range inventory.views {
		view := &inventory.views[i]
		if view.Filled == 0 || !orderbook.ViewInScope(*view, binding.scope) {
			continue
		}
		canarys := view.ReservedOrderID > 0 && view.OrderRef != "" && view.PreviewTokenID != ""
		order := journalOrderIdentity(*view)
		order.Remaining, order.Legs = view.Filled, inventory.legsOf(view)
		for _, row := range held {
			action := requestedAction
			if action == "" {
				action = rpc.OrderActionSell
				if row.quantity < 0 {
					action = rpc.OrderActionBuy
				}
			}
			if !canarys {
				// A person's or another client's order: each execution names
				// its own contract, a combination's legs included.
				if slices.ContainsFunc(inventory.executions.Of(view), func(ev orderbook.OrderJournalEvent) bool {
					return orderbook.ExecutionMayBe(ev, action) && workingOrderIdentity{SecType: ev.SecType, Symbol: ev.Symbol, ConID: ev.ConID}.sameContract(row.contract)
				}) {
					check[row.contract.ConID] = row.quantity
				}
				continue
			}
			quantity := order.competesWith(row.contract, action)
			if math.IsNaN(quantity) || math.IsInf(quantity, 0) {
				return binding, fmt.Errorf("%w: filled combo quantities are unavailable; reconcile orders before reducing", ErrTradingDisabled)
			}
			if quantity > 0 {
				check[row.contract.ConID] = row.quantity
			}
		}
	}
	if len(check) == 0 {
		if !s.reduceFillBindingCurrent(binding) {
			return binding, s.fillFrontierError(binding, fmt.Errorf("%w: broker orders changed during reduction position check; preview again", ErrTradingDisabled))
		}
		return binding, nil
	}
	snapshot, err := s.orderFillPositionsReceipt(ctx, binding, timeoutMs)
	if err != nil {
		return binding, err
	}

	quantities := make(map[int]float64)
	for _, row := range snapshot {
		if row == nil || !strings.EqualFold(row.Account, binding.scope.Account) {
			continue
		}
		if _, wanted := check[row.Contract.ConID]; !wanted {
			continue
		}
		if _, duplicate := quantities[row.Contract.ConID]; duplicate || math.IsNaN(row.Position) || math.IsInf(row.Position, 0) {
			return binding, fmt.Errorf("%w: broker reduction position snapshot is ambiguous", ErrTradingDisabled)
		}
		quantities[row.Contract.ConID] = row.Position
	}
	for conID, quantity := range check {
		if math.Abs(quantities[conID]-quantity) > 1e-9 {
			return binding, fmt.Errorf("%w: the held quantity has not caught up with broker fills; wait for positions to agree before reducing", ErrTradingDisabled)
		}
	}
	return binding, nil
}

// fillJournalAt reads the order journal at the fill frontier binding names; ok
// is false when the frontier moved or the journal cannot be read.
func (s *Server) fillJournalAt(binding protectionOrderSnapshotBinding) (inventory journalInventory, ok bool) {
	ok = s.atFillFrontier(binding, func() (ok bool) {
		inventory, ok = s.journalOrderViewsForInventory()
		return ok
	})
	return inventory, ok
}

// atFillFrontier runs load, a read of the order journal, at the fill frontier
// binding names; false when the frontier moved or load failed.
func (s *Server) atFillFrontier(binding protectionOrderSnapshotBinding, load func() bool) bool {
	if binding.connector == nil {
		// A test that replaced the broker has no callbacks to drain.
		return (s.hasOrderPreviewBrokerTestSeam() || s.testSeams.openOrderInventoryForTest != nil) && load()
	}
	// A callback advances the lifecycle counter before journaling. The
	// exclusive evidence barrier drains that publication before we scan,
	// and validates the frontier captured before the scan began.
	evidence, captured := binding.connector.CaptureBrokerEvidence()
	if !captured || evidence.Session != binding.session || evidence.OrderLifecycleGeneration != binding.generation {
		return false
	}
	return binding.connector.WithStableBrokerEvidence(evidence, load)
}

// errEarlierTryReached ends a basket leg for good: the broker knows an order of
// an earlier try that was believed unsent.
var errEarlierTryReached = errors.New("the broker reported an order of an earlier try of this leg, or the order journal no longer proves that it was not sent")

// earlierTriesUnsent refuses a further try of a basket leg unless every earlier
// one is proven unsent at the fill frontier the order is then bound to. The
// broker's word on an order is noted before the frontier advances for it, so
// one that came earlier is seen here and one that comes later moves the
// frontier, which the last check before the wire refuses.
func (s *Server) earlierTriesUnsent(binding protectionOrderSnapshotBinding, tries []string) error {
	if len(tries) == 0 {
		return nil
	}
	var reached bool
	if !s.atFillFrontier(binding, func() (read bool) { reached, read = s.tryReached(binding, tries); return read }) {
		return s.fillFrontierError(binding, fmt.Errorf("%w: the earlier tries of this leg cannot be read", ErrTradingDisabled))
	}
	if reached {
		return fmt.Errorf("%w: %w", ErrTradingDisabled, errEarlierTryReached)
	}
	return nil
}

// tryReached reports whether an order of any of these tries may have reached
// the broker, by the order journal or by the broker's own word on its order ID;
// read is false when the journal cannot be read.
func (s *Server) tryReached(binding protectionOrderSnapshotBinding, tries []string) (reached, read bool) {
	journal, err := s.readOrderJournal()
	if err != nil {
		return false, false
	}
	for _, token := range tries {
		outcome, orderID := orderbook.OrderJournalTryOutcome(journal.Rows, token)
		reached = reached || outcome != orderbook.OrderSendNone && outcome != orderbook.OrderSendFailedUnsent ||
			orderID > 0 && binding.connector.BrokerNamedOrderID(binding.session, orderID)
	}
	return reached, true
}

// coverFill is one order on an underlying that has filled, in whole or in
// part, as far as the daemon knows: its own, and another client's whose
// executions the broker reports to it or that is still open and partly filled.
type coverFill struct {
	at time.Time // the journal's last word on it; zero for a broker snapshot row
	// soldRight is true when it sold an option of the right that is asked
	// about, or when that cannot be ruled out.
	soldRight bool
}

// coverFills lists the fills on an underlying from the journal and the
// broker's open orders. A combination counts through its legs, an order that is
// not Canary's through its executions. An order or execution whose side, right
// or legs are not told may have sold the right that is asked about.
func coverFills(journal journalInventory, orders []ibkrlib.OrderLifecycleEvent, scope stateio.BrokerScope, underlying, right string) []coverFill {
	otherRight := "C"
	if right == "C" {
		otherRight = "P"
	}
	mayHaveSold := func(secType, action, optionRight string) bool {
		return !bookdelta.IsStockType(secType) && !strings.EqualFold(strings.TrimSpace(action), rpc.OrderActionBuy) &&
			!strings.HasPrefix(strings.ToUpper(strings.TrimSpace(optionRight)), otherRight)
	}
	sold := func(secType, action, optionRight string, legs map[int]rpc.StrategyOrderLeg) bool {
		if !strings.EqualFold(strings.TrimSpace(secType), "BAG") {
			return mayHaveSold(secType, action, optionRight)
		}
		for _, leg := range legs {
			if strings.EqualFold(leg.Contract.SecType, "OPT") && mayHaveSold("OPT", leg.Action, leg.Contract.Right) {
				return true
			}
		}
		return legs == nil
	}
	var out []coverFill
	for i := range journal.views {
		view := &journal.views[i]
		legs, executions := journal.legsOf(view), journal.executions.Of(view)
		onUnderlying := normSym(view.Symbol) == underlying
		for _, leg := range legs {
			onUnderlying = onUnderlying || normSym(leg.Contract.Symbol) == underlying
		}
		for _, ev := range executions {
			onUnderlying = onUnderlying || normSym(ev.Symbol) == underlying
		}
		if !(view.Filled > 0) || !onUnderlying || !orderbook.ViewInScope(*view, scope) {
			continue
		}
		soldRight := false
		if view.Action != "" || len(executions) == 0 {
			soldRight = sold(view.SecType, view.Action, view.Right, legs)
		} else {
			// The row reads as the execution that came last, so each is asked.
			for _, ev := range executions {
				soldRight = soldRight || orderbook.ExecutionMayBe(ev, rpc.OrderActionSell) && sold(ev.SecType, "", ev.Right, legs)
			}
		}
		out = append(out, coverFill{at: view.UpdatedAt, soldRight: soldRight})
	}
	for _, o := range orders {
		if o.Filled > 0 && normSym(o.Symbol) == underlying && scope.AccountMatches(o.Account) {
			out = append(out, coverFill{soldRight: sold(o.SecType, o.Action, o.Right, nil)})
		}
	}
	return out
}

// ensureCoverFillsShown refuses holdings that lag a fill on the underlying of
// an order that can take the cover from its short options of one right. A sale
// is no longer working once it fills, and until the portfolio stream shows it
// the old quantity still reads as cover: the shares and the long call that each
// cover one sold call could both be sold. held are the rows the cover rule
// judges; judged are they with the pending sold calls.
//
// It asks the broker only when the underlying has short options of the right,
// or a fill that may have sold one, and a fill from after the stream's current
// download began. Every line of the underlying must then match a
// request-correlated positions receipt, as a reduction's own line does
// (ensureOrderFillCoherence). It ends by itself with the portfolio update that
// shows the fill. A fill the broker has not reported to the daemon, as another
// client's can be, is not known here.
//
// The two agreeing is no proof that they show the fill: both can be from before
// it, and nothing the stream sends says that it is. A row's own time moves with
// every price, the projection's generation with any line, and a fill that nets
// to nothing moves no quantity. So an agreement lets this order pass and is not
// remembered: the next order asks again, until a new download holds the fill.
func (s *Server) ensureCoverFillsShown(ctx context.Context, held, judged *rpc.PositionsResult, underlying, right string, orders []ibkrlib.OrderLifecycleEvent) error {
	if held == nil || underlying == "" || right == "" {
		return nil // the cover rule itself answers for these
	}
	// The fills are read behind the evidence barrier with or without a short
	// option: a sold call whose callback is still being journaled is the one
	// that no short shows yet. A report on any order overtakes the read, so it
	// is made once more. If that one is overtaken too, a plain read says whether
	// a short option or a possibly sold call is there to uncover, and then the
	// order is refused. Only the leg of a reviewed basket is tried again by
	// itself; whoever placed another order previews it again.
	binding := s.reduceFillBinding()
	journal, ok := s.fillJournalAt(binding)
	if !ok && s.fillFrontierMoved(binding) {
		binding = s.reduceFillBinding()
		journal, ok = s.fillJournalAt(binding)
	}
	overtaken := !ok && s.fillFrontierMoved(binding)
	if overtaken {
		journal, ok = s.journalOrderViewsForInventory()
	}
	if !ok {
		return fmt.Errorf("the orders on %s cannot be read", underlying)
	}
	fills := s.unshownCoverFills(coverFills(journal, orders, binding.scope, underlying, right))
	short := slices.ContainsFunc(bookdelta.UnderlyingCover(judged, underlying).Options, func(leg bookdelta.CoverLeg) bool { return leg.Quantity < 0 && leg.Right == right })
	possible := short || slices.ContainsFunc(fills, func(f coverFill) bool { return f.soldRight })
	if overtaken && possible {
		return fmt.Errorf("the orders on %s changed while it read them", underlying)
	}
	if len(fills) == 0 || !possible {
		return nil
	}
	receipt, err := s.orderFillPositionsReceipt(ctx, binding, 0)
	if err != nil {
		s.debugf("cover on %s: positions after a fill: %v", underlying, err)
		if errors.Is(err, errPositionsNeedNewSession) {
			return errPositionsNeedNewSession
		}
		return fmt.Errorf("an order on %s filled and the broker has not confirmed the holdings after it", underlying)
	}
	if !coverLinesAgree(held, receipt, binding.scope, underlying) {
		return fmt.Errorf("an order on %s filled and the holdings do not show it yet", underlying)
	}
	return nil
}

// coverLinesAgree reports whether every stock and option line of the underlying
// has the same quantity in the held rows and in the broker's receipt.
func coverLinesAgree(held *rpc.PositionsResult, receipt []*ibkrlib.RawPosition, scope stateio.BrokerScope, underlying string) bool {
	left := map[int]float64{}
	for _, row := range append(slices.Clone(held.Stocks), held.Options...) {
		if normSym(row.Symbol) == underlying && (rpc.PositionQuotesAsStock(row) || orderbook.WireSecType(row.SecType) == "OPT") {
			left[row.ConID] += row.Quantity
		}
	}
	for _, row := range receipt {
		if row == nil || !scope.AccountMatches(row.Account) {
			continue
		}
		if _, line := left[row.Contract.ConID]; line || normSym(row.Contract.Symbol) == underlying && (bookdelta.IsStockType(row.Contract.SecType) || row.Contract.SecType == "OPT") {
			left[row.Contract.ConID] -= row.Position
		}
	}
	for _, difference := range left {
		if !(math.Abs(difference) <= 1e-9) {
			return false
		}
	}
	return true
}

// unshownCoverFills leaves out the fills that the stream's current download
// holds.
func (s *Server) unshownCoverFills(fills []coverFill) []coverFill {
	binding := s.reduceFillBinding()
	var downloaded time.Time
	if binding.connector != nil {
		if projection, ok := binding.connector.CapturePortfolioProjectionForSession(binding.session); ok {
			downloaded = projection.Health.RequestedAt
		}
	}
	return slices.DeleteFunc(fills, func(f coverFill) bool { return !f.at.IsZero() && f.at.Before(downloaded) })
}

// errPositionsNeedNewSession is the wait for the holdings after a fill that
// does not end by itself: this broker connection no longer answers for them.
var errPositionsNeedNewSession = errors.New("this broker connection can no longer confirm the holdings after a fill; run canary restart")

// orderFillPositionsReceipt is the request-correlated account receipt shared by
// subset reduction checks and the hedge's complete-book quantity check. It
// never runs under the wire guard; the captured lifecycle frontier must survive
// the request before its quantities can establish admission authority.
func (s *Server) orderFillPositionsReceipt(ctx context.Context, binding protectionOrderSnapshotBinding, timeoutMs int) ([]*ibkrlib.RawPosition, error) {
	var snapshot []*ibkrlib.RawPosition
	var err error
	if s.testSeams.reduceFillSnapshotForTest != nil {
		snapshot, err = s.testSeams.reduceFillSnapshotForTest(ctx, orderPreviewTimeout(timeoutMs))
	} else if binding.connector != nil {
		snapshot, err = binding.connector.RefreshPositionsForSession(ctx, binding.session, orderPreviewTimeout(timeoutMs))
	} else {
		err = fmt.Errorf("broker position snapshot unavailable")
	}
	if errors.Is(err, ibkrlib.ErrPositionsRefreshBlocked) {
		return nil, fmt.Errorf("%w: %w", ErrTradingDisabled, errPositionsNeedNewSession)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: filled reduction position unconfirmed: %v", ErrTradingDisabled, err)
	}
	if !s.reduceFillBindingCurrent(binding) {
		return nil, s.fillFrontierError(binding, fmt.Errorf("%w: broker orders changed during reduction position check; preview again", ErrTradingDisabled))
	}
	return snapshot, nil
}
