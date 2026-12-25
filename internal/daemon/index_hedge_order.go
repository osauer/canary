// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/mandatebook"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The index hedge's order path (internal-docs/design/index-hedge.md). A
// future reaches the broker in two shapes only, both through the one gated,
// device-confirmed path every order takes (preview, WhatIf, signed token,
// admission, wire guard):
//
//   - the hedge: a SELL of the Micro E-mini S&P 500 future the reduce plan
//     sized, previewed by the daemon with hedgeOrderSource, a limit at the
//     bid, good for the day, in US regular hours, with no stop order; it
//     may leave the contract at most [mandate.index_hedge] max_contracts
//     short, and is refused while that table is not written;
//   - its close: a BUY that closes or shrinks a held short of that future,
//     as a percent reduce of the held line (`proposals reduce --con-id ID
//     --include-hedges`) or as the mandate reduction's own row, which buys
//     back what has passed neutral (mandateHedgeCloses). A hedge is never
//     sold automatically; the sale always needs the device.
//
// Every other future order is refused. What bounds cost and risk once a
// hedge sale passes the order cap (whose face-value notional a single Micro
// contract can exceed), with no loss-room or gap-cap test on the sale:
// max_contracts on the
// contract's position after the order, read at preview, admission and the wire
// guard; at submit the whole book's short Micro S&P contracts with Canary's
// working hedge sales; the size to neutral on the kept mandate book, so the
// hedge's loss in a 10% rise is at most the fall's loss it removes, itself at
// most what the bought options are worth; the rule that the sale does not turn
// that rise into a loss on the model's betas (indexHedgeSaleRefusal); a limit at
// the bid, never at market; DAY in regular hours only; the broker WhatIf; and
// the owner's device confirmation of the exact terms. Neutral and the rise are
// read on the book with its working sales (hedgeBookWithWorkingSales). Its worst case is the
// index rising while the names it hedges do not follow: the full short's face
// value times the rise, 10% of up to max_contracts, until the short is bought
// back.

// hedgeOrderSource tags a hedge sale's draft; the token path and the place
// boundary read it to apply the hedge's own checks.
const hedgeOrderSource = "index_hedge"

// hedgeRefreshAction is what the owner does about orders the hedge cannot read.
const hedgeRefreshAction = "Refresh orders and preview the hedge again; nothing was sent."

// isIndexFutureContract reports a Micro E-mini S&P 500 future in USD, the
// one future Canary trades.
func isIndexFutureContract(c rpc.ContractParams) bool {
	return strings.EqualFold(strings.TrimSpace(c.SecType), "FUT") && normSym(c.Symbol) == bookdelta.IndexFutureSymbol && normCcy(c.Currency) == "USD"
}

// normalizePreviewFutureContract holds a future preview to an exact listed
// contract: its ConID, month, exchange and multiplier.
func normalizePreviewFutureContract(in rpc.ContractParams) (rpc.ContractParams, error) {
	out := rpc.ContractParams{ConID: in.ConID, Symbol: normSym(in.Symbol), SecType: "FUT", Exchange: strings.ToUpper(strings.TrimSpace(in.Exchange)),
		Currency: normCcy(in.Currency), Expiry: strings.TrimSpace(in.Expiry), LocalSymbol: strings.TrimSpace(in.LocalSymbol),
		TradingClass: strings.TrimSpace(in.TradingClass), Multiplier: in.Multiplier}
	switch {
	case out.ConID <= 0 || out.Expiry == "" || out.Exchange == "" || out.Exchange == "SMART":
		return rpc.ContractParams{}, errBadRequest("a future preview names its exact contract: con_id, expiry and its exchange")
	case out.Multiplier <= 0:
		return rpc.ContractParams{}, errBadRequest("a future preview carries the contract's multiplier")
	case !isIndexFutureContract(out):
		return rpc.ContractParams{}, errBadRequest("the only future Canary trades is the Micro E-mini S&P 500 (MES, USD) index hedge")
	case in.Right != "" || in.Strike != 0:
		return rpc.ContractParams{}, errBadRequest("a future preview carries no right or strike")
	}
	return out, nil
}

// indexFutureOutsideHoursCode is the future's own session refusal: temporary,
// so an automatic close waits for the next session rather than ending.
const indexFutureOutsideHoursCode = "outside_regular_hours"

// indexFutureSessionRefusal refuses a future order outside the US regular
// session (the hedge is placed in US hours), and when the calendar cannot
// say: the futures trade nearly around the clock, so no quote would refuse it
// later.
func (s *Server) indexFutureSessionRefusal(now time.Time) error {
	session, ok := s.previewSession(marketcal.MarketUSEquity, now)
	message := ""
	switch {
	case !ok || session.State == marketcal.StateUnknown:
		message = "the index hedge trades in US regular hours only, and the official calendar cannot confirm the session now"
	case !session.IsOpen:
		message = "the index hedge trades in US regular hours only: " + sessionClosedPhrase(session)
	default:
		return nil
	}
	return refusePreview(errBadRequest(message), rpc.TradingBlocker{Code: indexFutureOutsideHoursCode, Message: message,
		Action: "Preview the hedge again in US regular hours; nothing was sent."})
}

// indexFuturePreviewRefusal holds a future preview to the two shapes the
// path admits. The order gate (indexFutureOrderRule) holds the sizes.
func indexFuturePreviewRefusal(p rpc.OrderPreviewParams, scope, action, orderType, tif string, position rpc.OrderPositionImpact) error {
	allowance := p.Allowance != nil && strings.EqualFold(strings.TrimSpace(p.Strategy), rpc.OrderStrategyAllowanceLimit)
	switch {
	case scope != rpc.OrderTokenScopePlace:
		return errBadRequest("a future order is placed new; it is never modified")
	case orderType != rpc.OrderTypeLMT || tif != rpc.OrderTIFDay || p.OutsideRTH || p.Trail != nil || p.AttachedStop != nil || p.AdaptivePriority != "":
		return errBadRequest("a future order is a plain limit, good for the day, in regular hours, with no stop")
	case !allowance || p.LimitPrice != nil:
		return errBadRequest("a future order is priced by the daemon from the touch; it takes no limit price")
	}
	switch strings.TrimSpace(p.Source) {
	case hedgeOrderSource:
		if action != rpc.OrderActionSell || p.Allowance.Pct != 0 {
			return errBadRequest("the index hedge sells at the bid")
		}
	case reduceOrderSource, proposalOrderSource:
		if action != rpc.OrderActionBuy || !(position.Before < 0) {
			return errBadRequest("a future reduce only buys back a held short hedge")
		}
	default:
		return errBadRequest("a future is traded only as the index hedge (`proposals reduce --portfolio --mode hedge`) or its close (`proposals reduce --con-id ID --include-hedges`)")
	}
	return nil
}

// indexFutureOrderRule is the order gate's rule for a future, read at
// preview, admission and the wire guard with the position read there: a
// hedge sale may leave the contract at most max_contracts short and needs
// the table; a buy only closes or shrinks a held short. A future that
// passes is exempt from the notional cap (index_hedge_order.go's header
// says what bounds it instead).
func indexFutureOrderRule(limits risk.OrderLimitsInForce, draft rpc.OrderDraft, position rpc.OrderPositionImpact) error {
	if !isIndexFutureContract(draft.Contract) || draft.StrategyGroup != nil {
		return fmt.Errorf("the only future Canary trades is the Micro E-mini S&P 500 index hedge")
	}
	qty := float64(draft.Quantity)
	switch strings.ToUpper(strings.TrimSpace(draft.Action)) {
	case rpc.OrderActionSell:
		switch {
		case draft.Source != hedgeOrderSource:
			return fmt.Errorf("a future sale is placed only as the index hedge")
		case limits.IndexHedgeRefusal != "" || limits.IndexHedgeMaxContracts < 1:
			return fmt.Errorf("%s", nonEmptyString(limits.IndexHedgeRefusal, "placing an index hedge is refused until [mandate.index_hedge] max_contracts is written"))
		case position.Before > 0 || math.Abs(position.After-(position.Before-qty)) > 1e-9:
			return fmt.Errorf("the index hedge sells from no position or a held short, never from a long future")
		case -position.After > float64(limits.IndexHedgeMaxContracts)+1e-9:
			return fmt.Errorf("the hedge would leave %s short %g contracts, above [mandate.index_hedge] max_contracts %d", draft.Contract.LocalSymbol, -position.After, limits.IndexHedgeMaxContracts)
		}
	case rpc.OrderActionBuy:
		if !(position.Before < 0) || position.After > 1e-9 || math.Abs(position.After-(position.Before+qty)) > 1e-9 {
			return fmt.Errorf("a future buy only closes or shrinks a held short hedge")
		}
	default:
		return fmt.Errorf("action must be buy or sell")
	}
	return nil
}

// heldIndexHedge reports a held short of the index future, the line a
// single reduce may buy back.
func heldIndexHedge(row rpc.PositionView) bool {
	return bookdelta.IsIndexFuture(row) && row.Quantity < 0
}

// reduceSingleEligible is reduceEligible plus the held hedge: a percent
// reduce of one line may buy the hedge back; a portfolio sweep never selects
// it (the mandate reduction sizes its own close, mandateHedgeCloses).
func reduceSingleEligible(row rpc.PositionView) bool {
	return reduceEligible(row) || heldIndexHedge(row)
}

// indexHedgeShortHeld is the whole book's short Micro S&P contracts, every
// month together.
func indexHedgeShortHeld(pos *rpc.PositionsResult) float64 {
	if pos == nil {
		return 0
	}
	short := 0.0
	for _, row := range pos.Stocks {
		if heldIndexHedge(row) {
			short -= row.Quantity
		}
	}
	return short
}

// indexHedgeCapRefusal is the submit's whole-book check: the book's short
// Micro S&P contracts, all-client working sales across months and the
// reviewed sale together stay within max_contracts. Admission additionally
// binds the complete positions and commitment evidence through the wire.
func (s *Server) indexHedgeCapRefusal(draft rpc.OrderDraft, heldShort float64) []rpc.TradingBlocker {
	if b := s.brokerPermissionBlocker(draft.Contract); b != nil && draft.Action == rpc.OrderActionSell {
		return []rpc.TradingBlocker{*b}
	}
	var mandateTable *risk.ConstitutionMandate
	if c := s.policies.riskPolicies.snapshot().policy; c != nil {
		mandateTable = c.Mandate
	}
	maxContracts, why := mandateTable.IndexHedgeMaxContracts()
	if why != "" {
		return []rpc.TradingBlocker{{Code: "index_hedge_unplaceable", Message: why, Action: "Write [mandate.index_hedge] max_contracts with a higher policy_version to place a hedge; nothing was sent."}}
	}
	commitments, err := s.indexHedgeCommitments(context.Background(), draft)
	if err != nil {
		return []rpc.TradingBlocker{{Code: "index_hedge_unmeasured", Message: err.Error(), Action: hedgeRefreshAction}}
	}
	committed := 0.0
	for _, leg := range commitments.pending {
		committed -= leg.Quantity
	}
	if total := heldShort + committed + float64(draft.Quantity); total > float64(maxContracts)+1e-9 {
		return []rpc.TradingBlocker{{Code: "index_hedge_over_max", Message: fmt.Sprintf("the book would hold %g Micro S&P contracts short (%g held, %g working sales, %d reviewed), above [mandate.index_hedge] max_contracts %d", total, heldShort, committed, draft.Quantity, maxContracts), Action: "Preview the hedge again for the current book; nothing was sent."}}
	}
	return nil
}

// indexHedgeAuthority binds all months and all clients to one admission.
// The request's broker-write mutex serializes local intents; the lifecycle
// frontier invalidates broker changes. The wire guard only reads this proof.
type indexHedgeAuthority struct {
	heldShort float64
	pending   []mandate.Leg
	lineSales []hedgeLineSale
	orders    protectionOrderSnapshotBinding
}

// hedgeCommitments is what the account's orders commit the hedge to: pending
// is the working sales of the hedge's own future, whose contracts count
// against max_contracts; lineSales is every other working sale, which only
// changes the book the hedge is measured on (hedgeBookWithWorkingSales).
type hedgeCommitments struct {
	pending   []mandate.Leg
	lineSales []hedgeLineSale
	filled    map[int]rpc.ContractParams
	orders    protectionOrderSnapshotBinding
}

// indexHedgeCommitments joins the shared all-client snapshot to durable intents.
// Unacknowledged/uncertain writes retain their capacity; a matched order counts
// once. Pending buys never release capacity for a new short.
func (s *Server) indexHedgeCommitments(ctx context.Context, draft rpc.OrderDraft) (hedgeCommitments, error) {
	before := s.reduceFillBinding()
	snapshot, scope, err := s.brokerOpenOrderInventory(ctx, false)
	if err != nil || !sameBrokerScope(scope, before.scope) || !protectionOrderSnapshotUsable(snapshot, s.orderNow()) {
		return hedgeCommitments{}, fmt.Errorf("complete current hedge order inventory is unavailable")
	}
	journal, err := s.hedgeJournalInventory(before)
	if err != nil {
		return hedgeCommitments{}, err
	}
	read := &hedgeCommitmentRead{draftRef: draft.OrderRef, scope: scope, snapshot: snapshot, journal: journal, seen: map[int]bool{},
		out: hedgeCommitments{filled: map[int]rpc.ContractParams{}, orders: before}}
	if err := read.addWorkingOrders(); err != nil {
		return hedgeCommitments{}, err
	}
	if err := read.addTerminalFills(); err != nil {
		return hedgeCommitments{}, err
	}
	if err := read.addJournalOnly(); err != nil {
		return hedgeCommitments{}, err
	}
	if !s.reduceFillBindingCurrent(before) {
		return hedgeCommitments{}, fmt.Errorf("hedge order evidence changed during admission")
	}
	return read.out, nil
}

// hedgeJournalInventory reads Canary's own order rows at the exact frontier
// the broker's orders were read at: under the connector's evidence barrier,
// or not at all.
func (s *Server) hedgeJournalInventory(before protectionOrderSnapshotBinding) (journalInventory, error) {
	var journal journalInventory
	loaded := false
	load := func() bool { var ok bool; journal, ok = s.journalOrderViewsForInventory(); return ok }
	if before.connector != nil {
		evidence, ok := before.connector.CaptureBrokerEvidence()
		if ok && evidence.Session == before.session && evidence.OrderLifecycleGeneration == before.generation {
			loaded = before.connector.WithStableBrokerEvidence(evidence, load)
		}
	} else if s.hasOrderPreviewBrokerTestSeam() {
		loaded = load()
	}
	if !loaded {
		return journalInventory{}, fmt.Errorf("durable hedge commitments changed or are unavailable")
	}
	return journal, nil
}

// hedgeCommitmentRead is one count of the account's orders for the hedge:
// the broker's snapshot, Canary's journal at the same frontier, which journal
// rows (by index) a working broker order already counted, and the totals so
// far. draftRef is the hedge under admission, which never counts against
// itself.
type hedgeCommitmentRead struct {
	draftRef string
	scope    stateio.BrokerScope
	snapshot ibkrlib.OpenOrderSnapshot
	journal  journalInventory
	seen     map[int]bool
	out      hedgeCommitments
}

// addWorkingOrders counts every order working at the broker, whichever
// client placed it, at the larger of the fills the broker and the journal
// know. A future order whose terms differ from its journal row is refused:
// a modification is still on its way.
func (h *hedgeCommitmentRead) addWorkingOrders() error {
	for _, row := range brokerWorkingOrders(h.snapshot, h.journal.views, h.scope) {
		view := untrackedOrderView(row.Order, h.scope, h.snapshot.AsOf)
		if row.Journal != nil {
			view.OrderRef = row.Journal.OrderRef
			view.Filled = max(view.Filled, row.Journal.Filled)
			if (strings.EqualFold(view.SecType, "FUT") || strings.EqualFold(view.SecType, "BAG")) && (view.Quantity != row.Journal.Quantity || view.Action != row.Journal.Action || view.LimitPrice != row.Journal.LimitPrice) {
				return fmt.Errorf("a modified future commitment is not reconciled")
			}
		}
		remaining := orderbook.BrokerOrderRemaining(row.Order)
		if view.Filled > 0 && view.Quantity > 0 {
			remaining = min(remaining, max(0, view.Quantity-view.Filled))
		}
		if err := h.addOrder(view, remaining, h.legsOf(row.Journal)); err != nil {
			return err
		}
		for i := range h.journal.views {
			if row.Journal == &h.journal.views[i] {
				h.seen[i] = true
			}
		}
	}
	return nil
}

// addTerminalFills counts the fills of terminal rows the snapshot still
// retains: such a fill may not be in positions yet.
func (h *hedgeCommitmentRead) addTerminalFills() error {
	for _, row := range h.snapshot.Orders {
		if row.Filled <= 0 && !strings.EqualFold(row.Status, "Filled") || row.WhatIf || orderbook.BrokerOrderWorking(row) || (row.Account != "" && !strings.EqualFold(row.Account, h.scope.Account)) {
			continue
		}
		view := untrackedOrderView(row, h.scope, h.snapshot.AsOf)
		view.Open = false
		var matched *rpc.OrderView
		for i := range h.journal.views {
			if orderViewMatchesBrokerScope(h.journal.views[i], h.scope) && orderbook.BrokerOrderMatchesView(row, h.journal.views[i]) {
				matched = &h.journal.views[i]
				break
			}
		}
		if err := h.addOrder(view, 0, h.legsOf(matched)); err != nil {
			return err
		}
	}
	return nil
}

// addJournalOnly counts the journal rows no working broker order matched:
// open ones at their remaining quantity, because their write may still reach
// the broker, and ended ones for what they filled.
func (h *hedgeCommitmentRead) addJournalOnly() error {
	for i, view := range h.journal.views {
		if h.seen[i] || !orderViewMatchesBrokerScope(view, h.scope) || view.ReservedOrderID <= 0 && view.PermID <= 0 {
			continue
		}
		remaining := 0.0
		if view.Open {
			remaining = orderViewRemainingQuantity(view)
		} else if view.Filled <= 0 && !strings.EqualFold(view.Status, "Filled") {
			continue
		}
		if err := h.addOrder(view, remaining, h.legsOf(&view)); err != nil {
			return err
		}
	}
	return nil
}

// legsOf is the typed legs of the combo a journal row placed, or nil. Broker
// order IDs are client-local. Only authenticated journal lineage can supply
// a BAG's typed legs; an ID-only fallback could borrow another client's
// combo and incorrectly prove it harmless.
func (h *hedgeCommitmentRead) legsOf(view *rpc.OrderView) map[int]rpc.StrategyOrderLeg {
	if view == nil || view.OrderRef == "" || view.PreviewTokenID == "" {
		return nil
	}
	return h.journal.legsByRef[view.OrderRef]
}

// addOrder counts one order with the quantity it may still trade. An order
// that could commit the hedge and whose fill or remaining quantity is
// unknown is refused, never read as zero.
func (h *hedgeCommitmentRead) addOrder(view rpc.OrderView, remaining float64, legs map[int]rpc.StrategyOrderLeg) error {
	if view.OrderRef != "" && view.OrderRef == h.draftRef {
		return nil
	}
	relevant := strings.EqualFold(view.SecType, "BAG") || normSym(view.Symbol) == "MES" && (strings.EqualFold(view.SecType, "FUT") || strings.TrimSpace(view.SecType) == "")
	if relevant && strings.EqualFold(view.Status, "Filled") && !(view.Filled > 0) {
		return fmt.Errorf("a completed hedge commitment has unknown fill quantity")
	}
	allFilled := view.Quantity > 0 && view.Filled >= view.Quantity
	if relevant && view.Open && !positiveFinite(remaining) && !allFilled {
		return fmt.Errorf("a working hedge commitment has unknown remaining quantity")
	}
	if strings.EqualFold(view.SecType, "BAG") {
		return h.addCombination(view, remaining, legs, allFilled)
	}
	if view.Open && !allFilled && !strings.EqualFold(view.SecType, "FUT") {
		if sale, ok := workingLineSale(view.ConID, view.Symbol, view.Action, view.OrderType, remaining, view.Trail != nil); ok {
			h.out.lineSales = append(h.out.lineSales, sale)
		}
	}
	c := rpc.ContractParams{ConID: view.ConID, Symbol: view.Symbol, SecType: view.SecType, Currency: view.Currency, Multiplier: view.Multiplier, Exchange: view.Exchange, Expiry: view.Expiry, LocalSymbol: view.LocalSymbol, TradingClass: view.TradingClass}
	price := view.LimitPrice
	if view.OrderType != rpc.OrderTypeLMT && view.OrderType != "STP LMT" {
		price = 0
	}
	return h.addFuture(c, view.Action, remaining, view.Filled, price)
}

// addCombination counts a combo by its legs: a sale of another line for the
// book the hedge is measured on, a future leg for what it filled. A combo
// whose legs are not known is refused, and so is one still working that
// carries the hedge's future.
func (h *hedgeCommitmentRead) addCombination(view rpc.OrderView, remaining float64, legs map[int]rpc.StrategyOrderLeg, allFilled bool) error {
	if len(legs) == 0 {
		return fmt.Errorf("a combination has unknown hedge commitments")
	}
	for _, leg := range legs {
		if strings.TrimSpace(leg.Contract.SecType) == "" {
			return fmt.Errorf("a combination has unknown leg identity")
		}
		if !strings.EqualFold(leg.Contract.SecType, "FUT") {
			if view.Open && !allFilled {
				// A leg's direction and ratio are its own (journal
				// lineage), so it is read as the competing-order count
				// reads it, not from the combo's parent.
				units := remaining * math.Abs(float64(leg.Ratio))
				if sale, ok := workingLineSale(leg.Contract.ConID, leg.Contract.Symbol, leg.Action, view.OrderType, units, view.Trail != nil); ok {
					h.out.lineSales = append(h.out.lineSales, sale)
				}
			}
			continue
		}
		// A combo's net limit does not establish a future leg's
		// valuation. Refuse instead of inferring the leg's direction
		// from the BAG parent action or signed ratio.
		if remaining > 0 && (normSym(leg.Contract.Symbol) == "MES" || normSym(leg.Contract.Symbol) == "") {
			return fmt.Errorf("a working future combination has unmeasured hedge commitments")
		}
		if err := h.addFuture(leg.Contract, leg.Action, 0, view.Filled, 0); err != nil {
			return err
		}
	}
	return nil
}

// addFuture counts one order of a future: its fill, so positions must show
// it, and an unfilled sale as a short still to come. Any other contract, and
// any other named future, commits nothing; a Micro S&P order whose identity,
// direction, fill, quantity or price is unknown is refused.
func (h *hedgeCommitmentRead) addFuture(c rpc.ContractParams, action string, remaining, fill, price float64) error {
	if strings.TrimSpace(c.SecType) == "" && normSym(c.Symbol) == "MES" {
		return fmt.Errorf("a Micro S&P commitment has unknown security type")
	}
	if !strings.EqualFold(c.SecType, "FUT") {
		return nil
	}
	if normSym(c.Symbol) != "MES" {
		if normSym(c.Symbol) == "" {
			return fmt.Errorf("a future commitment has unknown identity")
		}
		return nil
	}
	if c.ConID <= 0 || !isIndexFutureContract(c) || c.Multiplier <= 0 {
		return fmt.Errorf("a Micro S&P commitment has incomplete contract identity")
	}
	if math.IsNaN(fill) || math.IsInf(fill, 0) || fill < 0 {
		return fmt.Errorf("a Micro S&P commitment has unknown fill quantity")
	}
	if fill > 0 {
		h.out.filled[c.ConID] = c
	}
	if remaining != 0 && !strings.EqualFold(action, rpc.OrderActionSell) && !strings.EqualFold(action, rpc.OrderActionBuy) {
		return fmt.Errorf("a Micro S&P commitment has unknown direction")
	}
	if !strings.EqualFold(action, rpc.OrderActionSell) || remaining == 0 {
		return nil
	}
	if !positiveFinite(remaining) || !positiveFinite(price) {
		return fmt.Errorf("a Micro S&P sale has unmeasured remaining quantity or price")
	}
	h.out.pending = append(h.out.pending, mandate.Leg{ID: mandatebook.ContractLegID(c.ConID), Symbol: c.LocalSymbol, Underlying: mandate.MicroSP500Future, Kind: mandate.KindStock, Quantity: -remaining, Multiplier: float64(c.Multiplier), Currency: normCcy(c.Currency), Spot: price})
	return nil
}

// prepareIndexHedgeAuthority binds one hedge sale to the whole account: the
// orders that already commit it, the positions of every month, and the
// mandate's book. It refuses until positions, book and a completed positions
// receipt agree with every fill, so no capacity is counted from an older
// quantity.
func (s *Server) prepareIndexHedgeAuthority(ctx context.Context, binding brokerWriteTransactionBinding, draft rpc.OrderDraft, generation uint64) (*indexHedgeAuthority, error) {
	commitments, err := s.indexHedgeCommitments(ctx, draft)
	if err != nil {
		return nil, err
	}
	filled, orders := commitments.filled, commitments.orders
	positions, err := s.hedgePositionsFor(ctx, binding, generation)
	if err != nil {
		return nil, err
	}
	held := positions.futures
	out := &indexHedgeAuthority{pending: commitments.pending, lineSales: commitments.lineSales, orders: orders}
	for _, row := range held {
		if row.quantity < 0 {
			out.heldShort -= row.quantity
		}
	}
	for id, c := range filled {
		if _, ok := held[id]; !ok {
			held[id] = reduceHeldPosition{c, 0}
		}
	}
	if err := s.hedgeModelMatches(positions.book); err != nil {
		return nil, err
	}
	receipt, err := s.orderFillPositionsReceipt(ctx, orders, 0)
	if err != nil {
		return nil, err
	}
	if err := hedgeReceiptMatches(receipt, orders.scope.Account, positions, filled); err != nil {
		return nil, err
	}
	if err := s.validateIndexHedgeAuthority(out, draft, s.orderLimitsInForce(binding.riskBaseCurrency)); err != nil {
		return nil, err
	}
	return out, nil
}

// hedgePositions is the account's held contracts by id: book is every line
// the equity mandate models, futures the hedge's own months among them.
type hedgePositions struct {
	futures map[int]reduceHeldPosition
	book    map[int]reduceHeldPosition
}

// add files one held line. Cash and bonds are explicitly outside the equity
// mandate model, and broker bond face units must not be compared to RPC face
// amounts, so they are left out; an unknown identity or quantity, and a
// contract seen twice, is refused.
func (h *hedgePositions) add(c rpc.ContractParams, q float64) error {
	if strings.EqualFold(strings.TrimSpace(c.SecType), "CASH") {
		return nil
	}
	c.SecType = positionWireSecType(c.SecType)
	if c.SecType == "BOND" || c.SecType == "BILL" || c.SecType == "CASH" {
		return nil
	}
	if c.ConID <= 0 || math.IsNaN(q) || math.IsInf(q, 0) {
		return fmt.Errorf("the hedge's portfolio quantity identity is unknown")
	}
	if _, ok := h.book[c.ConID]; ok {
		return fmt.Errorf("the hedge's portfolio contract is duplicated")
	}
	h.book[c.ConID] = reduceHeldPosition{c, q}
	if !strings.EqualFold(c.SecType, "FUT") || normSym(c.Symbol) != "MES" {
		return nil
	}
	if c.ConID <= 0 || !isIndexFutureContract(c) || c.Multiplier <= 0 || math.IsNaN(q) || math.IsInf(q, 0) {
		return fmt.Errorf("held Micro S&P identity or quantity is unknown")
	}
	if _, ok := h.futures[c.ConID]; ok {
		return fmt.Errorf("held Micro S&P contract is duplicated")
	}
	h.futures[c.ConID] = reduceHeldPosition{c, q}
	return nil
}

// hedgePositionsFor reads every held line from the projection of the exact
// session and generation the order is bound to.
func (s *Server) hedgePositionsFor(ctx context.Context, binding brokerWriteTransactionBinding, generation uint64) (*hedgePositions, error) {
	held := &hedgePositions{futures: map[int]reduceHeldPosition{}, book: map[int]reduceHeldPosition{}}
	if binding.testOnly && s.testSeams.positionsForTest != nil {
		pos, err := s.testSeams.positionsForTest(ctx)
		if err != nil || pos == nil {
			return nil, fmt.Errorf("whole-book hedge positions unavailable")
		}
		for _, rows := range [][]rpc.PositionView{pos.Stocks, pos.Options} {
			for _, row := range rows {
				if err := held.add(proposalContractFromPosition(row, row.SecType), row.Quantity); err != nil {
					return nil, err
				}
			}
		}
		return held, nil
	}
	if binding.connector == nil {
		return nil, brokerWriteTransactionDriftError()
	}
	projection, ok := binding.connector.CapturePortfolioProjectionForSession(binding.session)
	if !ok || projection.Generation != generation {
		return nil, brokerWriteTransactionDriftError()
	}
	if err := confirmedPositionProjection(binding.scope, projection, s.orderNow()); err != nil {
		return nil, err
	}
	for _, row := range projection.Positions {
		if row == nil {
			continue
		}
		c := row.Contract
		if err := held.add(rpc.ContractParams{ConID: c.ConID, Symbol: c.Symbol, SecType: c.SecType, Currency: c.Currency, Multiplier: c.Multiplier, Exchange: c.Exchange, Expiry: c.Expiry, LocalSymbol: c.LocalSymbol, TradingClass: c.TradingClass}, row.Position); err != nil {
			return nil, err
		}
	}
	return held, nil
}

// hedgeModelMatches holds the mandate's book, which sizes the hedge, to the
// positions held now.
func (s *Server) hedgeModelMatches(book map[int]reduceHeldPosition) error {
	input, _, why := s.mandateCurrentInput()
	if input == nil {
		return fmt.Errorf("the hedge's mandate book is unavailable: %s", why)
	}
	modeled := map[int]float64{}
	for _, leg := range input.Legs {
		id, ok := strings.CutPrefix(leg.ID, "con:")
		conID, err := strconv.Atoi(id)
		if !ok || err != nil || conID <= 0 {
			return fmt.Errorf("a modeled hedge-book line has no exact contract identity")
		}
		modeled[conID] += leg.Quantity
	}
	for id, q := range modeled {
		if math.Abs(book[id].quantity-q) > 1e-9 {
			return fmt.Errorf("the hedge's modeled holdings differ from the current portfolio")
		}
	}
	return nil
}

// hedgeReceiptMatches holds the held book, and every future with a fill, to
// the account's lines in a completed broker positions receipt.
func hedgeReceiptMatches(receipt []*ibkrlib.RawPosition, account string, held *hedgePositions, filled map[int]rpc.ContractParams) error {
	received := map[int]float64{}
	for _, row := range receipt {
		if row == nil {
			continue
		}
		if strings.TrimSpace(row.Account) == "" && row.Position != 0 {
			return fmt.Errorf("the hedge's positions receipt has unknown account scope")
		}
		if !strings.EqualFold(row.Account, account) {
			continue
		}
		c := row.Contract
		if strings.EqualFold(strings.TrimSpace(c.SecType), "CASH") {
			continue
		}
		sec := positionWireSecType(c.SecType)
		if sec == "BOND" || sec == "BILL" || sec == "CASH" {
			continue
		}
		if c.ConID <= 0 || math.IsNaN(row.Position) || math.IsInf(row.Position, 0) {
			return fmt.Errorf("the hedge's broker positions receipt has unknown identity or quantity")
		}
		if _, ok := received[c.ConID]; ok {
			return fmt.Errorf("the hedge's broker positions receipt has duplicate contracts")
		}
		if prior, ok := held.book[c.ConID]; ok && sec != "" && !riskSecTypeConsistent(prior.contract.SecType, sec) {
			return fmt.Errorf("the hedge's broker positions receipt has conflicting identity")
		}
		received[c.ConID] = row.Position
		if math.Abs(held.book[c.ConID].quantity-row.Position) > 1e-9 {
			return fmt.Errorf("the hedge's held book has not caught up with broker fills; refresh positions")
		}
	}
	for id, row := range held.book {
		if math.Abs(received[id]-row.quantity) > 1e-9 {
			return fmt.Errorf("the hedge's held book has not caught up with broker fills; refresh positions")
		}
	}
	for id := range filled {
		if math.Abs(received[id]-held.futures[id].quantity) > 1e-9 {
			return fmt.Errorf("the hedge's held quantity has not caught up with broker fills; refresh positions")
		}
	}
	return nil
}

func (s *Server) validateIndexHedgeAuthority(a *indexHedgeAuthority, draft rpc.OrderDraft, limits risk.OrderLimitsInForce) error {
	if a == nil || !s.reduceFillBindingCurrent(a.orders) {
		return fmt.Errorf("%w: hedge order evidence changed; preview again", ErrTradingDisabled)
	}
	if limits.IndexHedgeRefusal != "" || limits.IndexHedgeMaxContracts < 1 {
		return fmt.Errorf("%w: hedge permission unavailable", ErrTradingDisabled)
	}
	total := a.heldShort + float64(draft.Quantity)
	for _, leg := range a.pending {
		total -= leg.Quantity
	}
	if total > float64(limits.IndexHedgeMaxContracts)+1e-9 {
		return fmt.Errorf("%w: whole-book Micro S&P short commitments %g exceed max_contracts %d", ErrTradingDisabled, total, limits.IndexHedgeMaxContracts)
	}
	input, _, why := s.mandateCurrentInput()
	if input == nil {
		return fmt.Errorf("%w: hedge book is unmeasured: %s", ErrTradingDisabled, why)
	}
	book, _, unread := hedgeBookWithWorkingSales(*input, a.lineSales)
	if unread != "" {
		return tradingBlockersError([]rpc.TradingBlocker{{Code: "index_hedge_risk_unmeasured", Message: "The hedge cannot be measured: " + unread + ".", Action: hedgeRefreshAction}})
	}
	if blocker := indexHedgeProjectedRiskRefusal(&book, draft, a.pending); blocker != nil {
		return tradingBlockersError([]rpc.TradingBlocker{*blocker})
	}
	return nil
}
