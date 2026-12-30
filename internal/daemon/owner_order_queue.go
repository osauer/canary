// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/orderprice"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Exact owner orders use midpoint-at-send within
// a signed cap/floor. Full-position stops wait until broker acceptance and
// follow position size without resetting the trail. V1 rule queues retain
// their original, narrower authority.
func ownerQueueProtection(t rpc.QueuedAuthTerms) bool {
	return t.Version == 2 && t.OwnerOrder != nil && t.OwnerOrder.FullPosition
}

// V2 never interprets a legacy error without a send disposition as proof
// that nothing went out. An acknowledgement always takes precedence.
func queuedJournalSendOutcome(events []orderbook.OrderJournalEvent, rec queuedAuthRecord) (orderbook.OrderSendOutcome, string) {
	if !queuedOwnerOrder(rec.Terms) {
		return orderbook.OrderJournalSendOutcome(events, rec.PreviewTokenID)
	}
	var attempted, unsent, unknown bool
	var ref string
	for _, ev := range events {
		if rec.PreviewTokenID == "" || ev.PreviewTokenID != rec.PreviewTokenID {
			continue
		}
		if ev.OrderRef != "" {
			ref = ev.OrderRef
		}
		switch ev.Type {
		case orderbook.OrderJournalEventSendCompleted, orderbook.OrderJournalEventBrokerAcknowledged, orderbook.OrderJournalEventStatusUpdated:
			return orderbook.OrderSendReached, ref
		case orderbook.OrderJournalEventSendAttempted:
			attempted = true
		case orderbook.OrderJournalEventSendError:
			if ev.SendDisposition == "definitely_unsent" {
				unsent = true
			} else {
				unknown = true
			}
		}
	}
	if unknown || attempted && !unsent {
		return orderbook.OrderSendUnclear, ref
	}
	if unsent {
		return orderbook.OrderSendFailedUnsent, ref
	}
	return orderbook.OrderSendNone, ref
}

func ownerQueueProblem(t rpc.QueuedAuthTerms) string {
	if queuedExitPlanVersion(t.Version) {
		return exitPlanTermsProblem(t)
	}
	o := t.OwnerOrder
	if t.Version != 2 || o == nil || t.Contract.ConID <= 0 || !slices.Contains([]string{"STK", "OPT"}, t.Contract.SecType) ||
		t.AccountID == "" || !slices.Contains([]string{"paper", "live"}, t.AccountMode) || t.MaxQuantity <= 0 || t.MaxQuantity > 1000000 ||
		!slices.Contains([]string{"BUY", "SELL"}, t.Action) || t.Currency != t.Contract.Currency || t.ArmDeadline.IsZero() {
		return "invalid owner-order identity or quantity"
	}
	if o.Plan != nil || o.StockTrail != nil {
		return "an exit plan's terms in a version-2 record"
	}
	if o.FullPosition {
		if t.Contract.SecType != "STK" || t.Action != "SELL" || !orderprice.IsTrail(o.OrderType) || o.Trail == nil ||
			!positiveFinite(o.Trail.InitialStopPrice) || !t.NotAfter.IsZero() || t.Style != "broker_trail" ||
			o.AdaptivePriority != "" || o.Add || !slices.Contains([]string{"DAY", "GTC"}, t.TIF) || t.PositionQuantity <= 0 {
			return "invalid full-position protection mandate"
		}
		if err := validateModifyTrailDraft(o.OrderType, rpc.OrderDraft{OrderType: o.OrderType, Trail: o.Trail}); err != nil {
			return err.Error()
		}
	} else if o.OrderType != "LMT" || o.Trail != nil || t.Style != "midpoint_bounded" || t.Concession != 0 ||
		!positiveFinite(t.WorstPrice) || !positiveFinite(t.MaxSpreadPctOfMid) || t.MaxSpreadPctOfMid > 100 || t.TIF != "DAY" ||
		!t.NotAfter.After(t.NotBefore) || t.NotAfter.Sub(t.NotBefore) > queuedSendWindow || o.AdaptivePriority != queuedOwnerAdaptivePriority(t.Contract) || o.OutsideRTH {
		return "invalid midpoint owner order"
	}
	if !o.FullPosition && (!slices.Contains([]string{"open", "increase", "reduce", "close"}, t.PositionEffect) ||
		(t.Action == "SELL" && t.PositionQuantity <= 0) ||
		(proposalrow.CloseReduceEffect(t.PositionEffect) && float64(t.MaxQuantity) > math.Abs(t.PositionQuantity))) {
		return "owner order would reverse or open a short position"
	}
	return ""
}

// prepareOwnerQueue resolves broker identity and position before producing
// signed terms. It does not mint a preview token or transmit an order.
func (e *proposalEngine) prepareOwnerQueue(ctx context.Context, p rpc.TradeProposalQueuePrepareParams) (out rpc.TradeProposalQueuePrepareResult, err error) {
	r := &ownerQueueRun{p: p, now: e.clock()}
	out.AsOf = r.now
	if out.Blockers = e.ownerQueueAuthority(r); len(out.Blockers) > 0 {
		return out, nil
	}
	if out.Blockers, err = e.ownerQueueOrder(ctx, r, &out); err != nil || len(out.Blockers) > 0 {
		return out, err
	}
	if out.Blockers = e.server.ownerQueueContract(ctx, r); len(out.Blockers) > 0 {
		return out, nil
	}
	if out.Blockers = e.server.ownerQueueWaits(r); len(out.Blockers) > 0 {
		return out, nil
	}
	if out.Blockers = e.server.ownerQueuePosition(ctx, r); len(out.Blockers) > 0 {
		return out, nil
	}
	if out.Blockers = e.ownerQueueTerms(ctx, r); len(out.Blockers) > 0 {
		return out, nil
	}
	if blockers := e.automaticIntentBlockers(r.prop, r.scope); len(blockers) > 0 {
		out.Blockers = blockers
		return out, nil
	}
	rec, reference, blockers, err := e.ownerQueueStore(ctx, r)
	if err != nil || len(blockers) > 0 {
		out.Blockers = blockers
		return out, err
	}
	view := rec.view()
	out.Accepted, out.QueuedRef, out.Queue = true, reference, &view
	out.Readiness = e.classifyReadiness(r.prop, nil, true, nil)
	if r.p.FullPosition && out.Readiness.Code == rpc.ReadinessOpeningWindow {
		out.Readiness.Code = rpc.ReadinessReady
	}
	return out, nil
}

func (e *proposalEngine) resolveOwnerQueue(ctx context.Context, rec queuedAuthRecord) (rpc.TradeProposal, []rpc.TradingBlocker, string, string) {
	t := rec.Terms
	p := rpc.TradeProposal{Key: t.Key, Bucket: t.Bucket, Revision: t.RevisionAtQueue, Contract: t.Contract, Action: t.Action, Quantity: t.MaxQuantity, PositionQuantity: t.PositionQuantity, PositionEffect: t.PositionEffect, OrderType: t.OwnerOrder.OrderType, TIF: t.TIF, Trail: orderbook.CloneTrailSpec(t.OwnerOrder.Trail)}
	capture := e.server.capturePreviewOrderPositionAuthority
	if queuedPlanTrail(t) || queuedPlanFirstSale(t) {
		// An exit plan sells from its option's line, re-read now: never a
		// strategy's bought leg (strategy_line.go).
		capture = func(ctx context.Context, _ rpc.TradingStatus, c rpc.ContractParams, action string, qty int) (orderPositionAuthority, error) {
			return e.server.captureOptionLinePosition(ctx, c, action, qty)
		}
	}
	position, err := capture(ctx, e.server.currentTradingStatus(), t.Contract, t.Action, t.MaxQuantity)
	if err != nil {
		return p, preparedBlocker(previewPositionUnavailableCode, err.Error()), "", ""
	}
	current := position.Impact.Before
	if ownerQueueProtection(t) {
		if e.server.hasAttachedStockStop(t.Contract) {
			return p, preparedBlocker("attached_stop_overlap", "An added-lot stop overlaps this full-position mandate; review protection first."), "", ""
		}
		if current <= 0 {
			return p, nil, queuedReasonPositionChanged, "the position closed; its protection queue is cancelled"
		}
		if math.Trunc(current) != current || current > 1000000 {
			return p, preparedBlocker("queue_position_unavailable", "Whole-share coverage cannot be verified."), "", ""
		}
		p.Quantity, p.PositionQuantity = int(current), current
	} else if queuedPlanTrail(t) {
		// A trail signs up to the whole line and sells what is held when it
		// fires: a smaller line (the first sale filled, or a hand sale) is
		// expected, and a closed one ends it.
		if current <= 0 {
			return p, nil, queuedReasonPositionChanged, "the option position closed; the exit plan ends"
		}
		qty, ok := trailSendQuantity(current, trailLineCap(rec)-rec.Watch.SaleFilled)
		if !ok {
			return p, preparedBlocker("queue_position_unavailable", "Whole-contract coverage cannot be verified."), "", ""
		}
		p.Quantity, p.PositionQuantity = qty, current
	} else if queuedPlanFirstSale(t) {
		// A plan's first sale sells its signed quantity while at least that
		// much is held: an owner who added to the line still wants it sold.
		// Less than that held (sold by hand, say) withdraws it.
		if current < float64(t.MaxQuantity) {
			return p, nil, queuedReasonPositionChanged, fmt.Sprintf("less is held (%g) than the first sale signed (%d), perhaps sold by hand; the first sale is withdrawn and the exit line still covers what is held", current, t.MaxQuantity)
		}
		p.PositionQuantity = current
	} else if current != t.PositionQuantity {
		return p, nil, queuedReasonPositionChanged, "the position changed after confirmation; prepare the exact order again"
	}
	_, policy := e.server.policies.protectionPolicies.Active()
	// A trail that has fired sells on the terms the owner signed (their spread
	// limit included): the line was crossed, and a policy edit since must not
	// stop the exit. Before it fires, a changed policy holds it.
	if policy.EffectiveFingerprint != t.PolicyFingerprint && !(queuedPlanTrail(t) && !rec.Watch.TriggeredAt.IsZero()) {
		return p, preparedBlocker("queue_policy_changed", "The policy changed after confirmation; the queue is held."), "", ""
	}
	return p, nil, "", ""
}

// ownerQueueHandAuthored reports a single order the owner wrote for the
// queue: not a copied proposal row, not full-position protection and not a
// record of an exit plan.
func ownerQueueHandAuthored(t rpc.QueuedAuthTerms) bool {
	return t.OwnerOrder != nil && t.Bucket == "owner_order" && !t.OwnerOrder.FullPosition && queuedPlanOf(t) == nil
}

// submitOwnerQueue runs through the existing preview and place gates. The
// queue's shared beforePlace callback journals its intent before any frame.
func (e *proposalEngine) submitOwnerQueue(ctx context.Context, rec queuedAuthRecord, prop rpc.TradeProposal, opts proposalSubmitOptions) (out rpc.TradeProposalSubmitResult, err error) {
	if ownerQueueProtection(rec.Terms) && e.server.hasAttachedStockStop(rec.Terms.Contract) {
		return out, errBadRequest("attached stop overlaps full-position protection")
	}
	if rec.Terms.Action == "BUY" && rec.Terms.Contract.SecType == "STK" {
		ctx = context.WithValue(ctx, ownerQueueAdmissionKey{}, &ownerQueueAdmission{QueueID: rec.Terms.QueueID, ConID: rec.Terms.Contract.ConID, Quantity: rec.Terms.MaxQuantity, Cap: rec.Terms.WorstPrice})
	}
	// All intents, including owner-authored rows, share exact-contract/side
	// broker inventory and unacknowledged-send checks under brokerWriteMu.
	if blockers := e.reductionOrderBlockers(ctx, prop, true); len(blockers) > 0 {
		out.Blockers = blockers
		return out, nil
	}
	t, o := rec.Terms, rec.Terms.OwnerOrder
	p := rpc.OrderPreviewParams{Action: t.Action, Contract: t.Contract, Quantity: prop.Quantity, OrderType: o.OrderType, TIF: t.TIF, Trail: orderbook.CloneTrailSpec(o.Trail), TriggerMethod: o.TriggerMethod, OutsideRTH: o.OutsideRTH, AdaptivePriority: o.AdaptivePriority, Add: o.Add, Source: "owner-queue", TimeoutMs: int(queuedSubmitTimeout / time.Millisecond)}
	switch {
	case o.FullPosition:
		p.Strategy = rpc.OrderStrategyBrokerTrail
	case queuedPlanTrail(t):
		// The trail sells with no minimum price, said so explicitly.
		// A fired trail works its price down, attempt by attempt, from the
		// mid to halfway to the bid to the bid (trailSaleSteps), inside the
		// signed spread limit, with no minimum price.
		p.Strategy = rpc.OrderStrategyBoundedLimit
		p.Bounded = trailSaleBound(rec.Watch.SaleStep, t.MaxSpreadPctOfMid)
	case queuedPlanFirstSale(t) && t.WorstPrice == 0:
		// A first sale signed without a minimum sells at the mid with no
		// worst price, said so explicitly.
		p.Strategy = rpc.OrderStrategyBoundedLimit
		p.Bounded = &rpc.OrderBoundedLimit{Concession: 0, NoWorstPrice: true, MaxSpreadPctOfMid: t.MaxSpreadPctOfMid}
	default:
		p.Strategy = rpc.OrderStrategyBoundedLimit
		p.Bounded = &rpc.OrderBoundedLimit{Concession: 0, WorstPrice: t.WorstPrice, MaxSpreadPctOfMid: t.MaxSpreadPctOfMid}
	}
	// The owner's own order is judged again at the send, as an immediate
	// one is: the book may have changed since it was signed. A stop or an
	// exit plan the owner armed is not held back by the cover rule.
	p.HandPlaced = ownerQueueHandAuthored(t)
	preview, err := e.server.previewOrder(ctx, p)
	if err != nil {
		return out, err
	}
	out.Preview = sanitizeProposalPreviewForProposal(preview, prop)
	if !preview.SubmitEligible {
		out.Blockers = preparedBlocker("preview_not_submit_eligible", "The broker preview is not eligible.")
		return out, nil
	}
	// The owner confirmed these exact warning facts with the terms, compared
	// as the immediate path compares them (validateStockAddDraft). Changed
	// warnings need another confirmation; a previous acknowledgement cannot
	// cover new risk.
	accept := false
	if preview.Draft.Add != nil && len(preview.Draft.Add.Plan.Warnings) > 0 {
		if !slices.Equal(o.AddWarnings, preview.Draft.Add.Plan.Warnings) {
			out.Blockers = preparedBlocker("queue_new_add_warning", "New addition warnings require a fresh owner confirmation.")
			return out, nil
		}
		accept = true
	}
	if err = opts.beforePlace(prop, preview); err != nil {
		return out, err
	}
	placed, err := e.server.proposalPlaceOrder(ctx, rpc.OrderPlaceParams{PreviewToken: preview.PreviewToken, AcceptAddWarnings: accept, Origin: rpc.OrderOriginDaemonOwnerQueued})
	if err != nil {
		opts.placeRefused(err)
		return out, err
	}
	out.Accepted, out.Place, out.OrderRef, out.PreviewTokenID = placed.Accepted, placed, placed.OrderRef, placed.PreviewTokenID
	return out, nil
}

// queuedOwnerAdaptivePriority is the algorithm a queued midpoint order carries:
// Normal where the contract can carry Adaptive (adaptiveSupported), otherwise a
// plain limit at the same bounded price.
func queuedOwnerAdaptivePriority(contract rpc.ContractParams) string {
	if adaptiveSupported(contract) {
		return "Normal"
	}
	return ""
}
