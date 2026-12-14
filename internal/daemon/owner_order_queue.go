package daemon

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v3/internal/rpc"
)

// Owner decision 2026-10-10: exact owner orders use midpoint-at-send within
// a signed cap/floor. Full-position stops wait until broker acceptance and
// follow position size without resetting the trail. V1 rule queues retain
// their original, narrower authority.
func ownerQueueProtection(t rpc.QueuedAuthTerms) bool {
	return t.Version == 2 && t.OwnerOrder != nil && t.OwnerOrder.FullPosition
}

// V2 never interprets a legacy error without a send disposition as proof
// that nothing went out. An acknowledgement always takes precedence.
func queuedJournalSendOutcome(events []orderJournalEvent, rec queuedAuthRecord) (orderSendOutcome, string) {
	if !queuedOwnerOrder(rec.Terms) {
		return orderJournalSendOutcome(events, rec.PreviewTokenID)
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
		case orderJournalEventSendCompleted, orderJournalEventBrokerAcknowledged, orderJournalEventStatusUpdated:
			return orderSendReached, ref
		case orderJournalEventSendAttempted:
			attempted = true
		case orderJournalEventSendError:
			if ev.SendDisposition == "definitely_unsent" {
				unsent = true
			} else {
				unknown = true
			}
		}
	}
	if unknown || attempted && !unsent {
		return orderSendUnclear, ref
	}
	if unsent {
		return orderSendFailedUnsent, ref
	}
	return orderSendNone, ref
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
		if t.Contract.SecType != "STK" || t.Action != "SELL" || !isTrailOrderType(o.OrderType) || o.Trail == nil ||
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
		(proposalCloseReduceEffect(t.PositionEffect) && float64(t.MaxQuantity) > math.Abs(t.PositionQuantity))) {
		return "owner order would reverse or open a short position"
	}
	return ""
}

// prepareOwnerQueue resolves broker identity and position before producing
// signed terms. It does not mint a preview token or transmit an order.
func (e *proposalEngine) prepareOwnerQueue(ctx context.Context, p rpc.TradeProposalQueuePrepareParams) (out rpc.TradeProposalQueuePrepareResult, err error) {
	now, s := e.clock(), e.server
	out.AsOf = now
	block := func(code, message string) (rpc.TradeProposalQueuePrepareResult, error) {
		out.Blockers = preparedBlocker(code, message)
		return out, nil
	}
	if !e.queued.attached() || s == nil || s.protectionPolicies == nil {
		return block("queue_unavailable", "Queued authorisations are unavailable.")
	}
	scope := e.currentScope()
	if !brokerScopeConcrete(scope) || p.AccountID != scope.Account || p.AccountMode != scope.Mode {
		return block("queued_scope_mismatch", "Confirm the connected account and mode before queueing.")
	}
	if s.tradingFrozen() {
		return block(rpc.ReadinessTradingFrozen, tradingFrozenBlockerMessage)
	}
	var order rpc.OrderPreviewParams
	var prop rpc.TradeProposal
	if p.Order != nil {
		if p.Key != "" || p.Revision != "" || p.Quantity != 0 {
			return block("queue_request_invalid", "Choose an exact order or a proposal, not both.")
		}
		order = *p.Order
		if order.ReplaceID != "" || order.BondOrder != nil || order.Source != "" {
			return block("queue_request_invalid", "This queue supports a new stock or single-leg option order only.")
		}
	} else {
		var blockers []rpc.TradingBlocker
		prop, blockers, err = e.resolveForPreparation(ctx, p.Key, p.Revision)
		if err != nil || len(blockers) > 0 {
			out.Blockers = blockers
			return out, err
		}
		if prop.Shadow {
			out.Blockers = shadowProposalBlockers(prop)
			return out, nil
		}
		// A held mandate row waits for a verdict; nobody queues it either.
		if blockers := mandateHeldBlockers(prop); len(blockers) > 0 {
			out.Blockers = blockers
			return out, nil
		}
		// The core's row is sent in session at the live mid, inside its
		// window (core-sleeve.md, "Window and order terms"): a queue to the
		// open would cap it at the row's reference price, the series' last
		// close, and a higher open would leave it unsent, and the queue's
		// terms carry none of the row's typed buy exception. Its readiness
		// already says it is not queueable; this is the same answer here.
		if prop.Bucket == rpc.TradeProposalBucketCoreRebalance {
			return block("queue_bucket_not_queueable", "The core's row is sent in session at the live mid, inside its window; review it while its exchange is open.")
		}
		if prop.Bucket == rpc.TradeProposalBucketStrategyRebalance {
			return block("queue_bucket_not_queueable", "A strategy's row is sent in session at the live mid, inside its window, as the core's is; review it while its exchange is open.")
		}
		out.Proposal = &prop
		quantity := prop.Quantity
		if p.Quantity < 0 || p.Quantity > prop.Quantity {
			return block("queue_quantity", "The exact quantity must fit the proposal.")
		}
		if p.Quantity > 0 {
			quantity = p.Quantity
		}
		order = proposalOrderPreviewParams(prop, quantity, 0)
		if p.WorstPrice == 0 && prop.LimitPrice != nil {
			p.WorstPrice = *prop.LimitPrice
		}
	}
	if order.AttachedStop != nil {
		return block("protected_add_queue_unsupported", "Entry and attached stop require an immediate exact review; this pair cannot be queued.")
	}
	order.Action = strings.ToUpper(strings.TrimSpace(order.Action))
	order.OrderType = strings.ToUpper(strings.TrimSpace(order.OrderType))
	if order.OrderType == "" {
		order.OrderType = rpc.OrderTypeLMT
	}
	if order.TIF == "" {
		order.TIF = rpc.OrderTIFDay
	}
	if order.Contract.ConID <= 0 || !slices.Contains([]string{"STK", "OPT"}, order.Contract.SecType) || order.Quantity <= 0 {
		return block("queue_contract_inexact", "Choose an exact contract and positive quantity.")
	}
	authority, err := s.captureOrderPreviewBrokerAuthority()
	if err != nil {
		return block(rpc.ReadinessBrokerUnavailable, "Broker identity could not be verified.")
	}
	done := timeStep(ctx, stepContract)
	contract, err := s.resolvePreviewOrderContract(ctx, authority, order.Contract, previewMinTickTimeout)
	done()
	if err != nil {
		return block(previewContractUnresolvedCode, err.Error())
	}
	if !p.FullPosition {
		market, known := quoteSessionMarketForContract(contract)
		session, ok := s.previewSession(market, now)
		if !known || !ok {
			return block("queue_session_unknown", "The current exchange session cannot be verified.")
		}
		offset, _ := s.readinessOpeningOffset(market, prop.Bucket, now)
		if session.IsOpen && !now.Before(session.Open.Add(offset)) {
			return block("queue_not_offered", "The market is ready; place the order now.")
		}
	}
	done = timeStep(ctx, stepPosition)
	position, err := s.capturePreviewOrderPositionAuthority(ctx, s.currentTradingStatus(), contract, order.Action, order.Quantity)
	done()
	if err != nil {
		return block(previewPositionUnavailableCode, err.Error())
	}
	// An order the owner wrote is hand-placed whether it is sent now or at
	// the open: the cover rule answers before anything is signed. Protection
	// armed on the full position trails every share held, whatever the row
	// it was armed from proposed, so it is judged on the whole line (owner,
	// 2026-12-08 17:10 CET: refused at arming; one already armed is left).
	if p.Order != nil || p.FullPosition {
		draft := rpc.OrderDraft{Action: order.Action, Contract: contract, Quantity: order.Quantity}
		if p.FullPosition {
			draft.Quantity = max(draft.Quantity, int(position.Impact.Before))
		}
		done = timeStep(ctx, stepCover)
		err := s.uncoveredShortRefusal(ctx, s.currentTradingStatus(), draft, position.Impact, true, orderPreviewReplaceTarget{})
		done()
		if err != nil {
			if r, ok := errors.AsType[*previewRefusal](err); ok && len(r.blockers) > 0 {
				out.Blockers = r.blockers
				return out, nil
			}
			return block(previewUncoveredShortCode, err.Error())
		}
	}
	policy, status := s.protectionPolicies.Active()
	bound := p.WorstPrice
	if bound == 0 && order.LimitPrice != nil {
		bound = *order.LimitPrice
	}
	prop.Contract, prop.Action, prop.Quantity, prop.PositionQuantity, prop.PositionEffect = contract, order.Action, order.Quantity, position.Impact.Before, position.Impact.Effect
	prop.Revision, prop.CreatedAt = nonEmptyString(prop.Revision, "owner"), now
	prop.LimitPrice = &bound
	if prop.Key == "" {
		prop.Key = fmt.Sprintf("owner:%d:%s", contract.ConID, order.Action)
		prop.Bucket = "owner_order"
	}
	var terms rpc.QueuedAuthTerms
	if p.FullPosition {
		if s.hasAttachedStockStop(contract) {
			return block("attached_stop_overlap", "An added-lot stop already exists; review its protection before creating a full-position mandate.")
		}
		if order.Action != "SELL" || contract.SecType != "STK" || !isTrailOrderType(order.OrderType) || position.Impact.Before < 1 || math.Trunc(position.Impact.Before) != position.Impact.Before {
			return block("queue_protection_invalid", "Full-position trailing protection requires whole long stock shares.")
		}
		if order.Trail == nil || !positiveFinite(order.Trail.InitialStopPrice) {
			return block("queue_stop_missing", "The exact trail and starting stop are required.")
		}
		market, ok := quoteSessionMarketForContract(contract)
		if !ok {
			return block("queue_session_unknown", "The contract market could not be identified.")
		}
		terms = rpc.QueuedAuthTerms{Version: 2, Broker: scope.brokerField(), AccountID: scope.Account, AccountMode: scope.Mode, Key: prop.Key, Bucket: prop.Bucket, RevisionAtQueue: prop.Revision, Contract: contract, Action: order.Action, PositionEffect: "close", PositionQuantity: position.Impact.Before, MaxQuantity: int(position.Impact.Before), Style: "broker_trail", Currency: contract.Currency, Market: string(market), NotBefore: now, ArmDeadline: now.Add(queuedArmWindow), TIF: order.TIF, PolicyFingerprint: status.EffectiveFingerprint}
	} else {
		var blockers []rpc.TradingBlocker
		terms, blockers = e.queuedTerms(prop, policy, status, order.Quantity, scope, now)
		if len(blockers) > 0 {
			out.Blockers = blockers
			return out, nil
		}
		terms.Version, terms.Style, terms.Concession, terms.WorstPrice = 2, "midpoint_bounded", 0, bound
	}
	terms.OwnerOrder = &rpc.QueuedOwnerOrder{OrderType: order.OrderType, Trail: cloneTrailSpec(order.Trail), TriggerMethod: order.TriggerMethod, OutsideRTH: order.OutsideRTH, FullPosition: p.FullPosition, Add: order.Action == "BUY" && contract.SecType == "STK" && position.Impact.Before >= 0}
	if !p.FullPosition {
		terms.OwnerOrder.AdaptivePriority = queuedOwnerAdaptivePriority(contract)
	}
	if terms.OwnerOrder.Add {
		// The owner signs the Add warnings the plan review shows, priced at the
		// signed cap. A plan that cannot be computed now carries none, so any
		// warning at the send stops it, as before.
		done = timeStep(ctx, stepAdd)
		plan, err := s.planStockAdd(ctx, rpc.AddParams{Contract: contract, LimitPrice: bound, Quantity: order.Quantity})
		done()
		if err == nil && len(plan.Blockers) == 0 {
			terms.OwnerOrder.AddWarnings = slices.Clone(plan.Warnings)
		}
	}
	if problem := ownerQueueProblem(terms); problem != "" {
		return block("queue_terms_invalid", problem)
	}
	if blockers := e.automaticIntentBlockers(prop, scope); len(blockers) > 0 {
		out.Blockers = blockers
		return out, nil
	}
	id, reference, err := mintQueuedReference()
	if err != nil {
		return out, err
	}
	terms.QueueID = id
	digest, err := queuedTermsDigest(terms)
	if err != nil {
		return out, err
	}
	rec := &queuedAuthRecord{Version: queuedDocumentVersion, ReferenceHash: sha256.Sum256([]byte(reference)), Terms: terms, TermsDigest: digest, ContractSide: sameContractSide(prop), CreatedAt: now.UTC()}
	var refused bool
	done = timeStep(ctx, stepStore)
	err = e.queued.update(ctx, now, func(records map[string]*queuedAuthRecord) []queuedAuthEvent {
		for _, other := range records {
			if other.ContractSide == rec.ContractSide && sameBrokerScope(other.scope(), scope) && (other.liveIntent() || other.State == rpc.QueuedAuthSent) {
				refused = true
				return nil
			}
		}
		var events []queuedAuthEvent
		for _, other := range records {
			if other.ContractSide == rec.ContractSide && sameBrokerScope(other.scope(), scope) && other.State == rpc.QueuedAuthPrepared {
				events = append(events, other.resolve(queuedEventCancelled, rpc.QueuedAuthCancelled, queuedReasonSuperseded, "replaced before confirmation", now))
			}
		}
		records[id] = rec
		return append(events, rec.transition(queuedEventPrepared, rpc.QueuedAuthPrepared, now))
	})
	done()
	if err != nil {
		return out, err
	}
	if refused {
		return block("queued_intent_exists", "An order for this contract and side is already queued or working.")
	}
	view := rec.view()
	out.Accepted, out.QueuedRef, out.Queue = true, reference, &view
	out.Readiness = e.classifyReadiness(prop, nil, true, nil)
	if p.FullPosition && out.Readiness.Code == rpc.ReadinessOpeningWindow {
		out.Readiness.Code = rpc.ReadinessReady
	}
	return out, nil
}

func (e *proposalEngine) resolveOwnerQueue(ctx context.Context, rec queuedAuthRecord) (rpc.TradeProposal, []rpc.TradingBlocker, string, string) {
	t := rec.Terms
	p := rpc.TradeProposal{Key: t.Key, Bucket: t.Bucket, Revision: t.RevisionAtQueue, Contract: t.Contract, Action: t.Action, Quantity: t.MaxQuantity, PositionQuantity: t.PositionQuantity, PositionEffect: t.PositionEffect, OrderType: t.OwnerOrder.OrderType, TIF: t.TIF, Trail: cloneTrailSpec(t.OwnerOrder.Trail)}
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
	_, policy := e.server.protectionPolicies.Active()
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
	p := rpc.OrderPreviewParams{Action: t.Action, Contract: t.Contract, Quantity: prop.Quantity, OrderType: o.OrderType, TIF: t.TIF, Trail: cloneTrailSpec(o.Trail), TriggerMethod: o.TriggerMethod, OutsideRTH: o.OutsideRTH, AdaptivePriority: o.AdaptivePriority, Add: o.Add, Source: "owner-queue", TimeoutMs: int(queuedSubmitTimeout / time.Millisecond)}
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
	if err = opts.beforePlace(preview); err != nil {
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
