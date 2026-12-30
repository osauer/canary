// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/leveling"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// submitDueAutomatic submits every due record: a pending record whose window
// has closed and whose notice was recorded (a latched record needs no
// notice), and a deferred record once the freeze is lifted. The settling
// rule holds a due record of the current scope while a hand order placed
// after the record was created, or modified since, is still working at the
// broker; the record fires as soon as that order fills or is cancelled, on
// its original window. A held mandate row (no verdict confirms its sizing)
// holds its record the same way. The mandate batch goes in rank order, a row
// waiting at most one window for a better-ranked row on its clock; a refusal
// of one row never holds the others.
func (e *proposalEngine) submitDueAutomatic(ctx context.Context) {
	now := e.clock()
	frozen := e.server != nil && e.server.tradingFrozen()
	scope := e.currentScope()
	// The shared cached inventory decides a hold; a submission fires only
	// after a fresh inventory confirms nothing holds it. Each is read at most
	// once per cycle, and only when a record is due.
	var cached, fresh *automaticSettlingBook
	var served map[string]rpc.TradeProposal
	records := e.automatic.list()
	ordered := e.Snapshot(false).Proposals
	prioritizeCashSweepRecords(records, ordered)
	prioritizeMandateRecords(records, ordered)
	window := time.Duration(0)
	if policy, ok := e.automaticPolicy(); ok {
		window = policy.Authority.VetoDuration()
	}
	for _, rec := range records {
		if !rec.due(now, frozen) {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		// Its record keeps waiting, on its own clock, and goes in the pass
		// where the better row goes.
		if mandateWaitsForBetterRank(rec, records, ordered, now, window) {
			continue
		}
		// A record that fell due while its row's session is closed, or
		// inside the opening window, waits for the open plus the offset.
		if served == nil {
			served = map[string]rpc.TradeProposal{}
			for _, prop := range e.Snapshot(false).Proposals {
				served[automaticRecordKey(prop.Key, prop.Revision)] = prop
			}
		}
		if prop, ok := served[automaticRecordKey(rec.Key, rec.Revision)]; ok {
			if len(mandateHeldBlockers(prop)) > 0 {
				e.holdAutomatic(ctx, rec, automaticHoldMandateVerdict)
				continue
			}
			if at := e.automaticSessionDue(prop, now); at.After(now) {
				if rec.retry && !sameExecutionsDay(rec.SubmittingAt, at) {
					e.endAutomaticRetry(ctx, rec, automaticRetryDayEnded)
					continue
				}
				e.rescheduleAutomatic(ctx, rec, at)
				continue
			}
			if rec.Episode != "" && e.automaticClockBeforeSession(prop, rec, now) {
				e.restartAutomaticClock(ctx, prop, rec, automaticNewSessionReason)
				continue
			}
		}
		if rec.retry {
			hold, end := e.retryEvidence(ctx, rec)
			if end != "" {
				e.endAutomaticRetry(ctx, rec, end)
				continue
			}
			if hold != "" {
				e.holdAutomatic(ctx, rec, hold)
				continue
			}
		}
		// A record of another scope cannot fire here: revalidation against
		// the current proposal set refuses it and the refusal supersedes it.
		if brokerScopeConcrete(scope) && sameBrokerScope(stateio.RecordScope(rec.Broker, rec.AccountID, rec.AccountMode), scope) {
			if cached == nil {
				book := e.automaticSettlingBook(ctx, scope, false)
				cached = &book
			}
			hold := cached.hold(rec)
			if hold == "" {
				if fresh == nil {
					book := e.automaticSettlingBook(ctx, scope, true)
					fresh = &book
				}
				hold = fresh.hold(rec)
			}
			if hold != "" {
				e.holdAutomatic(ctx, rec, hold)
				continue
			}
		}
		e.submitAutomatic(ctx, rec)
	}
}

// automaticHandOrder is one order working at the broker whose origin is not
// the machine's own: placed by hand in TWS or by another API client (no
// journal row, so no origin), or through a human-tty or paired-device
// request, neither of which passed the gate.
type automaticHandOrder struct {
	// Mark names the order and its material terms (automaticOrderMark).
	Mark string
	// RequestedAt is the latest place or modify request the journal holds
	// for the order; zero when the journal does not track it.
	RequestedAt time.Time
	// Order is the broker's view of it, for a rule scoped to one contract
	// (holdSinceOn).
	Order ibkrlib.OrderLifecycleEvent
}

// automaticSettlingBook is one classified reading of the broker's working
// orders. ok is false when no complete, current inventory could be read.
type automaticSettlingBook struct {
	ok   bool
	hand []automaticHandOrder
}

// marks lists the book's hand-order marks for a record's baseline.
func (b automaticSettlingBook) marks() []string {
	var out []string
	for _, order := range b.hand {
		if order.Mark != "" {
			out = append(out, order.Mark)
		}
	}
	sort.Strings(out)
	return out
}

// hold applies the settling rule to rec and returns the hold reason, or ""
// when rec may fire. A working hand order holds rec when it was placed or
// last modified after rec was created: the journal saw a place or modify
// request for it since then, or it bears no mark of rec's baseline — a new
// order, a modified one, or any hand order at all when the baseline could
// not be read. An unreadable inventory holds too: the rule proves an
// absence, so doubt never reads as settled.
func (b automaticSettlingBook) hold(rec automaticSubmissionRecord) string {
	return b.holdSince(rec.CreatedAt, rec.SettlingBaseline, rec.SettlingBaselineKnown)
}

// holdSince applies the settling rule to an intent that began at since with
// the given baseline: automaticHoldHandOrder, automaticHoldUnavailable, or
// "" when nothing holds it.
func (b automaticSettlingBook) holdSince(since time.Time, baseline []string, baselineKnown bool) string {
	if !b.ok {
		return automaticHoldUnavailable
	}
	for _, order := range b.hand {
		if order.RequestedAt.After(since) || !baselineKnown ||
			order.Mark == "" || !slices.Contains(baseline, order.Mark) {
			return automaticHoldHandOrder
		}
	}
	return ""
}

// holdSinceOn is holdSince for an exit plan's sale of one held long option:
// only a hand order on that contract, or one without a contract id that
// could be on it, holds the sale. The account-wide rule keeps a machine
// from acting on a book the owner is changing by hand; a plan's sale acts on
// the owner's own signed terms for one line, and over a plan that runs for
// weeks a resting order elsewhere (a GTC stop on a stock) would blind it.
// What still bounds it: a working sell on the option itself is refused by
// the one-order-per-contract check before any send
// (reductionOrderBlockers), the sale never exceeds what the broker shows
// held, and a sale of a held long option only closes or reduces, so an
// order elsewhere cannot make it open or flip a position. Worst case: the
// trail sells the line while the owner is placing an unrelated hand order.
func (b automaticSettlingBook) holdSinceOn(contract rpc.ContractParams, since time.Time, baseline []string, baselineKnown bool) string {
	if !b.ok {
		return automaticHoldUnavailable
	}
	on := automaticSettlingBook{ok: true}
	for _, h := range b.hand {
		if h.Order.ConID == contract.ConID || h.Order.ConID <= 0 && optionExitSnapshotContractCouldMatch(h.Order, contract) {
			on.hand = append(on.hand, h)
		}
	}
	return on.holdSince(since, baseline, baselineKnown)
}

// automaticSettlingBook reads the broker's working orders in scope and keeps
// the hand orders, each with its mark and its latest journaled request. A
// slow broker read ends at automaticSettlingReadTimeout so it holds this
// cycle's due records rather than stalling the proposal refresh loop.
func (e *proposalEngine) automaticSettlingBook(ctx context.Context, scope stateio.BrokerScope, fresh bool) automaticSettlingBook {
	if e == nil || e.server == nil || ctx == nil {
		return automaticSettlingBook{}
	}
	readCtx, cancel := context.WithTimeout(ctx, automaticSettlingReadTimeout)
	defer cancel()
	snapshot, inventoryScope, err := e.server.brokerOpenOrderInventory(readCtx, fresh)
	if err != nil || !sameBrokerScope(inventoryScope, scope) {
		return automaticSettlingBook{}
	}
	if len(orderbook.WorkingOrders(snapshot, nil, scope)) == 0 {
		return automaticSettlingBook{ok: true}
	}
	views, eventsByKey, err := e.server.loadOrderViews()
	if err != nil {
		return automaticSettlingBook{}
	}
	book := automaticSettlingBook{ok: true}
	for _, order := range orderbook.WorkingOrders(snapshot, views, scope) {
		if automaticSettlingMachineOrigin(order.Origin()) {
			continue
		}
		hand := automaticHandOrder{Mark: automaticOrderMark(order.Order), Order: order.Order}
		if order.Journal != nil {
			hand.RequestedAt = latestOrderRequestAt(eventsByKey.Events(orderbook.OrderViewKey(*order.Journal)))
		}
		book.hand = append(book.hand, hand)
	}
	return book
}

// automaticOrderMark names a working broker order and its material terms, so
// the same mark means the same order, unmodified. What the broker moves by
// itself — a trailing stop's trigger, a trailing limit's price — and fill
// progress are left out: only a modify changes the mark. An order with no
// identity has no mark and can never be proven standing.
func automaticOrderMark(order ibkrlib.OrderLifecycleEvent) string {
	identity := ""
	switch {
	case order.PermID != 0:
		identity = "perm:" + strconv.Itoa(order.PermID)
	case order.ClientIDPresent && order.OrderID != 0:
		identity = "order:" + strconv.Itoa(order.ClientID) + ":" + strconv.Itoa(order.OrderID)
	default:
		return ""
	}
	orderType := strings.ToUpper(strings.TrimSpace(order.OrderType))
	limit := order.LimitPrice
	if orderType == rpc.OrderTypeTRAIL || orderType == rpc.OrderTypeTRAILLIMIT {
		limit = 0
	}
	terms := fmt.Sprintf("%s|%d|%s|%s|%g|%g|%g|%g|%g|%s|%t|%d", identity, order.ConID,
		strings.ToUpper(strings.TrimSpace(order.Action)), orderType, order.TotalQuantity, limit, order.AuxPrice,
		order.TrailingPercent, order.LmtPriceOffset, strings.ToUpper(strings.TrimSpace(order.TIF)), order.OutsideRth, order.TriggerMethod)
	sum := sha256.Sum256([]byte(terms))
	return identity + "#" + hex.EncodeToString(sum[:8])
}

// latestOrderRequestAt is the latest place or modify request among one
// order's journal events; zero when there is none.
func latestOrderRequestAt(events []rpc.OrderEvent) time.Time {
	var latest time.Time
	for _, ev := range events {
		if (ev.Type == orderbook.OrderJournalEventSendAttempted || ev.Type == orderbook.OrderJournalEventModifyRequested) && ev.At.After(latest) {
			latest = ev.At
		}
	}
	return latest
}

// automaticSettlingMachineOrigin reports the origins the settling rule
// treats as the machine's own: the daemon's pre-authorised scheduler and
// queued executor, its protective stop guard, and the agent-origin gated CLI
// through which Desk places
// what the owner authorised. Canary cannot see Desk's receipts, so any
// agent-origin order counts as the gate's.
func automaticSettlingMachineOrigin(origin string) bool {
	switch origin {
	case rpc.OrderOriginDaemonPreAuthorised, rpc.OrderOriginDaemonOwnerQueued, rpc.OrderOriginAgent, rpc.OrderOriginDaemonProtectiveGuard, rpc.OrderOriginDeskAutomatic:
		return true
	default:
		return false
	}
}

// automaticSessionDue moves due to the open plus the opening offset when the
// row's order prices off the regular session and that session is not open
// that long at due (queued-authorisation design). A row that can be placed
// outside the session, or whose market has no calendar, keeps due.
func (e *proposalEngine) automaticSessionDue(prop rpc.TradeProposal, due time.Time) time.Time {
	if e == nil || e.server == nil || !proposalHasContract(prop) {
		return due
	}
	if !proposalNeedsOpenSession(prop) {
		return automaticCurrencySessionDue(prop, due)
	}
	// A sweep bill waits for its own session, like a stock for its exchange.
	market, session, hasMarket, ok := e.proposalSessionAt(prop, due, nil)
	if !hasMarket || !ok || session.State == marketcal.StateUnknown {
		return due
	}
	offset, _ := e.server.readinessOpeningOffset(market, prop.Bucket, e.clock())
	switch {
	case session.IsOpen && !session.Open.IsZero():
		if earliest := session.Open.Add(offset).UTC(); due.Before(earliest) {
			return earliest
		}
	case session.NextOpen != nil:
		return session.NextOpen.Add(offset).UTC()
	}
	return due
}

// automaticCurrencySessionDue keeps a row that may be sent outside its
// exchange's session (a trailing stop with its initial stop price) on its
// own window on a weekday, when it rests at the broker before the open as
// designed, and holds it while the currency market is closed: its preview
// prices the notional off the exact-session FX quote, which the weekend has
// none of, so the send would be refused and never retried (two stock stops
// once fell due on a Saturday afternoon and both failed).
// A row in the base currency needs no quote, but waits the same few hours
// rather than teaching the scheduler the account's base currency.
func automaticCurrencySessionDue(prop rpc.TradeProposal, due time.Time) time.Time {
	switch strings.ToUpper(strings.TrimSpace(proposalOrderPreviewParams(prop, prop.Quantity, 0).OrderType)) {
	case rpc.OrderTypeTRAIL, rpc.OrderTypeTRAILLIMIT:
	default:
		return due
	}
	session, known := leveling.SessionAt(due)
	if !known || session.IsOpen || session.NextOpen == nil || !session.NextOpen.After(due) {
		return due
	}
	return session.NextOpen.UTC()
}

// rescheduleAutomatic moves a due record's submit time, or a deferred
// record's resubmit time, to at. The veto window is not touched.
func (e *proposalEngine) rescheduleAutomatic(ctx context.Context, rec automaticSubmissionRecord, at time.Time) {
	now := e.clock()
	err := e.automatic.update(ctx, func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
		r, ok := records[automaticRecordKey(rec.Key, rec.Revision)]
		if !ok || !r.waiting() {
			return nil
		}
		if r.deferred() {
			if !at.After(r.ResubmitAt) {
				return nil
			}
			r.ResubmitAt = at
		} else {
			if !at.After(r.SubmitAt) {
				return nil
			}
			r.SubmitAt = at
		}
		return []automaticSubmissionEvent{{At: now, Type: automaticEventRescheduled, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode,
			SubmitAt: r.SubmitAt, ResubmitAt: r.ResubmitAt, Reason: "the regular session is not open long enough yet; submits from " + at.Format(time.RFC3339) + ", the open plus the opening offset"}}
	})
	if err != nil && e.server != nil {
		e.server.warnf("pre-authorised protection: reschedule %s for the session: %v", rec.Key, err)
	}
}

// automaticClockBeforeSession reports a record whose veto clock started
// before the regular session it would now be sent in opened.
func (e *proposalEngine) automaticClockBeforeSession(prop rpc.TradeProposal, rec automaticSubmissionRecord, now time.Time) bool {
	if e == nil || e.server == nil || !proposalHasContract(prop) {
		return false
	}
	_, session, hasMarket, ok := e.proposalSessionAt(prop, now, nil)
	return hasMarket && ok && session.IsOpen && !session.Open.IsZero() && rec.CreatedAt.Before(session.Open)
}

// restartAutomaticClock starts a waiting record's veto clock again: a new
// notice is needed (the notice key carries the clock) and the full window
// runs from it, no earlier than the session allows.
func (e *proposalEngine) restartAutomaticClock(ctx context.Context, prop rpc.TradeProposal, rec automaticSubmissionRecord, reason string) {
	now := e.clock()
	window, err := time.ParseDuration(rec.VetoWindow)
	if err != nil || window <= 0 {
		window = policyfiles.DefaultVetoWindow
	}
	due := e.automaticSessionDue(prop, now.Add(window))
	err = e.automatic.update(ctx, func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
		r, ok := records[automaticRecordKey(rec.Key, rec.Revision)]
		if !ok || !r.waiting() {
			return nil
		}
		r.CreatedAt, r.SubmitAt, r.NoticedAt = now, due, time.Time{}
		r.HeldAt, r.HoldReason = time.Time{}, ""
		r.ClockQuantity = r.Quantity
		return []automaticSubmissionEvent{{At: now, Type: automaticEventRescheduled, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, SubmitAt: r.SubmitAt, Reason: reason}}
	})
	if err != nil && e.server != nil {
		e.server.warnf("pre-authorised protection: restart the veto clock of %s: %v", rec.Key, err)
	}
}

// holdAutomatic records that the settling rule holds a due record, once per
// hold and again only when the reason changes. The window is not touched.
func (e *proposalEngine) holdAutomatic(ctx context.Context, rec automaticSubmissionRecord, reason string) {
	now := e.clock()
	err := e.automatic.update(ctx, func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
		r, ok := records[automaticRecordKey(rec.Key, rec.Revision)]
		if !ok || !r.waiting() || (!r.HeldAt.IsZero() && r.HoldReason == reason) {
			return nil
		}
		if r.HeldAt.IsZero() {
			r.HeldAt = now
		}
		r.HoldReason = reason
		return []automaticSubmissionEvent{{At: now, Type: automaticEventHeld, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, SubmitAt: r.SubmitAt, Reason: reason}}
	})
	if err != nil && e.server != nil {
		e.server.warnf("pre-authorised protection: record settling hold for %s: %v", rec.Key, err)
	}
}

// automaticWriteGrant is the request-scoped fact the broker-write gate
// checks for the daemon-preauthorised origin: which proposal the scheduler
// is submitting right now. It exists only while the scheduler holds
// brokerWriteMu, so no other write can observe it.
type automaticWriteGrant struct {
	Key      string
	Revision string
	Bucket   string
	Quantity int
	// ArmedAt is the arming the record's veto clock ran under.
	ArmedAt time.Time
	// Step is set only while the scheduler steps a placed mandate cut: the
	// grant then admits one modify of that order to that limit and no place.
	Step *automaticStepGrant
}

// submitAutomatic performs one automatic submission. The intent (state
// submitting, preview token id) is persisted after the preview is minted and
// before the broker call, so a crash in between is resolved from the order
// journal on restart and never produces a second order. The one retry after a
// restart comes through here too (proposal_automatic_reconcile.go): its intent
// also stores that the retry is used, and once it is stored the record ends
// with this attempt whatever comes of it.
func (e *proposalEngine) submitAutomatic(ctx context.Context, rec automaticSubmissionRecord) {
	s := e.server
	if s == nil {
		return
	}
	s.brokerWrites.brokerWriteMu.Lock()
	defer s.brokerWrites.brokerWriteMu.Unlock()
	current, ok := e.automatic.get(rec.Key, rec.Revision)
	if !ok || !current.waiting() || e.clock().Before(current.ResubmitAt) {
		// A veto or another tick's retry floor landed between the list and
		// the lock. The retry floor is authoritative inside the write lock.
		return
	}
	now := e.clock()
	grant := &automaticWriteGrant{Key: rec.Key, Revision: rec.Revision, Bucket: rec.Bucket, Quantity: rec.Quantity, ArmedAt: current.ArmedAt}
	s.brokerWrites.automaticGrant.Store(grant)
	defer s.brokerWrites.automaticGrant.Store(nil)
	params := rpc.TradeProposalSubmitParams{Key: rec.Key, Revision: rec.Revision, Origin: rpc.OrderOriginDaemonPreAuthorised, TimeoutMs: int(automaticSubmitTimeout.Milliseconds())}
	if rec.EngineBucket == rpc.TradeProposalBucketCashSweep {
		params.Quantity = rec.Quantity
	}
	staged := false
	var placeErr error
	res, err := e.submit(ctx, params, proposalSubmitOptions{automatic: true, placeRefused: func(err error) { placeErr = err }, beforePlace: func(prop rpc.TradeProposal, preview *rpc.OrderPreviewResult) error {
		if rec.EngineBucket == rpc.TradeProposalBucketCashSweep && (rec.Quantity <= 0 || preview.Draft.Quantity > rec.Quantity) {
			return errors.New("cash sweep quantity exceeds the amount in its automatic notice")
		}
		if current.retry {
			if err := e.retryStillProven(ctx, current); err != nil {
				return err
			}
		}
		stageErr := e.automatic.update(ctx, func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
			r, ok := records[automaticRecordKey(rec.Key, rec.Revision)]
			if !ok || !r.waiting() {
				return nil
			}
			r.State = rpc.TradeProposalAutomaticSubmitting
			r.SubmittingAt = e.clock()
			r.PreviewTokenID = preview.PreviewTokenID
			r.HeldAt, r.HoldReason = time.Time{}, ""
			if r.retry {
				r.retry, r.RetriedAt, r.Reason = false, r.SubmittingAt, automaticRetrySending
			}
			// Recorded before the send: a process that ends before the outcome
			// is written leaves the order at the broker and its bounds here.
			r.Step = e.mandateCutStepBounds(prop)
			return []automaticSubmissionEvent{{At: r.SubmittingAt, Type: automaticEventSubmitting, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode}}
		})
		if stageErr != nil {
			return fmt.Errorf("persist automatic submission intent: %w", stageErr)
		}
		if got, ok := e.automatic.get(rec.Key, rec.Revision); !ok || got.State != rpc.TradeProposalAutomaticSubmitting {
			return errors.New("automatic submission was vetoed before the broker call")
		}
		staged = true
		return nil
	}})
	finish := e.clock()
	deferred, held, retry := false, false, false
	outcomeErr := e.automatic.update(ctx, func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
		r, ok := records[automaticRecordKey(rec.Key, rec.Revision)]
		if !ok || r.terminal() {
			return nil
		}
		r.HeldAt, r.HoldReason = time.Time{}, ""
		switch {
		case err == nil && res.Accepted:
			r.ResolvedAt = finish
			r.State = rpc.TradeProposalAutomaticSubmitted
			r.SubmittedAt = finish
			r.OrderRef = res.OrderRef
			r.Reason = automaticPlacedReason
			if current.retry {
				r.Reason = automaticRetryPlaced
			}
			return []automaticSubmissionEvent{{At: finish, Type: automaticEventSubmitted, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, OrderRef: r.OrderRef, Origin: rpc.OrderOriginDaemonPreAuthorised}}
		case err == nil && !staged && mandateHeldRefusal(res.Blockers):
			// The revalidated mandate row is held (its verdict cannot be
			// confirmed): nothing was sent, and the record keeps waiting on
			// its original window, as under the settling rule.
			held = true
			r.HeldAt, r.HoldReason = finish, automaticHoldMandateVerdict
			if !rec.HeldAt.IsZero() && rec.HoldReason == automaticHoldMandateVerdict {
				r.HeldAt = rec.HeldAt
			}
			return []automaticSubmissionEvent{{At: finish, Type: automaticEventHeld, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, SubmitAt: r.SubmitAt, Reason: r.HoldReason}}
		case current.retry && !staged && (automaticFrozenRefusal(res, err, placeErr) || automaticTransientRefusal(res, err, placeErr)):
			// Nothing was stored or sent, so the retry is not used and waits as
			// any refused attempt does.
			retry = true
			r.ResubmitAt = finish.Add(automaticDeferRetry)
			r.Reason = automaticRetryWaits + ": " + automaticOutcomeReason(res, err)
			return []automaticSubmissionEvent{{At: finish, Type: automaticEventRetryScheduled, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, SubmitAt: r.SubmitAt, ResubmitAt: r.ResubmitAt, Reason: r.Reason}}
		case current.retry:
			if staged {
				r.OrderRef = res.OrderRef
			}
			return []automaticSubmissionEvent{r.endRetry(finish, automaticOutcomeReason(res, err))}
		case !staged && automaticDisarmedRefusal(res.Blockers), automaticUnsentAuthorityRefusal(placeErr):
			// Authority changed between the cycle's read and the send. A
			// staged refusal must carry both the typed authority cause and
			// proof of no transmission; no old clock survives a new arming.
			r.ResolvedAt = finish
			r.State = rpc.TradeProposalAutomaticSuperseded
			r.Reason = automaticOutcomeReason(res, err)
			return []automaticSubmissionEvent{{At: finish, Type: automaticEventSuperseded, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, Reason: r.Reason}}
		case !staged && automaticBlockersSupersede(res.Blockers):
			r.ResolvedAt = finish
			r.State = rpc.TradeProposalAutomaticSuperseded
			r.Reason = automaticOutcomeReason(res, err)
			r.CarryClock = r.Episode != ""
			return []automaticSubmissionEvent{{At: finish, Type: automaticEventSuperseded, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, Reason: r.Reason}}
		case automaticFrozenRefusal(res, err, placeErr):
			// The freeze refused the write before any broker frame, so the
			// record stays alive for this revision: a spent preview token or
			// staged attempt is proven unsent and the next attempt mints its
			// own.
			deferred = true
			r.State = rpc.TradeProposalAutomaticDeferred
			if r.DeferredAt.IsZero() {
				r.DeferredAt = finish
			}
			r.ResubmitAt = finish.Add(automaticDeferRetry)
			r.PreviewTokenID = ""
			r.Reason = "trading.freeze refused the submission before anything was sent; it resubmits once the freeze is lifted while this proposal revision is current"
			return []automaticSubmissionEvent{{At: finish, Type: automaticEventDeferred, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, ResubmitAt: r.ResubmitAt, Reason: r.Reason}}
		case !staged && automaticTransientRefusal(res, err, placeErr):
			// e.submit returned before beforePlace persisted an intent, so
			// no broker place call was possible. Preserve this record and
			// the owner's elapsed veto window, while pacing fresh quote,
			// broker, policy and quantity revalidation on the next attempt.
			retry = true
			r.State = rpc.TradeProposalAutomaticPending
			r.ResolvedAt = time.Time{}
			r.ResubmitAt = finish.Add(automaticDeferRetry)
			r.Reason = automaticOutcomeReason(res, err)
			return []automaticSubmissionEvent{{At: finish, Type: automaticEventRetryScheduled, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, SubmitAt: r.SubmitAt, ResubmitAt: r.ResubmitAt, Reason: r.Reason}}
		default:
			r.ResolvedAt = finish
			r.State = rpc.TradeProposalAutomaticFailed
			r.FailureFinal = true
			r.Reason = automaticOutcomeReason(res, err)
			if staged && r.OrderRef == "" && res.OrderRef != "" {
				r.OrderRef = res.OrderRef
			}
			return []automaticSubmissionEvent{{At: finish, Type: automaticEventFailed, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, Reason: r.Reason}}
		}
	})
	if outcomeErr != nil {
		s.warnf("pre-authorised protection: record outcome for %s: %v", rec.Key, outcomeErr)
	}
	switch {
	case err == nil && res.Accepted:
		s.infof("pre-authorised protection: submitted %s bucket %s after %s", rec.Key, rec.Bucket, finish.Sub(now).Round(time.Millisecond))
	case deferred:
		s.infof("pre-authorised protection: %s bucket %s deferred by trading.freeze; resubmits once it is lifted", rec.Key, rec.Bucket)
	case held:
		s.infof("pre-authorised protection: %s bucket %s held until a fresh mandate verdict confirms its sizing", rec.Key, rec.Bucket)
	case retry:
		s.infof("pre-authorised protection: %s bucket %s waits for fresh evidence before retrying: %s", rec.Key, rec.Bucket, automaticOutcomeReason(res, err))
	default:
		s.warnf("pre-authorised protection: %s bucket %s not submitted: %s", rec.Key, rec.Bucket, automaticOutcomeReason(res, err))
	}
}

func automaticUnsentAuthorityRefusal(err error) bool {
	_, authority := errors.AsType[*automaticDisarmedError](err)
	return authority && ibkrlib.SendDispositionOf(err) == ibkrlib.SendDispositionDefinitelyUnsent
}

// automaticTransientRefusal only classifies pre-staging refusals. Every
// blocker must be a known temporary evidence/session condition; a hard or
// unknown blocker wins. Unclassified errors and all place-path outcomes stay
// terminal even when a caller suspects that nothing was transmitted.
func automaticTransientRefusal(res rpc.TradeProposalSubmitResult, err, placeErr error) bool {
	if res.Accepted || err != nil || placeErr != nil || len(res.Blockers) == 0 {
		return false
	}
	for _, blocker := range res.Blockers {
		code := blocker.Code
		if automaticTransientPreviewCode(code) || slices.Contains(readinessBrokerCodes, code) ||
			slices.Contains(readinessSessionCodes, code) || slices.Contains(readinessQuoteCodes, code) ||
			slices.Contains(readinessSpreadCodes, code) || slices.Contains(readinessHaltCodes, code) || slices.Contains(readinessDueCodes, code) {
			continue
		}
		switch code {
		case "proposal_refresh_failed", "order_journal_unavailable", "journal_authority_unavailable",
			proposalrow.OrderUnavailableCode, "protective_order_evidence_unavailable", indexFutureOutsideHoursCode:
			continue
		}
		return false
	}
	return true
}

// automaticFrozenRefusal reports whether an automatic submission was refused
// by trading.freeze alone and provably sent nothing: at the write gate ahead
// of the preview, where the freeze is the only blocker, or at place time by
// the typed freeze refusal. Place admission raises that before anything is
// staged; the operation's gate and the wire guard raise it after staging but
// before the first broker frame, and their send outcome must then say
// definitely unsent. Only such a refusal is deferred; every other refusal
// fails as before.
func automaticFrozenRefusal(res rpc.TradeProposalSubmitResult, err, placeErr error) bool {
	if res.Accepted {
		return false
	}
	if placeErr == nil {
		return err == nil && tradingBlockersFreezeOnly(res.Blockers)
	}
	if !errors.Is(placeErr, errTradingFrozen) {
		return false
	}
	if _, staged := errors.AsType[*ibkrlib.SendDispositionError](placeErr); staged {
		return ibkrlib.SendDispositionOf(placeErr) == ibkrlib.SendDispositionDefinitelyUnsent
	}
	return true
}

// automaticSubmitBlockers is the proposal-side half of the origin gate: the
// revalidated proposal must be the one the scheduler holds a grant for, and
// its bucket must be pre-authorised by the policy active now.
func (e *proposalEngine) automaticSubmitBlockers(prop rpc.TradeProposal) []rpc.TradingBlocker {
	if e == nil || e.server == nil {
		return []rpc.TradingBlocker{{Code: "daemon_origin_unauthorised", Message: "automatic submission requires the daemon scheduler"}}
	}
	// submitAutomatic holds brokerWriteMu here, the same lock used when
	// acknowledging a keep-list change, so a notice cannot outlive a lock.
	if blockers := e.budgetHoldingLockBlockers(context.Background(), prop); len(blockers) > 0 {
		return blockers
	}
	if blockers := e.automaticLockBlockers(context.Background(), prop); len(blockers) > 0 {
		return blockers
	}
	grant := e.server.brokerWrites.automaticGrant.Load()
	bucket := e.automaticBucket(prop)
	if grant == nil || grant.Key != prop.Key || grant.Revision != prop.Revision || grant.Bucket != bucket {
		return []rpc.TradingBlocker{{Code: "daemon_origin_unauthorised", Message: "automatic submission grant does not name this proposal key, revision and bucket", Action: "Submit through `canary proposals submit` from a human terminal instead."}}
	}
	if prop.Bucket == rpc.TradeProposalBucketCashSweep && (grant.Quantity <= 0 || prop.Quantity != grant.Quantity) {
		return []rpc.TradingBlocker{{Code: "stale_revision", Message: "cash sweep quantity changed after its automatic notice; refresh proposals for a new veto window"}}
	}
	if paused := e.server.configAutomationPausedBlocker(); paused != nil {
		return []rpc.TradingBlocker{*paused}
	}
	policy, ok, disarmed := e.automaticPolicyAuthority()
	if disarmed != nil {
		return []rpc.TradingBlocker{*disarmed}
	}
	if !ok || !policy.PreAuthorises(bucket) {
		return []rpc.TradingBlocker{{Code: "bucket_not_pre_authorised", Message: fmt.Sprintf("bucket %q is not pre-authorised by the active protection policy", nonEmptyString(bucket, prop.Bucket)), Action: "List the bucket under [authority].pre_authorised and bump policy_version, or submit by hand."}}
	}
	return nil
}

// automaticDisarmedRefusal reports a refusal by the standing authority.
func automaticDisarmedRefusal(blockers []rpc.TradingBlocker) bool {
	return slices.ContainsFunc(blockers, func(b rpc.TradingBlocker) bool { return b.Code == automaticDisarmedCode })
}

// automaticBlockersSupersede reports blockers that mean the proposal moved
// on rather than that the write was refused: the next cycle creates a fresh
// record for the new revision instead of recording a failure.
func automaticBlockersSupersede(blockers []rpc.TradingBlocker) bool {
	for _, b := range blockers {
		switch b.Code {
		case "stale_revision", "proposal_not_found":
			return true
		}
	}
	return false
}

func automaticOutcomeReason(res rpc.TradeProposalSubmitResult, err error) string {
	if err != nil {
		return err.Error()
	}
	if len(res.Blockers) > 0 {
		b := res.Blockers[0]
		if strings.TrimSpace(b.Message) == "" {
			return b.Code
		}
		return b.Code + ": " + b.Message
	}
	if strings.TrimSpace(res.Message) != "" {
		return res.Message
	}
	return "broker did not accept the order"
}

// recoverAutomaticAfterRestart resolves records a previous process left in
// submitting: the intent was persisted before the broker call, so the order
// journal decides what happened. A journaled send for the record's preview
// token means the order went out; a staged attempt without an outcome is
// uncertain and stays with the broker statements. Neither is retried. No
// attempt, or one the transport proves unsent, means nothing left: an order
// that reduces risk then waits for its one retry. An unreadable journal
// settles nothing.
func (e *proposalEngine) recoverAutomaticAfterRestart(ctx context.Context) {
	var stuck []automaticSubmissionRecord
	for _, rec := range e.automatic.list() {
		if e.leftSubmitting(rec) {
			stuck = append(stuck, rec)
		}
	}
	if len(stuck) == 0 {
		return
	}
	rows, err := e.orderJournalRows(ctx)
	if err != nil {
		e.server.warnf("pre-authorised protection: restart recovery cannot read the order journal: %v", err)
		return
	}
	now := e.clock()
	err = e.automatic.update(ctx, func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
		var out []automaticSubmissionEvent
		for _, stale := range stuck {
			r, ok := records[automaticRecordKey(stale.Key, stale.Revision)]
			if !ok || r.State != rpc.TradeProposalAutomaticSubmitting {
				continue
			}
			out = append(out, r.settleAfterRestart(rows, now))
		}
		return out
	})
	if err != nil && e.server != nil {
		e.server.warnf("pre-authorised protection: restart recovery: %v", err)
	}
}

// leftSubmitting reports a record a previous process left between its intent
// and its outcome.
func (e *proposalEngine) leftSubmitting(rec automaticSubmissionRecord) bool {
	return rec.State == rpc.TradeProposalAutomaticSubmitting && rec.SubmittingAt.Before(e.startedAt)
}

// orderJournalRows is the whole order journal; none without a journal.
func (e *proposalEngine) orderJournalRows(ctx context.Context) (orderbook.OrderJournalRows, error) {
	if e.server == nil || e.server.orders.orderJournal == nil {
		return nil, nil
	}
	history, err := e.server.orders.orderJournal.ReadHistory(ctx)
	return history.Rows, err
}

// settleAfterRestart moves a record a previous process left in submitting to
// its outcome, or to its one retry.
func (r *automaticSubmissionRecord) settleAfterRestart(rows orderbook.OrderJournalRows, now time.Time) automaticSubmissionEvent {
	state, orderRef, reason := automaticRestartOutcome(orderbook.JournalEventsOf(rows), r.PreviewTokenID)
	eventType := automaticEventFailed
	_, unsent := orderbook.UnsentTryOf(rows, r.PreviewTokenID)
	switch {
	case state == rpc.TradeProposalAutomaticSubmitted:
		eventType = automaticEventSubmitted
		r.SubmittedAt = now
	case !unsent:
		reason += ": " + automaticRetryNoProof
	case !r.VetoedAt.IsZero():
		state, eventType, reason = rpc.TradeProposalAutomaticVetoed, automaticEventVetoed, automaticRetryUnsent+"; "+r.Reason
	case !r.RetriedAt.IsZero():
		return r.endRetry(now, "the one further attempt was not sent either")
	case !automaticReducesRisk(*r):
		reason += ": only an order that reduces risk is sent once more"
	case !sameExecutionsDay(r.SubmittingAt, now):
		reason += ": " + automaticRetryDayEnded
	default:
		r.State, r.Reason, r.retry = rpc.TradeProposalAutomaticPending, automaticRetryWaits, true
		return automaticSubmissionEvent{At: now, Type: automaticEventRetryScheduled, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, SubmitAt: r.SubmitAt, Reason: r.Reason}
	}
	r.State, r.Reason, r.ResolvedAt = state, reason, now
	r.FailureFinal = state == rpc.TradeProposalAutomaticFailed
	if orderRef != "" {
		r.OrderRef = orderRef
	}
	return automaticSubmissionEvent{At: now, Type: eventType, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, OrderRef: r.OrderRef, Reason: reason}
}

// automaticRestartOutcome classifies a submitting record from the journal
// events that carry its preview token.
func automaticRestartOutcome(events []orderbook.OrderJournalEvent, tokenID string) (state, orderRef, reason string) {
	outcome, orderRef := orderbook.OrderJournalSendOutcome(events, tokenID)
	switch outcome {
	case orderbook.OrderSendReached:
		return rpc.TradeProposalAutomaticSubmitted, orderRef, "order reached the broker before the daemon restarted; confirmed from the order journal"
	case orderbook.OrderSendFailedUnsent:
		return rpc.TradeProposalAutomaticFailed, orderRef, "broker send failed before the daemon restarted; not retried"
	case orderbook.OrderSendUnclear:
		return rpc.TradeProposalAutomaticFailed, orderRef, "broker send outcome unknown across the restart; confirm against the order journal and broker statements, not retried"
	default:
		return rpc.TradeProposalAutomaticFailed, "", "daemon restarted before the broker send; not retried"
	}
}

// Veto marks the pending automatic submission for a key vetoed. Only a human
// origin may veto; the hold lasts until the proposal's revision changes.
func (e *proposalEngine) Veto(ctx context.Context, p rpc.TradeProposalVetoParams) (rpc.TradeProposalVetoResult, error) {
	now := e.clock()
	key, revision := strings.TrimSpace(p.Key), strings.TrimSpace(p.Revision)
	if !originIsHuman(p.Origin) {
		return rpc.TradeProposalVetoResult{}, errBadRequest("proposal veto is human-only: agent, missing and unknown origins are refused; run `canary proposals veto` from an interactive terminal or use the paired app")
	}
	if key == "" {
		return rpc.TradeProposalVetoResult{}, errBadRequest("proposal key is required")
	}
	noticeID := strings.TrimSpace(p.NoticeID)
	conditional := p.NoticeID != "" || !p.VetoUntil.IsZero()
	if conditional && (noticeID == "" || p.VetoUntil.IsZero()) {
		return rpc.TradeProposalVetoResult{}, errBadRequest("notice_id and veto_until must be supplied together")
	}
	if !e.automatic.attached() {
		return rpc.TradeProposalVetoResult{Accepted: false, Key: key, Revision: revision, Message: "automatic submission records are unavailable", AsOf: now}, nil
	}
	scope := e.currentScope()
	if !brokerScopeConcrete(scope) {
		return rpc.TradeProposalVetoResult{Accepted: false, Key: key, Revision: revision, Message: "proposal veto requires a concrete account and paper/live mode", AsOf: now}, nil
	}
	snap := e.Snapshot(false)
	var served *rpc.TradeProposal
	for i := range snap.Proposals {
		if snap.Proposals[i].Key == key {
			served = &snap.Proposals[i]
			break
		}
	}
	policy, policyOK := e.automaticPolicy()
	var result rpc.TradeProposalVetoResult
	err := e.automatic.update(ctx, func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
		now = e.clock()
		// Find the record: the exact revision when given, otherwise the
		// live one for the key (pending, deferred or submitting first, then
		// the served revision).
		var rec *automaticSubmissionRecord
		if revision != "" {
			rec = records[automaticRecordKey(key, revision)]
		} else {
			for _, candidate := range records {
				if candidate.Key != key {
					continue
				}
				if candidate.waiting() || candidate.State == rpc.TradeProposalAutomaticSubmitting {
					rec = candidate
					break
				}
			}
			if rec == nil && served != nil {
				rec = records[automaticRecordKey(key, served.Revision)]
			}
		}
		if conditional {
			// A key/revision may have received a new veto window while the
			// notification's request was in flight. Compare the stored window
			// and the daemon's current clock under the same lock as the veto.
			if rec == nil || automaticRecordWindowID(*rec) != noticeID ||
				p.VetoUntil.After(rec.SubmitAt) ||
				(rec.State != rpc.TradeProposalAutomaticVetoed && !now.Before(p.VetoUntil)) {
				result = rpc.TradeProposalVetoResult{Accepted: false, Key: key, Revision: revision,
					Message: "this notification no longer identifies a current veto window; review the pending orders before vetoing", AsOf: now}
				return nil
			}
			// An exact retry of an already-persisted veto is safe after its
			// deadline: the state case below acknowledges it without a write.
		}
		if rec == nil {
			if served == nil || (revision != "" && served.Revision != revision) {
				result = rpc.TradeProposalVetoResult{Accepted: false, Key: key, Revision: revision, Message: "no automatic submission is pending for this proposal key at this revision", AsOf: now}
				return nil
			}
			bucket := e.automaticBucket(*served)
			if !policyOK || !policy.PreAuthorises(bucket) {
				result = rpc.TradeProposalVetoResult{Accepted: false, Key: key, Revision: served.Revision, Message: "this proposal's bucket is not pre-authorised; nothing submits itself, so there is nothing to veto", AsOf: now}
				return nil
			}
			// No record yet (the row may still be blocked): hold the key at
			// this revision so it never gets a window later.
			rec = &automaticSubmissionRecord{
				Version: automaticDocumentVersion, Key: key, Revision: served.Revision, Bucket: bucket, EngineBucket: served.Bucket,
				Symbol: served.Symbol, SecType: served.SecType, Action: served.Action, Quantity: served.Quantity,
				Broker: snap.Broker, AccountID: snap.AccountID, AccountMode: snap.AccountMode, State: rpc.TradeProposalAutomaticPending,
				VetoWindow: policy.Authority.VetoDuration().String(), CreatedAt: now, SubmitAt: now,
			}
			if served.Mandate != nil {
				rec.Episode = served.Mandate.Episode
			}
			records[automaticRecordKey(rec.Key, rec.Revision)] = rec
		}
		switch rec.State {
		case rpc.TradeProposalAutomaticVetoed:
			result = rpc.TradeProposalVetoResult{Accepted: true, Key: key, Revision: rec.Revision, State: rec.State, Message: "already vetoed; the hold lasts until the proposal revision changes", Automatic: rec.view(true, now), AsOf: now}
			return nil
		case rpc.TradeProposalAutomaticSubmitting:
			if e.leftSubmitting(*rec) {
				// The restart has not settled this send yet. The order may be at
				// the broker already; the veto keeps it from being sent again.
				rec.VetoedAt, rec.Origin = now, p.Origin
				rec.Reason = nonEmptyString(strings.TrimSpace(p.Reason), "vetoed by the owner")
				result = rpc.TradeProposalVetoResult{Accepted: true, Key: key, Revision: rec.Revision, State: rec.State, Message: "Canary will not send this order again; whether it left before the daemon restarted is still being checked, so look for it among the open orders", Automatic: rec.view(true, now), AsOf: now}
				return []automaticSubmissionEvent{{At: now, Type: automaticEventVetoed, Key: rec.Key, Revision: rec.Revision, Bucket: rec.Bucket, State: rec.State, AccountID: rec.AccountID, AccountMode: rec.AccountMode, Origin: p.Origin, Reason: rec.Reason}}
			}
			result = rpc.TradeProposalVetoResult{Accepted: false, Key: key, Revision: rec.Revision, State: rec.State, Message: "the order is already being placed; cancel it through the orders surface once it is journaled", Automatic: rec.view(true, now), AsOf: now}
			return nil
		case rpc.TradeProposalAutomaticPending, rpc.TradeProposalAutomaticDeferred:
		default:
			result = rpc.TradeProposalVetoResult{Accepted: false, Key: key, Revision: rec.Revision, State: rec.State, Message: "this automatic submission is already " + rec.State + " and cannot be vetoed", Automatic: rec.view(true, now), AsOf: now}
			return nil
		}
		rec.State = rpc.TradeProposalAutomaticVetoed
		rec.VetoedAt = now
		rec.ResolvedAt = now
		rec.Origin = p.Origin
		rec.Reason = nonEmptyString(strings.TrimSpace(p.Reason), "vetoed by the owner")
		result = rpc.TradeProposalVetoResult{Accepted: true, Key: key, Revision: rec.Revision, State: rec.State, Message: "automatic submission vetoed; the hold lasts until the proposal revision changes", Automatic: rec.view(true, now), AsOf: now}
		return []automaticSubmissionEvent{{At: now, Type: automaticEventVetoed, Key: rec.Key, Revision: rec.Revision, Bucket: rec.Bucket, State: rec.State, AccountID: rec.AccountID, AccountMode: rec.AccountMode, Origin: p.Origin, Reason: rec.Reason}}
	})
	if err != nil {
		return rpc.TradeProposalVetoResult{Accepted: false, Key: key, Revision: revision, Message: "veto was not persisted: " + err.Error(), AsOf: now}, nil
	}
	return result, nil
}

// decorateAutomatic attaches the pre-authorisation fact and any automatic
// record to each served proposal. Records are keyed by key and revision, so
// a row shows only the record for the revision it carries.
func (e *proposalEngine) decorateAutomatic(snap *rpc.TradeProposalSnapshot) {
	if e == nil || snap == nil {
		return
	}
	policy, policyOK := e.automaticPolicy()
	now := e.clock()
	for i := range snap.Proposals {
		prop := &snap.Proposals[i]
		bucket := e.automaticBucket(*prop)
		pre := policyOK && policy.PreAuthorises(bucket)
		if rec, ok := e.automatic.served(*prop); ok {
			prop.Automatic = rec.view(pre, now)
			continue
		}
		if bucket == "" && !pre {
			continue
		}
		prop.Automatic = &rpc.TradeProposalAutomatic{PreAuthorised: pre, Bucket: bucket}
		if pre {
			prop.Automatic.VetoWindow = policy.Authority.VetoDuration().String()
		}
	}
}

// automaticPendingCount reports pending records in the given scope for the
// status surface.
func (e *proposalEngine) automaticPendingCount(scope stateio.BrokerScope) int {
	return e.automaticCount(scope, automaticSubmissionRecord.pending)
}

// automaticDeferredCount reports freeze-deferred records in the given scope
// for the status surface.
func (e *proposalEngine) automaticDeferredCount(scope stateio.BrokerScope) int {
	return e.automaticCount(scope, automaticSubmissionRecord.deferred)
}

func (e *proposalEngine) automaticCount(scope stateio.BrokerScope, match func(automaticSubmissionRecord) bool) int {
	if e == nil || !e.automatic.attached() {
		return 0
	}
	n := 0
	for _, rec := range e.automatic.list() {
		if match(rec) && sameBrokerScope(stateio.RecordScope(rec.Broker, rec.AccountID, rec.AccountMode), scope) {
			n++
		}
	}
	return n
}

func (s *Server) handleTradeProposalsVeto(ctx context.Context, req *rpc.Request) (*rpc.TradeProposalVetoResult, error) {
	var p rpc.TradeProposalVetoParams
	if err := decodeFor(api.TradeProposalsVeto, req.Params, &p); err != nil {
		return nil, err
	}
	if req.Method == rpc.MethodTradeProposalsVetoWindow && (strings.TrimSpace(p.NoticeID) == "" || p.VetoUntil.IsZero()) {
		return nil, errBadRequest("notification veto requires notice_id and veto_until")
	}
	if s.engines.tradeProposals == nil {
		return &rpc.TradeProposalVetoResult{Accepted: false, Key: p.Key, Revision: p.Revision, Message: "proposal engine is unavailable", AsOf: s.orderNow()}, nil
	}
	res, err := s.engines.tradeProposals.Veto(ctx, p)
	if err != nil {
		return nil, err
	}
	return &res, nil
}
