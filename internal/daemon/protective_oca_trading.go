// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/orderprice"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// protectiveOCALink is the one-cancels-all membership a sale is sent with,
// and what was done to Canary's own stops to admit it.
type protectiveOCALink struct {
	Group string
	Type  int
	// Changed names each of Canary's own stops that was shrunk or cancelled
	// for the sale, in plain words. Empty when none was touched.
	Changed []string
	// Stops are those stops as they were before.
	Stops []rpc.OrderView
}

// protectiveOCABeforePlace runs after the sale's broker order ID is reserved
// and before it is journaled and sent, under brokerWriteMu: it reads
// Canary's own stops on the contract, links the sale to the one stop whose
// group the broker echoes, or shrinks or cancels the stops that cannot be
// joined and waits for the broker's answer. Any failure refuses the sale
// with the reason; the stops are then as the broker last reported them. What
// each stop was is stored before the first of them is changed, so that a sale
// that fails gets it put back (recordStopRestores); tokenID names the sale.
func (s *Server) protectiveOCABeforePlace(ctx context.Context, status rpc.TradingStatus, held float64, draft rpc.OrderDraft, tokenID string) (protectiveOCALink, error) {
	if !protectiveOCACandidate(draft) {
		return protectiveOCALink{}, nil
	}
	views, err := s.loadOrderViewList()
	if err != nil {
		return protectiveOCALink{}, fmt.Errorf("%w: the order journal cannot be read, so Canary cannot rule out its own stop on this line: %v", ErrTradingDisabled, err)
	}
	scope := stateio.RecordScope(status.Broker, status.Account, status.Mode)
	var snapshot *ibkrlib.OpenOrderSnapshot
	readCtx, cancel := context.WithTimeout(ctx, ordersOpenInventoryWait)
	if snap, inventoryScope, err := s.brokerOpenOrderInventory(readCtx, false); err == nil && sameBrokerScope(inventoryScope, scope) {
		snapshot = &snap
	}
	cancel()
	plan := planProtectiveOCA(draft, held, canaryWorkingSellStops(views, snapshot, scope, draft))
	if plan.Refusal == "" && snapshot == nil && len(plan.Steps) > 0 {
		// Without the broker's open orders no stop shows a group, so a stop
		// the sale could have joined would be shrunk or cancelled instead.
		plan.Refusal = fmt.Sprintf("the broker's open orders cannot be read, so Canary cannot tell whether its own stop %s can be linked to the sale %s; the stop is unchanged, retry once open orders read",
			plan.Steps[0].View.OrderRef, draft.OrderRef)
	}
	if grant := s.brokerWrites.protectiveStopGuardGrant.Load(); plan.Refusal == "" && grant != nil && grant.Kind == protectiveStopGuardRestore &&
		(len(plan.Steps) > 0 || plan.Group != protectiveOCAGroupFor(draft.OrderRef)) {
		// A stop that comes back never pushes another aside.
		plan.Refusal = "another of Canary's own stops now covers these shares"
	}
	if plan.Refusal != "" {
		s.recordProtectiveOCADecision("refuse", decisionRefused, status, draft.OrderRef, plan.Refusal)
		return protectiveOCALink{}, fmt.Errorf("%w: %s", ErrTradingDisabled, plan.Refusal)
	}
	link := protectiveOCALink{Group: plan.Group, Type: plan.Type}
	if err := s.recordStopRestores(ctx, status, plan.Steps, draft, tokenID, held); err != nil {
		reason := fmt.Sprintf("Canary cannot record its own stop before changing it for the sale %s (%v); the stop is unchanged and the sale was not sent", draft.OrderRef, err)
		s.recordProtectiveOCADecision("refuse", decisionRefused, status, draft.OrderRef, reason)
		return protectiveOCALink{}, fmt.Errorf("%w: %s", ErrTradingDisabled, reason)
	}
	for _, step := range plan.Steps {
		if err := s.protectiveOCAStep(ctx, status, step, draft); err != nil {
			reason := fmt.Sprintf("Canary's own stop %s %v; the sale %s was not sent", step.View.OrderRef, err, draft.OrderRef)
			s.warnf("protective OCA: %s", reason)
			s.recordProtectiveOCADecision("refuse", decisionRefused, status, draft.OrderRef, reason)
			refusal := fmt.Errorf("%w: %s", ErrTradingDisabled, reason)
			if _, moved := errors.AsType[*portfolioMovedError](err); moved {
				refusal = &portfolioMovedError{err: refusal}
			}
			return protectiveOCALink{}, s.protectiveOCAStranded(status, link, draft, refusal)
		}
		change := fmt.Sprintf("%s was cancelled", step.View.OrderRef)
		if step.Kind == protectiveStopGuardShrink {
			change = fmt.Sprintf("%s was shrunk from %.4g to %d", step.View.OrderRef, step.Remaining, step.Target)
		}
		link.Changed, link.Stops = append(link.Changed, change), append(link.Stops, step.View)
	}
	if link.Group != "" {
		reason := fmt.Sprintf("%s is born in its own one-cancels-all group %s", draft.OrderRef, link.Group)
		if len(plan.Stops) == 1 && plan.Stops[0].Group == link.Group {
			reason = fmt.Sprintf("the sale %s joins the one-cancels-all group %s of Canary's own stop %s: the first fill reduces the other at the broker", draft.OrderRef, link.Group, plan.Stops[0].View.OrderRef)
		}
		s.infof("protective OCA: %s", reason)
		s.recordProtectiveOCADecision("link", decisionSent, status, draft.OrderRef, reason)
	}
	return link, nil
}

// protectiveOCAStranded marks a sale that failed after Canary's own stop was
// shrunk or cancelled for it, in the error, the log and the decision log. The
// stop comes back afterwards, or the reader is told why not
// (restoreStopsAfter). With no stop changed it returns err as it is.
func (s *Server) protectiveOCAStranded(status rpc.TradingStatus, link protectiveOCALink, draft rpc.OrderDraft, err error) error {
	if err == nil || len(link.Changed) == 0 {
		return err
	}
	sale := "was not sent"
	if ibkrlib.SendDispositionOf(err) == ibkrlib.SendDispositionMayHaveWritten {
		sale = "may not have reached the broker"
	}
	reason := fmt.Sprintf("Canary's own stop %s for the sale %s, which %s",
		strings.Join(link.Changed, " and "), draft.OrderRef, sale)
	s.warnf("protective OCA: %s (%v)", reason, err)
	s.recordProtectiveOCADecision("stranded", decisionFailed, status, draft.OrderRef, reason)
	return &stopChangedError{err: err, left: reason}
}

// protectiveOCAStep shrinks or cancels one of Canary's own stops for the
// sale draft through the guard's gated path, then waits for the broker to
// confirm it. The error names what happened to the stop in plain words.
func (s *Server) protectiveOCAStep(ctx context.Context, status rpc.TradingStatus, step protectiveStopGuardStep, draft rpc.OrderDraft) error {
	view := step.View
	s.brokerWrites.protectiveStopGuardGrant.Store(&protectiveStopGuardWriteGrant{Kind: step.Kind, OrderRef: view.OrderRef, ReservedOrderID: view.ReservedOrderID,
		Quantity: step.Target, Trail: orderbook.CloneTrailSpec(view.Trail), Filled: view.Filled})
	defer s.brokerWrites.protectiveStopGuardGrant.Store(nil)
	var err error
	change := "a cancel"
	switch step.Kind {
	case protectiveStopGuardCancel:
		_, err = s.cancelOrderForAction(ctx, rpc.OrderCancelParams{ID: view.OrderRef, Origin: rpc.OrderOriginDaemonProtectiveGuard}, corestore.ActionCancel)
	case protectiveStopGuardShrink:
		change = fmt.Sprintf("a shrink to %d", step.Target)
		var preview *rpc.OrderPreviewResult
		preview, err = s.previewOrder(ctx, protectiveStopGuardShrinkParams(view, step.Target))
		if err == nil && (preview == nil || !preview.SubmitEligible || preview.Draft.Quantity != step.Target) {
			err = errors.New("the shrink preview is not submit-eligible")
		}
		if err == nil {
			_, err = s.modifyOrder(ctx, rpc.OrderModifyParams{ID: view.OrderRef, PreviewToken: preview.PreviewToken, Origin: rpc.OrderOriginDaemonProtectiveGuard})
		}
	default:
		return fmt.Errorf("has an unknown step %q", step.Kind)
	}
	if err != nil {
		s.recordProtectiveOCADecision(step.Kind, decisionFailed, status, view.OrderRef, step.Reason+"; failed: "+err.Error())
		if ibkrlib.SendDispositionOf(err) == ibkrlib.SendDispositionMayHaveWritten {
			return fmt.Errorf("was sent %s that may or may not have reached the broker (%v); wait for the broker's answer and preview again", change, err)
		}
		if step.Kind == protectiveStopGuardCancel {
			return fmt.Errorf("could not be cancelled: %v", err)
		}
		if _, moved := errors.AsType[*portfolioMovedError](err); moved {
			// The change was refused before it was sent, so the stop is as it
			// was, and a reviewed sale may have another turn (placeRefusal).
			return fmt.Errorf("could not be shrunk to %d: %w", step.Target, err)
		}
		return fmt.Errorf("could not be shrunk to %d: %v", step.Target, err)
	}
	s.recordProtectiveOCADecision(step.Kind, decisionSent, status, view.OrderRef, step.Reason)
	wait := cmp.Or(s.testSeams.protectiveOCAConfirmWaitForTest, protectiveOCAConfirmWait)
	if err := s.awaitProtectiveOCAStep(ctx, step, wait); err != nil {
		return err
	}
	s.infof("protective OCA: %s (order %s, for the sale %s)", step.Reason, view.OrderRef, draft.OrderRef)
	return nil
}

// awaitProtectiveOCAStep waits, up to wait, for the journal to show the
// broker's answer to the step: a cancelled or shrunk stop confirms; a stop
// that filled meanwhile, or no answer in time, refuses the sale.
func (s *Server) awaitProtectiveOCAStep(ctx context.Context, step protectiveStopGuardStep, wait time.Duration) error {
	change := "a cancel"
	if step.Kind == protectiveStopGuardShrink {
		change = fmt.Sprintf("a shrink to %d", step.Target)
	}
	deadline := time.Now().Add(wait)
	for {
		views, err := s.loadOrderViewList()
		if err == nil {
			for _, view := range views {
				if view.OrderRef != step.View.OrderRef || view.ReservedOrderID != step.View.ReservedOrderID {
					continue
				}
				switch {
				case view.LifecycleStatus == rpc.OrderLifecycleFilled || (view.Quantity > 0 && view.Filled >= view.Quantity-1e-9):
					return errors.New("filled while the sale was being admitted; preview again from the position as it is now")
				case !view.Open:
					// Cancelled, or gone some other way: nothing competes.
					return nil
				case step.Kind == protectiveStopGuardShrink && view.SendState == orderbook.OrderSendStateBrokerAcknowledged &&
					orderbook.Remaining(view) <= float64(step.Target)+1e-9:
					return nil
				}
				break
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("was sent %s the broker has not confirmed within %s; wait for its answer and preview again", change, wait)
		}
		timer := time.NewTimer(protectiveOCAConfirmPoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("was sent %s, but the request ended before the broker confirmed it (%v); preview again", change, ctx.Err())
		case <-timer.C:
		}
	}
}

// recordProtectiveOCADecision appends one linking decision to the decision
// log. kind is link, shrink, cancel or refuse; orderRef is the sale's for a
// link or a refusal and the stop's for a shrink or cancel.
func (s *Server) recordProtectiveOCADecision(kind, outcome string, status rpc.TradingStatus, orderRef, reason string) {
	if s == nil || s.orders.decisions == nil {
		return
	}
	ev := decisionEvent{TS: s.orderNow(), Svc: "canary", Event: "protective_oca." + kind, Outcome: outcome,
		Mode: status.Mode, IDs: decisionIDs{OrderRef: orderRef}, Reason: boundedDecisionReason(reason)}
	if err := s.orders.decisions.append(ev); err != nil {
		s.warnf("protective OCA: append %s: %v", decisionLogFile, err)
	}
}

// Putting back a stop that made room for a sale which then failed
// (docs/operate/protection.md, "When a sale fails after its stop was changed").
//
// protectiveOCABeforePlace stores what each stop was before it changes the
// first one. From then on the stored record decides, not the request: it is
// settled when the sale's request fails, when the broker refuses an order, on
// the proposal cadence and after a restart, always under brokerWriteMu. The
// order journal says what became of the stop and of the sale; before anything
// is sent the broker is asked again for its open orders, today's executions
// and the position. A shrunk stop grows back as the same order, a cancelled
// trail is placed anew in its own one-cancels-all group. Both go through the
// ordinary preview and write path with the guard's origin, under a grant for
// that one order, and the attempt is stored as used before its first byte.
//
// Whatever is not proven holds the record and is told to the reader; the
// record ends at the latest with the day of the sale, because the broker's
// executions cover the current day alone.

const (
	// stopRestoreWait bounds one round of looks: how long a failed sale's
	// answer waits for its stop, and how long the write lock is held for it.
	// The next round carries on.
	stopRestoreWait = 15 * time.Second
	// stopRestoreKept is how long an ended record explains a gap.
	stopRestoreKept = 7 * 24 * time.Hour
)

// recordStopRestores stores what each stop is before the first is changed.
func (s *Server) recordStopRestores(ctx context.Context, status rpc.TradingStatus, steps []protectiveStopGuardStep, draft rpc.OrderDraft, tokenID string, held float64) error {
	if len(steps) == 0 {
		return nil
	}
	doc, _, err := s.stopRestores(ctx)
	if err != nil {
		return err
	}
	scope := stateio.RecordScope(status.Broker, status.Account, status.Mode)
	now := s.orderNow()
	var changed []orderbook.StopRestore
	for _, step := range steps {
		view := step.View
		r := orderbook.StopRestore{
			ID: tokenID + ":" + view.OrderRef, At: now, Broker: scope.BrokerField(), Account: scope.Account, Mode: scope.Mode, ClientID: status.ClientID,
			Sale: orderbook.StopRestoreSale{OrderRef: draft.OrderRef, TokenID: tokenID, Quantity: draft.Quantity},
			Stop: orderbook.StopTerms{OrderRef: view.OrderRef, OrderID: view.ReservedOrderID, PermID: view.PermID, Contract: modifyContractForView(view, rpc.ContractParams{}),
				OrderType: strings.ToUpper(strings.TrimSpace(view.OrderType)), Trail: orderbook.CloneTrailSpec(view.Trail), FixedStopPrice: view.FixedStopPrice,
				TriggerMethod: view.TriggerMethod, TIF: view.TIF, OutsideRTH: view.OutsideRTH, Quantity: int(math.Floor(step.Remaining + 1e-9))},
			Held: held, Left: step.Target, State: orderbook.StopRestoreWaiting,
		}
		if r.Stop.Trail != nil && positiveFinite(step.Order.TrailStopPrice) {
			r.Stop.Trail.InitialStopPrice = max(r.Stop.Trail.InitialStopPrice, step.Order.TrailStopPrice)
		}
		for _, earlier := range doc.Restores {
			if earlier.State == orderbook.StopRestoreWaiting && earlier.Stop.OrderRef == view.OrderRef && sameBrokerScope(earlier.Scope(), scope) {
				// The stop was shrunk for an earlier sale that still works. One
				// record then stands for both sales and the whole stop.
				r.At, r.Held, r.Stop.Quantity = earlier.At, max(r.Held, earlier.Held), max(r.Stop.Quantity, earlier.Stop.Quantity)
				earlier.State, earlier.EndedAt, earlier.Report = orderbook.StopRestoreNotNeeded, now, ""
				changed = append(changed, earlier)
			}
		}
		changed = append(changed, r)
	}
	return s.saveStopRestores(ctx, changed...)
}

// saveStopRestores stores the records with an event each. What was sent, or is
// about to be, must be on record though the request is over.
func (s *Server) saveStopRestores(ctx context.Context, changed ...orderbook.StopRestore) error {
	ctx = context.WithoutCancel(ctx)
	doc, revision, err := s.stopRestores(ctx)
	if err != nil {
		return err
	}
	now := s.orderNow()
	maps.DeleteFunc(doc.Restores, func(_ string, r orderbook.StopRestore) bool {
		return !r.Open() && now.Sub(r.EndedAt) > stopRestoreKept
	})
	events := make([]corestore.EventInput, 0, len(changed))
	for i, r := range changed {
		payload, err := json.Marshal(r)
		if err != nil {
			return err
		}
		if stored, err := json.Marshal(doc.Restores[r.ID]); err == nil && bytes.Equal(stored, payload) {
			continue
		}
		doc.Restores[r.ID] = r
		events = append(events, corestore.EventInput{ScopeKey: stateio.DaemonStateScope, EventKey: fmt.Sprintf("stop-restore:%d:%d:%s", revision+1, i, r.ID),
			Type: "stop_restore_" + r.State, Action: coreEventActionUpdate, Origin: rpc.OrderOriginDaemonProtectiveGuard, OccurredAt: now, PayloadJSON: payload})
	}
	// A document that stays as it is keeps its revision, and an event saved
	// beside it would take the key of the next change.
	if len(events) == 0 {
		return nil
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	_, err = s.coreStore.SaveStateDocuments(ctx, corestore.StateCommit{
		Documents: []corestore.StateDocumentCAS{{ScopeKey: stateio.DaemonStateScope, Kind: stopRestoreKind, ExpectedRevision: revision, JSON: raw}}, Events: events}, nil)
	return err
}

// readOwnStopsAfresh asks the broker for its open orders before a sale that
// has to change Canary's own stops, so that the journal holds the level each
// trail has reached. It runs before the sale is bound to any evidence, which
// the answers would move. A failed read decides nothing here: the change of a
// stop needs the open orders again.
func (s *Server) readOwnStopsAfresh(ctx context.Context, status rpc.TradingStatus, draft rpc.OrderDraft) {
	if !protectiveOCACandidate(draft) {
		return
	}
	views, err := s.loadOrderViewList()
	if err != nil {
		return
	}
	stops := canaryWorkingSellStops(views, nil, stateio.RecordScope(status.Broker, status.Account, status.Mode), draft)
	if len(stops) == 0 || len(stops) == 1 && stops[0].View.OCAGroup != "" && stops[0].View.OCAType == protectiveOCAType {
		return // nothing is changed: there is no stop, or the sale joins its group
	}
	readCtx, cancel := context.WithTimeout(ctx, ordersOpenInventoryWait)
	defer cancel()
	if _, _, err := s.brokerOpenOrderInventory(readCtx, true); err != nil {
		s.debugf("stop restore: read the stops before the sale %s: %v", draft.OrderRef, err)
	}
}

// restoreStopsAfter puts back what the failed sale of tokenID took away and
// adds the result to err. The caller holds brokerWriteMu.
func (s *Server) restoreStopsAfter(ctx context.Context, tokenID string, err error) error {
	if s.brokerWrites.stopRestoresHeld {
		return err
	}
	var told []string
	for _, report := range s.settleStopRestoresOf(ctx, func(r orderbook.StopRestore) bool { return r.Sale.TokenID == tokenID }) {
		told = append(told, report)
	}
	if len(told) == 0 {
		return err
	}
	if stop, ok := errors.AsType[*stopChangedError](err); ok {
		stop.left += "; " + strings.Join(told, "; ")
		return err
	}
	return &stopChangedError{err: err, left: strings.Join(told, "; ")}
}

// runStopRestores settles what is open, on the proposal cadence and after the
// broker refused an order.
func (s *Server) runStopRestores(ctx context.Context) {
	if s == nil || ctx == nil || ctx.Err() != nil || s.orders.orderJournal == nil || !s.orderBrokerWritesEnabled() {
		return
	}
	doc, _, err := s.stopRestores(ctx)
	if err != nil {
		s.warnf("stop restore: %v", err)
		return
	}
	if !slices.ContainsFunc(slices.Collect(maps.Values(doc.Restores)), orderbook.StopRestore.Open) {
		return
	}
	if s.lockBrokerWrites(ctx) != nil {
		return
	}
	defer s.brokerWrites.brokerWriteMu.Unlock()
	s.settleStopRestores(ctx)
}

// settleStopRestores settles every open record and returns what the reader is
// to know, by contract. The caller holds brokerWriteMu.
func (s *Server) settleStopRestores(ctx context.Context) map[int]string {
	return s.settleStopRestoresOf(ctx, func(orderbook.StopRestore) bool { return true })
}

func (s *Server) settleStopRestoresOf(ctx context.Context, wanted func(orderbook.StopRestore) bool) map[int]string {
	doc, _, err := s.stopRestores(ctx)
	if err != nil {
		s.warnf("stop restore: %v", err)
		return nil
	}
	open := slices.DeleteFunc(slices.Collect(maps.Values(doc.Restores)), func(r orderbook.StopRestore) bool { return !r.Open() || !wanted(r) })
	orderbook.SortStopRestores(open)
	ctx, cancel := context.WithTimeout(ctx, stopRestoreWait)
	defer cancel()
	reports, covered := map[int]string{}, map[int]float64{}
	for _, r := range open {
		id := r.Stop.Contract.ConID
		run := &stopRestoreRun{s: s, r: r, covered: covered[id]}
		run.missing = run.missingAfter(0)
		run.settle(ctx)
		covered[id] += float64(r.Left) + run.missing
		if run.told != "" {
			reports[id] = strings.TrimPrefix(reports[id]+"; "+run.told, "; ")
		}
	}
	return reports
}

// stopRestoreRun is one look at one record.
type stopRestoreRun struct {
	s        *Server
	r        orderbook.StopRestore
	journal  orderbook.OrderJournalRead
	standing orderbook.StopStanding
	stop     rpc.OrderView
	sale     orderbook.StopSale
	// missing is how many units are without the stop, as far as is known.
	missing float64
	// covered is what the other stops changed on the line account for, so
	// that no share is told as missing twice.
	covered float64
	// told is what the reader is to know now, empty when nothing is missing.
	told string
}

// missingAfter is how many units lack the stop once the sales sold that many.
func (run *stopRestoreRun) missingAfter(sold float64) float64 {
	return max(0, min(run.r.Missing(sold), run.r.Held-sold-float64(run.r.Left)-run.covered))
}

// fail ends the record with the stop not back, and says why.
func (run *stopRestoreRun) fail(ctx context.Context, why string) {
	if run.missing <= 0 {
		run.end(ctx, orderbook.StopRestoreNotNeeded, "")
		return
	}
	run.end(ctx, orderbook.StopRestoreFailed, run.gap()+": "+why+". Canary does not try again; place a stop yourself.")
}

// end stores the record as over.
func (run *stopRestoreRun) end(ctx context.Context, state, report string) {
	run.r.State, run.r.EndedAt = state, run.s.orderNow()
	run.report(ctx, report)
}

// hold keeps the record and tells the reader what it waits for.
func (run *stopRestoreRun) hold(ctx context.Context, why string) {
	if ctx.Err() != nil && run.r.State == orderbook.StopRestoreWaiting {
		why = "Canary ran out of time while checking"
	}
	report := ""
	if run.missing > 0 {
		report = run.gap() + ": " + why + ". Canary keeps looking until the day ends."
	}
	run.report(ctx, report)
}

// gap says how much protection is missing and since when.
func (run *stopRestoreRun) gap() string {
	r := run.r
	if run.standing == orderbook.StopChanging && run.stop.Open {
		return fmt.Sprintf("%.4g %s of %s may be without protection: Canary was changing its own stop %s at %s for the sale %s, and it is not known whether the stop still works",
			run.missing, positionUnits(r.Stop.Contract.SecType), r.Stop.Contract.Symbol, r.Stop.OrderRef, orderbook.FormatStopLevel(r.Level(run.stop)), r.Sale.OrderRef)
	}
	change, size, left := "cancelled", "", "unprotected"
	if r.Left > 0 {
		change, size, left = "shrank", fmt.Sprintf(" to %d", r.Left), "less protected"
	}
	return fmt.Sprintf("%.4g %s of %s are %s: Canary %s its own stop %s at %s%s for the sale %s, and the stop is not back",
		run.missing, positionUnits(r.Stop.Contract.SecType), r.Stop.Contract.Symbol, left, change, r.Stop.OrderRef, orderbook.FormatStopLevel(r.Level(run.stop)), size, r.Sale.OrderRef)
}

// report stores the record when it says something new, and says it once in the
// log and the decision log.
func (run *stopRestoreRun) report(ctx context.Context, report string) {
	s := run.s
	run.told = report
	if run.r.State == orderbook.StopRestoreDone {
		run.told = fmt.Sprintf("Canary put its stop %s back: %d %s of %s at %s or better (order %s)", run.r.Stop.OrderRef, run.r.Quantity,
			positionUnits(run.r.Stop.Contract.SecType), run.r.Stop.Contract.Symbol, orderbook.FormatStopLevel(run.r.Level(run.stop)), run.r.OrderRef)
	}
	if run.r.Open() && run.r.Report == report {
		return
	}
	run.r.Report = report
	if err := s.saveStopRestores(ctx, run.r); err != nil {
		s.warnf("stop restore: record %s: %v", run.r.Stop.OrderRef, err)
	}
	outcome := decisionFailed
	switch {
	case run.told == "":
		return
	case run.r.State == orderbook.StopRestoreDone:
		outcome = decisionSent
		s.infof("protective OCA: %s", run.told)
	default:
		if run.r.Open() {
			outcome = decisionHeld
		}
		s.warnf("protective OCA: %s", run.told)
	}
	s.recordProtectiveOCADecision("restore", outcome, s.currentTradingStatus(), run.r.Stop.OrderRef, run.told)
}

// read takes the journal and what it says of the stop and the sale.
func (run *stopRestoreRun) read() error {
	journal, err := run.s.readOrderJournal()
	if err != nil {
		return err
	}
	run.journal = journal
	run.standing, run.stop = run.r.Standing(journal)
	run.sale = run.r.SaleOf(journal)
	run.missing = run.missingAfter(run.sale.Sold)
	return nil
}

// settle decides from the journal what can be decided there, and goes to the
// broker only for a stop that may have to come back.
func (run *stopRestoreRun) settle(ctx context.Context) {
	s, r := run.s, run.r
	if !sameBrokerScope(r.Scope(), s.currentBrokerStateScope()) {
		return // another account, or no session yet: nothing can be said
	}
	if err := run.read(); err != nil {
		run.hold(ctx, "the order journal cannot be read")
		return
	}
	if r.State == orderbook.StopRestoreAttempted {
		run.settleAttempt(ctx)
		return
	}
	if run.settledByJournal(ctx) {
		return
	}
	switch {
	case !sameExecutionsDay(r.At, s.orderNow()):
		run.fail(ctx, "the day of the sale is over, and the broker's executions of that day can no longer be read")
		return
	case !orderprice.IsTrail(r.Stop.OrderType) || r.Stop.Trail == nil:
		run.fail(ctx, "it was the fixed stop attached to a purchase, a kind Canary can neither enlarge nor place on its own")
		return
	}
	status := s.currentTradingStatus()
	if auth := s.brokerWriteAuthorization(status); !auth.Allowed {
		run.hold(ctx, firstTradingBlockerMessage(auth.Blockers))
		return
	}
	if status.ClientID != r.ClientID {
		run.hold(ctx, "the daemon is connected under another client ID")
		return
	}
	if blockers := s.automaticLockBlockers(ctx, r.Account, r.Mode, r.Stop.Contract.Symbol, r.Stop.Contract.ConID); len(blockers) > 0 {
		run.hold(ctx, firstTradingBlockerMessage(blockers))
		return
	}
	if quantity, ok := run.prove(ctx); ok {
		run.attempt(ctx, quantity)
	}
}

// settledByJournal handles what the journal alone decides: no stop is missing,
// the sale still works, or the stop is not Canary's to put back. One record
// can stand for a stop shrunk for two sales. The stop then still belongs back
// when only the last change never left, or when one sale sold and the other
// failed.
func (run *stopRestoreRun) settledByJournal(ctx context.Context) bool {
	whole := run.stop.Open && orderbook.Remaining(run.stop) >= float64(run.r.Stop.Quantity)-1e-9
	failed := run.sale.Refused || len(run.sale.Unsent) > 0
	switch {
	case run.standing == orderbook.StopUnchanged && whole, run.standing == orderbook.StopSold,
		run.sale.Outcome == orderbook.SaleSold && (!failed || run.missing <= 0):
		run.end(ctx, orderbook.StopRestoreNotNeeded, "")
	case run.sale.Outcome == orderbook.SaleWorking && run.sale.Refused:
		run.hold(ctx, "another sale of the line still works")
	case run.sale.Outcome == orderbook.SaleWorking:
	case run.sale.Outcome == orderbook.SaleOver:
		run.fail(ctx, "the sale was cancelled or its day ended, and Canary puts a stop back only after a sale that failed")
	case run.standing == orderbook.StopGone:
		run.fail(ctx, "the stop has ended in another way since")
	case run.stop.Filled > 0:
		run.fail(ctx, "the stop has already sold part of the position")
	default:
		return false
	}
	return true
}

// prove asks the broker what the journal cannot know, and returns how much of
// the stop belongs back; false when it settled or held the record.
func (run *stopRestoreRun) prove(ctx context.Context) (int, bool) {
	s, r := run.s, run.r
	scope := r.Scope()
	unproven := func(why string) (int, bool) { run.hold(ctx, why); return 0, false }
	e := s.engines.tradeProposals
	if e == nil {
		return unproven("the broker's executions of today cannot be read")
	}
	open, executions, err := e.brokerOrdersToday(ctx, scope)
	if err != nil {
		return unproven("the broker's open orders and executions of today cannot be read")
	}
	// Read after the broker's answers, which are journaled as they come in.
	if err := run.read(); err != nil {
		return unproven("the order journal cannot be read")
	}
	if run.settledByJournal(ctx) {
		return 0, false
	}
	if run.sale.Outcome == orderbook.SaleUnclear {
		return unproven("the sale may have reached the broker, which has not said what became of it, and a stop beside a working sale could sell the shares twice")
	}
	reported := slices.Concat(open.Orders, executions)
	for _, try := range run.sale.Unsent {
		if doubt := orderbook.BrokerDoubtsUnsent(run.journal.Rows, try, reported); doubt != "" {
			return unproven("the sale was believed unsent, but " + doubt)
		}
	}
	if run.standing == orderbook.StopChanging {
		return unproven("the broker has not said what became of the old stop")
	}
	for _, o := range open.Orders {
		switch {
		case !orderbook.BrokerOrderWorking(o):
		case o.OrderRef != "" && o.OrderRef == r.Sale.OrderRef:
			return unproven("the broker still lists the sale")
		case !run.stop.Open && orderbook.BrokerOrderMatchesView(o, run.stop):
			return unproven("the broker still lists the old stop")
		}
	}

	positions, ok := s.protectiveStopGuardPositions(ctx, scope)
	if !ok {
		return unproven("the current position cannot be read")
	}
	held, err := exactRiskPositionQuantity(positions, r.Stop.Contract)
	if err != nil {
		return unproven("the current position cannot be read")
	}
	if held > 0 {
		if _, err := s.ensureReduceFillCoherence(ctx, []reduceHeldPosition{{r.Stop.Contract, held}}, int(protectiveStopGuardWriteTimeout.Milliseconds())); err != nil {
			return unproven("the position does not show the latest fills yet")
		}
	}
	// Named as the target, the old stop never counts against itself.
	draft := rpc.OrderDraft{Action: rpc.OrderActionSell, Contract: r.Stop.Contract, OrderType: r.Stop.OrderType, Quantity: 1}
	others := protectiveExitInventoryFromSnapshot(open, journalOrderInventoryFrom(run.journal), scope, draft,
		orderPreviewReplaceTarget{ReservedOrderID: r.Stop.OrderID, PermID: run.stop.PermID}).OtherWorkingSameSide
	if math.IsNaN(others) || math.IsInf(others, 0) {
		return unproven("a working combination may sell part of this position")
	}
	working := 0.0
	if run.stop.Open {
		working = orderbook.Remaining(run.stop)
	}
	quantity := r.RestoreQuantity(held, others)
	run.missing = max(0, float64(quantity)-working)
	if run.missing < 1 {
		run.end(ctx, orderbook.StopRestoreNotNeeded, "")
		return 0, false
	}
	return quantity, true
}

// attempt sends the one order: the stop itself at its old size, or a new trail
// on the old terms. A refusal before anything is stored for the send leaves
// the attempt unused, and only a passing one is waited out.
func (run *stopRestoreRun) attempt(ctx context.Context, quantity int) {
	s, r := run.s, run.r
	level := r.Level(run.stop)
	trail := orderbook.CloneTrailSpec(r.Stop.Trail)
	trail.StopPrice, trail.StopPriceAt, trail.StopPriceSource = 0, time.Time{}, ""
	// The preview rounds a sell stop down to the grid, which would loosen it.
	trail.InitialStopPrice = orderprice.CeilToTick(level, orderprice.StopTick(r.Stop.Contract, level))
	params := rpc.OrderPreviewParams{Action: rpc.OrderActionSell, Contract: r.Stop.Contract, Quantity: quantity, OrderType: r.Stop.OrderType, Trail: trail,
		TriggerMethod: r.Stop.TriggerMethod, Strategy: rpc.OrderStrategyBrokerTrail, TIF: r.Stop.TIF, OutsideRTH: r.Stop.OutsideRTH,
		TimeoutMs: int(protectiveStopGuardWriteTimeout.Milliseconds())}
	grant := protectiveStopGuardWriteGrant{Kind: protectiveStopGuardRestore, Quantity: quantity, Trail: trail}
	grow := run.stop.Open
	if grow {
		params.ReplaceID, params.Source = run.stop.OrderRef, run.stop.Source
		grant.OrderRef, grant.ReservedOrderID, grant.Filled = run.stop.OrderRef, run.stop.ReservedOrderID, run.stop.Filled
	}
	// Placed at or above the price, a new stop would sell on arrival: a sale
	// nobody reviewed. A stop that grows still works at the broker, so it
	// has not been reached.
	belowThePrice := func() error {
		if grow {
			return nil
		}
		return s.stopBelowThePrice(ctx, r.Stop.Contract, trail.InitialStopPrice)
	}
	s.brokerWrites.protectiveStopGuardGrant.Store(&grant)
	defer s.brokerWrites.protectiveStopGuardGrant.Store(nil)

	var preview *rpc.OrderPreviewResult
	err := belowThePrice()
	if err == nil {
		preview, err = s.previewOrder(ctx, params)
	}
	if err == nil {
		err = restoredStopChange(preview, params)
	}
	if err != nil {
		run.refused(ctx, err)
		return
	}
	staged := false
	use := func() error {
		// Again right before the send, the last moment it can be refused.
		if err := belowThePrice(); err != nil {
			return err
		}
		used := r
		used.State, used.AttemptedAt, used.TokenID, used.Quantity = orderbook.StopRestoreAttempted, s.orderNow(), preview.PreviewTokenID, quantity
		used.OrderRef = preview.Draft.OrderRef
		if grow {
			used.OrderRef = run.stop.OrderRef
		}
		if err := s.saveStopRestores(ctx, used); err != nil {
			return fmt.Errorf("the attempt cannot be recorded: %w", err)
		}
		run.r, staged = used, true
		return nil
	}
	if grow {
		_, err = s.modifyOrderStaged(ctx, rpc.OrderModifyParams{ID: run.stop.OrderRef, PreviewToken: preview.PreviewToken, Origin: rpc.OrderOriginDaemonProtectiveGuard}, use)
	} else {
		placed := grant
		placed.PlaceTokenID = preview.PreviewTokenID
		s.brokerWrites.protectiveStopGuardGrant.Store(&placed)
		_, err = s.placeOrderStaged(ctx, rpc.OrderPlaceParams{PreviewToken: preview.PreviewToken, Origin: rpc.OrderOriginDaemonProtectiveGuard}, use)
	}
	if err != nil && !staged {
		// The write path has a check of its own between the two, in words for
		// a person who previews again.
		run.refused(ctx, cmp.Or(asStopReached(belowThePrice()), err))
		return
	}
	if err != nil {
		s.warnf("protective OCA: put back the stop %s: %v", r.Stop.OrderRef, err)
	}
	// The broker's answer, for as long as a changed stop's is waited for.
	deadline := time.Now().Add(cmp.Or(s.testSeams.protectiveOCAConfirmWaitForTest, protectiveOCAConfirmWait))
	for {
		if journal, err := s.readOrderJournal(); err == nil {
			run.journal = journal
		}
		if run.r.Answer(run.journal) != orderbook.RestoreUnanswered || time.Now().After(deadline) || ctx.Err() != nil {
			break
		}
		time.Sleep(protectiveOCAConfirmPoll)
	}
	run.settleAttempt(ctx)
}

// settleAttempt reads what became of the one attempt. It is never repeated.
func (run *stopRestoreRun) settleAttempt(ctx context.Context) {
	switch run.r.Answer(run.journal) {
	case orderbook.RestoreWorks:
		run.end(ctx, orderbook.StopRestoreDone, "")
	case orderbook.RestoreUnsent:
		run.fail(ctx, "the stop Canary sent to replace it never reached the broker")
	case orderbook.RestoreRefused:
		run.fail(ctx, "the broker refused the stop Canary sent to replace it, or ended it")
	default:
		why := fmt.Sprintf("the stop Canary sent to replace it, %s, may or may not have reached the broker", run.r.OrderRef)
		if !sameExecutionsDay(run.r.AttemptedAt, run.s.orderNow()) {
			run.fail(ctx, why)
			return
		}
		run.hold(ctx, why)
	}
}

// stopReachedError says that a stop at its old level would sell on arrival.
type stopReachedError struct{ price float64 }

func (e *stopReachedError) Error() string {
	return fmt.Sprintf("the price is already at or below the stop (%s now), so the stop would sell at once", orderbook.FormatStopLevel(e.price))
}

// errStopPriceUnknown is waited out: without a price nobody can tell whether
// the stop would sell on arrival.
var errStopPriceUnknown = errors.New("there is no current price to tell whether the stop would sell at once")

// stopBelowThePrice refuses a sell stop at level unless the bid and the last
// trade are both known to be above it.
func (s *Server) stopBelowThePrice(ctx context.Context, contract rpc.ContractParams, level float64) error {
	quote, err := s.fetchPreviewQuote(ctx, contract, previewMinTickTimeout)
	if err != nil || quote.Bid == nil || !positiveFinite(*quote.Bid) || quote.Stale || quote.DataType != rpc.MarketDataLive && quote.DataType != rpc.MarketDataFrozen {
		return errStopPriceUnknown
	}
	price := *quote.Bid
	if quote.Last != nil && positiveFinite(*quote.Last) {
		price = min(price, *quote.Last)
	}
	if level >= price {
		return &stopReachedError{price: price}
	}
	return nil
}

// asStopReached is err when it says the stop has been reached, else nil.
func asStopReached(err error) error {
	if _, ok := errors.AsType[*stopReachedError](err); ok {
		return err
	}
	return nil
}

// refused takes a refusal that came before the attempt was used: the freeze,
// evidence that cannot be read just now or moved meanwhile is waited out;
// anything else ends the record.
func (run *stopRestoreRun) refused(ctx context.Context, err error) {
	if reached, ok := errors.AsType[*stopReachedError](err); ok {
		run.fail(ctx, reached.Error())
		return
	}
	if errors.Is(err, errStopPriceUnknown) {
		run.hold(ctx, errStopPriceUnknown.Error())
		return
	}
	_, moved := errors.AsType[*portfolioMovedError](err)
	if moved || ctx.Err() != nil || errors.Is(err, errTradingFrozen) || errors.Is(err, errBrokerSessionChanged) || errors.Is(err, ibkrlib.ErrIBKRUnavailable) ||
		automaticTransientRefusal(rpc.TradeProposalSubmitResult{Blockers: previewFailureBlockers(err)}, nil, nil) {
		run.hold(ctx, err.Error())
		return
	}
	run.fail(ctx, "it cannot be placed: "+err.Error())
}

// restoredStopChange refuses a preview that is not the stop as it stood.
func restoredStopChange(preview *rpc.OrderPreviewResult, asked rpc.OrderPreviewParams) error {
	if preview == nil || !preview.SubmitEligible {
		return errors.New("the broker's review of the stop does not allow sending it")
	}
	draft := preview.Draft
	if draft.Quantity != asked.Quantity || !strings.EqualFold(draft.Action, asked.Action) || draft.Contract.ConID != asked.Contract.ConID ||
		!strings.EqualFold(draft.OrderType, asked.OrderType) || !strings.EqualFold(draft.TIF, asked.TIF) || draft.OutsideRTH != asked.OutsideRTH ||
		(asked.TriggerMethod != rpc.OrderTriggerMethodDefault && draft.TriggerMethod != asked.TriggerMethod) || !orderbook.TrailSpecsEquivalent(draft.Trail, asked.Trail) {
		return errors.New("its reviewed terms are not the stop's own")
	}
	return nil
}
