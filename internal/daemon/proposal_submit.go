// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func (e *proposalEngine) Preview(ctx context.Context, p rpc.TradeProposalPreviewParams) (rpc.TradeProposalPreviewResult, error) {
	started := time.Now()
	out, err := e.preview(ctx, p, nil, nil)
	d := proposalDecision{event: "preview", prop: out.Proposal, key: p.Key, rev: p.Revision, accepted: out.Accepted, accept: decisionPreviewed,
		blockers: out.Blockers, err: err, readiness: out.Readiness, tokenID: out.PreviewTokenID, mode: e.decisionMode(out.Preview), started: started}
	if out.Preview != nil {
		d.orderRef = out.Preview.Draft.OrderRef
	}
	e.recordDecision(d)
	return out, err
}

// preview classifies every refusal it returns: Readiness is set whenever the
// result is not accepted. gate, when set, refuses the resolved row before any
// broker call.
func (e *proposalEngine) preview(ctx context.Context, p rpc.TradeProposalPreviewParams, gate func(rpc.TradeProposal) []rpc.TradingBlocker, retain func(rpc.TradeProposal, *rpc.OrderPreviewResult) error) (out rpc.TradeProposalPreviewResult, err error) {
	defer func() {
		if !out.Accepted {
			out.Readiness = e.refusalReadiness(out.Proposal, out.Blockers, err)
		}
	}()
	prop, blockers, err := e.previewProposal(ctx, p)
	now := e.clock()
	// A sweep row a unit check blocked is previewed anyway: only a clean
	// preview clears it.
	blockers = withoutBillUnitLatch(blockers)
	if len(blockers) > 0 || err != nil {
		e.appendBlocked(prop, p.Key, p.Revision, blockers, err)
		return rpc.TradeProposalPreviewResult{Proposal: prop, Blockers: blockers, AsOf: now}, err
	}
	// A shadow row is observation, never an order: refuse before any broker
	// preview, whatever blockers the row itself carried.
	if blockers := shadowProposalBlockers(prop); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalPreviewResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	// A held mandate row waits for a fresh verdict; nobody previews it.
	if blockers := mandateHeldBlockers(prop); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalPreviewResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	if gate != nil {
		if blockers := gate(prop); len(blockers) > 0 {
			e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
			return rpc.TradeProposalPreviewResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
		}
	}
	if blockers := unitProposalOrderBlockers(prop); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalPreviewResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	params := proposalOrderPreviewParams(prop, selectedProposalQty(prop, p.Quantity), p.TimeoutMs)
	// Review the proposed whole order once. Fees may refuse an unsafe cash
	// envelope, but never silently change the quantity under review.
	preview, err := e.server.previewOrder(ctx, params)
	if err != nil {
		blockers := previewFailureBlockers(err)
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, err)
		return rpc.TradeProposalPreviewResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	e.appendEvent(proposalEventForProposal("previewed", prop, now, preview.PreviewTokenID, preview.Draft.OrderRef, "proposal previewed"))
	e.noteBillUnitCheck(prop, preview)
	e.noteSweepFee(ctx, prop, preview, now)
	if blockers := append(proposalPreviewSafetyBlockers(prop, preview), coreDueBlockers(prop, now)...); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalPreviewResult{Proposal: prop, PreviewTokenID: preview.PreviewTokenID, PreviewTokenExpiresAt: preview.PreviewTokenExpiresAt, Preview: sanitizeProposalPreviewForProposal(preview, prop), Blockers: blockers, AsOf: now}, nil
	}
	if blockers := e.duplicateProtectiveBlockers(ctx, prop); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalPreviewResult{Proposal: prop, PreviewTokenID: preview.PreviewTokenID, PreviewTokenExpiresAt: preview.PreviewTokenExpiresAt, Preview: sanitizeProposalPreviewForProposal(preview, prop), Blockers: blockers, AsOf: now}, nil
	}
	if blockers := e.queuedIntentGateBlockers(prop, nil); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalPreviewResult{Proposal: prop, PreviewTokenID: preview.PreviewTokenID, PreviewTokenExpiresAt: preview.PreviewTokenExpiresAt, Preview: sanitizeProposalPreviewForProposal(preview, prop), Blockers: blockers, AsOf: now}, nil
	}
	if !preview.SubmitEligible {
		blockers := previewNotSubmitEligibleBlockers(preview)
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalPreviewResult{Proposal: prop, PreviewTokenID: preview.PreviewTokenID, PreviewTokenExpiresAt: preview.PreviewTokenExpiresAt, SubmitEligible: false, Preview: sanitizeProposalPreviewForProposal(preview, prop), Blockers: blockers, AsOf: now}, nil
	}
	if blockers := e.revalidateOptionExitEconomics(ctx, prop, preview); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalPreviewResult{Proposal: prop, Blockers: blockers, AsOf: e.clock()}, nil
	}
	if e.server != nil && e.server.orders.orderTokens != nil && preview.PreviewToken != "" {
		if payload, verifyErr := e.server.orders.orderTokens.verify(preview.PreviewToken); verifyErr == nil {
			if _, gen := e.server.effectiveTradingControlSnapshot(); gen != payload.TradingControlGeneration {
				blockers := []rpc.TradingBlocker{{Code: tradingControlsChangedBlockerCode, Message: "trading controls changed during preview; refresh and retry"}}
				e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
				return rpc.TradeProposalPreviewResult{Proposal: prop, Blockers: blockers, AsOf: e.clock()}, nil
			}
		}
	}
	if retain != nil {
		if err := retain(prop, preview); err != nil {
			return rpc.TradeProposalPreviewResult{Proposal: prop, Preview: sanitizeProposalPreviewForProposal(preview, prop), Blockers: []rpc.TradingBlocker{{Code: "preparation_not_persisted", Message: "The exact preview could not be retained; nothing can be submitted from this preparation."}}, AsOf: e.clock()}, err
		}
	}
	return rpc.TradeProposalPreviewResult{Accepted: true, Proposal: prop, PreviewTokenID: preview.PreviewTokenID, PreviewTokenExpiresAt: preview.PreviewTokenExpiresAt, SubmitEligible: preview.SubmitEligible, Preview: sanitizeProposalPreviewForProposal(preview, prop), AsOf: now}, nil
}

func (e *proposalEngine) previewProposal(ctx context.Context, p rpc.TradeProposalPreviewParams) (rpc.TradeProposal, []rpc.TradingBlocker, error) {
	if p.FastPath {
		if prop, blockers, ok := e.fastPathPreviewProposal(p.Key, p.Revision); ok {
			return prop, blockers, nil
		}
	}
	return e.resolveForPreparation(ctx, p.Key, p.Revision)
}

func (e *proposalEngine) submitProposal(ctx context.Context, p rpc.TradeProposalSubmitParams, fastPathEnabled bool) (rpc.TradeProposal, []rpc.TradingBlocker, error) {
	if p.FastPath && fastPathEnabled {
		if prop, blockers, ok := e.fastPathSubmitProposal(p.Key, p.Revision); ok {
			return prop, blockers, nil
		}
	}
	return e.resolveProposal(ctx, p.Key, p.Revision)
}

// resolveProposal is the one seam behind preview and submit: the injected
// resolver (budget tests) or the injected revalidation (pre-authorisation
// tests) when set, otherwise the live account and position revalidation.
func (e *proposalEngine) resolveProposal(ctx context.Context, key, revision string) (rpc.TradeProposal, []rpc.TradingBlocker, error) {
	return e.resolveRow(ctx, key, revision, false)
}

// resolveForPreparation is resolveProposal for a step that sends nothing: a
// preview, a preparation, a queue preparation. Its rebuild may keep the last
// rebuild's cash rows (carriedCashRows); a submit never does.
func (e *proposalEngine) resolveForPreparation(ctx context.Context, key, revision string) (rpc.TradeProposal, []rpc.TradingBlocker, error) {
	return e.resolveRow(ctx, key, revision, true)
}

func (e *proposalEngine) resolveRow(ctx context.Context, key, revision string, forPreparation bool) (rpc.TradeProposal, []rpc.TradingBlocker, error) {
	if e != nil && e.resolve != nil {
		return e.resolve(ctx, key, revision)
	}
	if e != nil && e.revalidateForTest != nil {
		return e.revalidateForTest(ctx, key, revision)
	}
	return e.revalidatedProposal(ctx, key, revision, forPreparation)
}

func (e *proposalEngine) fastPathPreviewProposal(key, revision string) (rpc.TradeProposal, []rpc.TradingBlocker, bool) {
	return e.fastPathCachedProposal(key, revision)
}

func (e *proposalEngine) fastPathSubmitProposal(key, revision string) (rpc.TradeProposal, []rpc.TradingBlocker, bool) {
	return e.fastPathCachedProposal(key, revision)
}

func (e *proposalEngine) fastPathCachedProposal(key, revision string) (rpc.TradeProposal, []rpc.TradingBlocker, bool) {
	key, revision = strings.TrimSpace(key), strings.TrimSpace(revision)
	if key == "" || revision == "" {
		return rpc.TradeProposal{}, []rpc.TradingBlocker{{Code: "bad_request", Message: "proposal key and revision are required"}}, true
	}
	e.mu.Lock()
	snap := cloneProposalSnapshot(e.snapshot)
	e.mu.Unlock()
	if snap.Kind == "" || snap.Revision == "" {
		return rpc.TradeProposal{}, nil, false
	}
	// The fast path serves the cached snapshot; cap its age so a daemon
	// restart (LoadedFromState) or a stalled refresh can never preview
	// against arbitrarily old trail numbers. Falling out of the fast path
	// lands on full revalidation, which is the safe slow path.
	if snap.LoadedFromState || e.clock().Sub(snap.AsOf) > e.snapshotMaxAge() {
		return rpc.TradeProposal{}, nil, false
	}
	// The fast path may only act on a cached snapshot generated under the
	// currently-connected account/mode session. Mismatch or an unscoped
	// session fails closed; proposal-free shells carry session-independent
	// blockers and are handled below.
	if len(snap.Proposals) > 0 {
		if blockers := proposalScopeBlockers(snap.Broker, snap.AccountID, snap.AccountMode, e.currentScope()); len(blockers) > 0 {
			return rpc.TradeProposal{}, blockers, true
		}
	}
	if len(snap.Blockers) > 0 && len(snap.Proposals) == 0 {
		return rpc.TradeProposal{}, snap.Blockers, true
	}
	if len(snap.AutoTrade.Blockers) > 0 {
		return rpc.TradeProposal{}, snap.AutoTrade.Blockers, true
	}
	prop, ok := servedProposal(snap, key)
	if !ok {
		return rpc.TradeProposal{}, []rpc.TradingBlocker{{Code: "proposal_not_found", Message: "proposal key is not present in the current snapshot"}}, true
	}
	// Directional-option exits depend on a current executable bid versus
	// cost and must always re-evaluate the arm/loss/locked-gain invariants.
	// The cached fast path remains stock/ETF protective-stop only; every
	// other row, current or not, takes the revalidating path.
	if prop.Bucket != rpc.TradeProposalBucketTrailingStop || prop.OptionExit != nil {
		return rpc.TradeProposal{}, nil, false
	}
	if prop.Revision != revision {
		return rpc.TradeProposal{}, []rpc.TradingBlocker{{Code: "stale_revision", Message: "proposal revision is stale; refresh proposals before preview or submit"}}, true
	}
	if len(snap.Blockers) > 0 {
		return prop, mergeTradingBlockers(snap.Blockers, prop.Blockers), true
	}
	return prop, prop.Blockers, true
}

func (e *proposalEngine) Submit(ctx context.Context, p rpc.TradeProposalSubmitParams) (rpc.TradeProposalSubmitResult, error) {
	if p.PreparedRef != "" {
		return e.submitPrepared(ctx, p)
	}
	return e.submit(ctx, p, proposalSubmitOptions{})
}

func (e *proposalEngine) submit(ctx context.Context, p rpc.TradeProposalSubmitParams, opts proposalSubmitOptions) (out rpc.TradeProposalSubmitResult, err error) {
	started := time.Now()
	defer func() {
		event := "submit"
		switch {
		case opts.automatic:
			event = "submit_automatic"
		case opts.queued != nil:
			event = "submit_queued"
		}
		e.finishSubmit(event, p, &out, err, started)
	}()
	now := e.clock()
	cfg := e.server.cfg.AutoTrade.WithDefaults()
	var prop rpc.TradeProposal
	var blockers []rpc.TradingBlocker
	if opts.resolved != nil {
		prop = *opts.resolved
	} else {
		prop, blockers, err = e.submitProposal(ctx, p, cfg.FastPathEnabledResolved())
	}
	if len(blockers) > 0 || err != nil {
		e.appendBlocked(prop, p.Key, p.Revision, blockers, err)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, err
	}
	if blockers := shadowProposalBlockers(prop); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	// A held mandate row is sent by nobody until a fresh verdict confirms
	// its sizing; the scheduler holds its record instead (submitDueAutomatic).
	if blockers := mandateHeldBlockers(prop); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	if blockers := unitProposalOrderBlockers(prop); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	// A conversion that is part of a bundle is only ever sent with it.
	if blockers := currencyLevelingSingleApprovalBlockers(prop); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	if opts.automatic {
		// The daemon's own submission always revalidates; it never uses the
		// cached fast path, and the fast-path toggle (a one-confirm UX
		// setting for humans) does not govern it. The bucket must still be
		// pre-authorised by the policy active at this moment.
		if blockers := e.automaticSubmitBlockers(prop); len(blockers) > 0 {
			e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
			return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
		}
	} else if opts.queued != nil {
		// A queued send carries the owner's signature for this record; it
		// needs the executor's grant and proposal submit still enabled.
		if blockers := e.queuedSubmitBlockers(prop, opts.queued); len(blockers) > 0 {
			e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
			return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
		}
	} else if opts.desk != nil {
		// Desk's controller under the standing mandate: always revalidated,
		// never the cached fast path; the grant must name this row and
		// Canary's own class of it, and the wire guard re-reads the mandate.
		if blockers := e.deskSubmitBlockers(prop, opts.desk, opts.deskEpisode); len(blockers) > 0 {
			e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
			return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
		}
	} else if !cfg.FastPathEnabledResolved() || !p.FastPath {
		blockers := []rpc.TradingBlocker{{Code: "fast_path_disabled", Message: "proposal submit requires fast_path=true and [auto_trade].fast_path_enabled=true"}}
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	if blockers := e.server.proposalSubmitWriteBlockers(p.Origin); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	params := proposalOrderPreviewParams(prop, selectedProposalQty(prop, p.Quantity), p.TimeoutMs)
	patient := params
	given := false
	if opts.bounded != nil {
		params.Strategy, params.Bounded = rpc.OrderStrategyBoundedLimit, opts.bounded
	} else if opts.automatic {
		if bound := e.mandateReductionGive(prop); bound != nil {
			params.Strategy, params.Bounded, given = rpc.OrderStrategyBoundedLimit, bound, true
		}
	}
	preview, err := e.server.previewOrder(ctx, params)
	if err != nil && given && mandateGiveRefused(err) {
		// Beyond the line's spread cap, an option cut whose give is small
		// against the loss it removes goes at the bid ([mandate.reduction]
		// cheap_leg_give_pct_of_loss); otherwise, or past its worst price,
		// the cut gives nothing and goes at the mid, as before the give.
		if cheap, why := e.mandateCheapLeg(ctx, prop, params, err); cheap != nil {
			e.appendEvent(proposalEventForProposal("priced_at_bid", prop, now, "", "", "mandate reduction priced at the bid: "+why))
			preview, err = cheap, nil
		} else {
			e.appendEvent(proposalEventForProposal("priced_at_mid", prop, now, "", "", "mandate reduction priced at the mid: "+nonEmptyString(why, err.Error())))
			preview, err = e.server.previewOrder(ctx, patient)
		}
	}
	if err != nil {
		blockers := previewFailureBlockers(err)
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, err)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: now}, nil
	}
	e.appendEvent(proposalEventForProposal("previewed", prop, now, preview.PreviewTokenID, preview.Draft.OrderRef, "proposal fast-path previewed"))
	e.noteBillUnitCheck(prop, preview)
	e.noteSweepFee(ctx, prop, preview, now)
	if blockers := append(proposalPreviewSafetyBlockers(prop, preview), coreDueBlockers(prop, now)...); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Preview: sanitizeProposalPreviewForProposal(preview, prop), PreviewTokenID: preview.PreviewTokenID, Blockers: blockers, AsOf: now}, nil
	}
	if blockers := e.duplicateProtectiveBlockers(ctx, prop); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Preview: sanitizeProposalPreviewForProposal(preview, prop), PreviewTokenID: preview.PreviewTokenID, Blockers: blockers, AsOf: now}, nil
	}
	// A live queued authorisation for this contract and side admits only the
	// executor's own send of it; a manual, prepared or pre-authorised submit
	// of the same row waits (the row's own key included).
	if blockers := e.queuedIntentGateBlockers(prop, opts.queued); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Preview: sanitizeProposalPreviewForProposal(preview, prop), PreviewTokenID: preview.PreviewTokenID, Blockers: blockers, AsOf: now}, nil
	}
	if !preview.SubmitEligible {
		blockers := previewNotSubmitEligibleBlockers(preview)
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Preview: sanitizeProposalPreviewForProposal(preview, prop), PreviewTokenID: preview.PreviewTokenID, Blockers: blockers, AsOf: now}, nil
	}
	if blockers := e.revalidateOptionExitEconomics(ctx, prop, preview); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: e.clock()}, nil
	}
	if blockers := cashSweepCurrentEvidenceBlockers(prop, e.clock()); len(blockers) > 0 {
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, nil)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Blockers: blockers, AsOf: e.clock()}, nil
	}
	if opts.beforePlace != nil {
		if err := opts.beforePlace(preview); err != nil {
			blockers := []rpc.TradingBlocker{{Code: "submit_intent_not_persisted", Message: err.Error()}}
			e.appendBlocked(prop, prop.Key, prop.Revision, blockers, err)
			return rpc.TradeProposalSubmitResult{Proposal: prop, Preview: sanitizeProposalPreviewForProposal(preview, prop), PreviewTokenID: preview.PreviewTokenID, Blockers: blockers, AsOf: now}, nil
		}
	}
	place, err := e.server.proposalPlaceOrder(ctx, rpc.OrderPlaceParams{PreviewToken: preview.PreviewToken, TimeoutMs: p.TimeoutMs, Origin: p.Origin})
	if err != nil {
		if opts.placeRefused != nil {
			opts.placeRefused(err)
		}
		blockers := []rpc.TradingBlocker{{Code: "submit_failed", Message: err.Error()}}
		e.appendBlocked(prop, prop.Key, prop.Revision, blockers, err)
		return rpc.TradeProposalSubmitResult{Proposal: prop, Preview: sanitizeProposalPreviewForProposal(preview, prop), PreviewTokenID: preview.PreviewTokenID, Blockers: blockers, AsOf: now}, nil
	}
	e.appendEvent(proposalEventForProposal("submitted", prop, now, preview.PreviewTokenID, place.OrderRef, "proposal submitted through preview-backed fast path"))
	if e.server.engines.proposalOutcomes != nil {
		if err := e.server.engines.proposalOutcomes.AppendMark(proposalOutcomeSubmitted(prop, preview, place, now)); err != nil {
			e.server.warnf("trade proposal outcomes: append submitted mark: %v", err)
		}
	}
	return rpc.TradeProposalSubmitResult{Accepted: place.Accepted, Proposal: prop, Preview: sanitizeProposalPreviewForProposal(preview, prop), Place: place, PreviewTokenID: preview.PreviewTokenID, OrderRef: place.OrderRef, Message: place.Message, AsOf: e.clock()}, nil
}

// resolveRowMinTick returns the broker-reported minimum increment for a held
// position's contract, fetched once per conID and cached for the daemon
// lifetime. Generation and preview must round trail prices on the same grid:
// the proposal-vs-preview drift gate compares them exactly — so the fetch
// uses the same contract shape proposals carry into previews, with
// row.SecType mapped to its wire code. Passing the row's enum form
// ("STOCK") verbatim made TWS reject the contract-details request with
// error 321 on every refresh: the failure is never cached, so each held
// stock row re-burned a request plus the full fetch timeout per cadence
// (five names at a 15-minute proposal cadence).
func (e *proposalEngine) resolveRowMinTick(row rpc.PositionView) float64 {
	if e == nil || e.server == nil {
		return 0
	}
	contract := proposalContractFromPosition(row, positionWireSecType(row.SecType))
	return e.server.resolveContractMinTick(context.Background(), contract, previewMinTickTimeout)
}

// closeReduceQuantity sizes a close/reduce order for a possibly fractional
// position: floor the magnitude (protect 10 of 10.5 shares) instead of
// ceiling it, which would classify as a flip and be blocked with errors that
// never mention fractions. The remainder is surfaced in proposal details.
func closeReduceQuantity(position float64) (int, float64) {
	abs := math.Abs(position)
	qty := int(math.Floor(abs + 1e-9))
	remainder := abs - float64(qty)
	if remainder < 1e-9 {
		remainder = 0
	}
	return qty, remainder
}

// duplicateProtectiveBlockers prevents two broker-working exits from
// competing for the same position. Stock/ETF trails retain their stop-like
// duplicate rule and also wait for a working sale Canary proposed; an option
// loss exit or profit trail conflicts with any open same-side exact-contract
// close order; a theta, issuer-trim or budget row conflicts with any
// same-side order working for its exact contract (reductionOrderBlockers).
func (e *proposalEngine) duplicateProtectiveBlockers(ctx context.Context, p rpc.TradeProposal, currentPositions ...*rpc.PositionsResult) []rpc.TradingBlocker {
	if e == nil || e.server == nil {
		return nil
	}
	if p.Bucket == rpc.TradeProposalBucketCurrencyLeveling {
		if ctx == nil {
			ctx = context.Background()
		}
		if blockers := e.liveIntentBlockers(p); len(blockers) > 0 {
			return blockers
		}
		return e.currencyLevelingOrderBlockers(ctx, p, len(currentPositions) == 0)
	}
	optionExit := proposalIsOptionExit(p)
	// A sweep row nets like a reduction: an order already working (or sent
	// and not yet acknowledged) for its exact bill and side holds it, so a
	// buy or a redemption is never sent twice.
	reduction := proposalIsReduction(p) || p.Bucket == rpc.TradeProposalBucketCashSweep
	if !optionExit && !reduction && (p.Bucket != "" && p.Bucket != rpc.TradeProposalBucketTrailingStop || !isTrailOrderType(p.OrderType)) {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if blockers := e.liveIntentBlockers(p); len(blockers) > 0 {
		return blockers
	}
	if optionExit {
		return e.optionExitBrokerOrderBlockers(ctx, p, len(currentPositions) == 0)
	}
	if reduction {
		return e.reductionOrderBlockers(ctx, p, len(currentPositions) == 0)
	}
	var views []rpc.OrderView
	var err error
	if len(currentPositions) > 0 && currentPositions[0] != nil {
		views, err = e.server.loadOrderViewList()
	} else {
		views, _, err = e.server.loadOrderViewsReconciled(ctx)
	}
	if err != nil {
		return []rpc.TradingBlocker{{
			Code: "protective_order_evidence_unavailable", Message: "current protective-order evidence is unavailable",
			Action: "Refresh and retry after order evidence recovers.",
		}}
	}
	if len(currentPositions) > 0 && currentPositions[0] != nil {
		reconcileFlatPositionProtectiveOrders(views, currentPositions[0], e.clock())
	}
	for _, v := range views {
		if optionExit {
			if !proposalDuplicateOrderIsOptionExit(v, p) {
				continue
			}
			return []rpc.TradingBlocker{{
				Code:    "existing_option_exit_order",
				Message: fmt.Sprintf("open order %s already works an exit for this exact option contract", v.OrderRef),
				Action:  fmt.Sprintf("Keep the standing exit, or cancel it first with `canary order cancel %s` before submitting a replacement.", v.OrderRef),
			}}
		}
		if proposalDuplicateOrderIsCanaryReduction(v, p) {
			return []rpc.TradingBlocker{{
				Code:    reductionOrderExistingCode,
				Message: fmt.Sprintf("Canary's sale %s is working for this position; the trailing stop waits until it fills or is cancelled, then re-proposes for what is left", v.OrderRef),
				Action:  fmt.Sprintf("Keep the sale, or cancel it first with `canary order cancel %s`; the stop then re-proposes.", v.OrderRef),
			}}
		}
		if !proposalDuplicateOrderIsProtective(v, p) {
			continue
		}
		return []rpc.TradingBlocker{{
			Code:    "existing_protective_order",
			Message: fmt.Sprintf("open order %s already works %s %s (%s)", v.OrderRef, p.Action, p.Symbol, nonEmptyString(v.OrderType, "order")),
			Action:  fmt.Sprintf("Keep the standing protection, or cancel it first with `canary order cancel %s` before submitting a replacement.", v.OrderRef),
		}}
	}
	return e.shortStopOrderBlockers(ctx, p, len(currentPositions) == 0)
}

// shortStopOrderBlockers blocks a stop that would buy back a held short beside
// buy orders already working for it, from any client: together they could buy
// more than is short and leave a long position. A short's opener often places
// its own stop with it, so the stop waits on the broker's whole order list, not
// on Canary's journal alone. Without that list it waits too. forceCurrent reads
// the broker afresh (preview and submit). A stop on a long line has the same
// rule in protectiveExitProposalBlocker.
func (e *proposalEngine) shortStopOrderBlockers(ctx context.Context, p rpc.TradeProposal, forceCurrent bool) []rpc.TradingBlocker {
	held := -p.PositionQuantity
	if !strings.EqualFold(strings.TrimSpace(p.Action), rpc.OrderActionBuy) || !isProtectiveStopOrderType(p.OrderType) || !positiveFinite(held) || p.Quantity <= 0 {
		return nil
	}
	unavailable := []rpc.TradingBlocker{{
		Code:    protectiveExitInventoryUnavailableCode,
		Message: "Canary cannot read the broker's open orders right now, so it cannot rule out another order that buys these shares back; the stop waits until it can",
		Action:  "Wait for the broker connection to recover; the row becomes ready once the open orders can be read.",
	}}
	journal, ok := e.server.journalOrderViewsForInventory()
	if !ok {
		return unavailable
	}
	snapshot, scope, err := e.server.brokerOpenOrderInventory(ctx, forceCurrent)
	if err != nil {
		return unavailable
	}
	contract := p.Contract
	if strings.TrimSpace(contract.SecType) == "" {
		contract.SecType = positionWireSecType(p.SecType)
	}
	draft := rpc.OrderDraft{Action: rpc.OrderActionBuy, Contract: contract, Quantity: p.Quantity, OrderType: p.OrderType}
	other := protectiveExitInventoryFromSnapshot(snapshot, journal, scope, draft, orderPreviewReplaceTarget{}).OtherWorkingSameSide
	if other+float64(p.Quantity) <= held+1e-9 {
		return nil
	}
	return []rpc.TradingBlocker{{
		Code:    protectiveExitCompetingBuyCode,
		Message: fmt.Sprintf("another working buy order already covers %.4g of the %.4g shares sold short, so this stop could buy back more than is short", other, held),
		Action:  "Keep the other order as the protection, or cancel it first; the stop then becomes ready.",
	}}
}

func (e *proposalEngine) optionExitBrokerOrderBlockers(ctx context.Context, p rpc.TradeProposal, forceCurrent bool) []rpc.TradingBlocker {
	block := func(code, message string) []rpc.TradingBlocker {
		return []rpc.TradingBlocker{{Code: code, Message: message, Action: "Refresh and retry only after current broker open-order evidence is complete."}}
	}
	if e == nil || e.server == nil || p.Contract.ConID <= 0 {
		return block("option_exit_order_evidence_unavailable", "exact-contract broker open-order evidence is unavailable")
	}
	snapshot, scope, err := e.server.brokerOpenOrderInventory(ctx, forceCurrent)
	if err != nil {
		switch openOrderInventoryFailure(err) {
		case "unbound":
			return block("option_exit_order_evidence_unavailable", "broker open-order authority is not bound to a concrete account session")
		case "changed":
			return block("option_exit_order_snapshot_changed", "broker order session changed during the open-order inventory read")
		default:
			return block("option_exit_order_snapshot_unavailable", "complete current all-client API open-order inventory is unavailable")
		}
	}
	if _, found, unknown := sameContractWorkingOrder(snapshot, scope, p); found {
		return block("existing_option_exit_order", "a broker-working close order already exists for this exact option contract")
	} else if unknown {
		return block("option_exit_order_identity_unknown", "a broker-working option close may match this contract but lacks exact positive contract identity")
	}
	if _, staged, err := e.sameContractUnacknowledgedOrder(p, scope); err != nil {
		return block("option_exit_order_evidence_unavailable", "Canary's own order journal is unreadable, so a close it sent a moment ago cannot be ruled out")
	} else if staged {
		return block("existing_option_exit_order", "Canary sent a close for this exact option contract that the broker has not confirmed yet")
	}
	return nil
}

func optionExitSnapshotContractCouldMatch(order ibkrlib.OrderLifecycleEvent, contract rpc.ContractParams) bool {
	conflicts := func(left, right string) bool {
		left, right = strings.ToUpper(strings.TrimSpace(left)), strings.ToUpper(strings.TrimSpace(right))
		return left != "" && right != "" && left != right
	}
	if conflicts(order.Symbol, contract.Symbol) || conflicts(order.Currency, contract.Currency) ||
		conflicts(order.Expiry, contract.Expiry) || conflicts(order.Right, contract.Right) ||
		conflicts(order.LocalSymbol, contract.LocalSymbol) || conflicts(order.TradingClass, contract.TradingClass) {
		return false
	}
	if order.Strike > 0 && contract.Strike > 0 && math.Abs(order.Strike-contract.Strike) > 1e-9 {
		return false
	}
	// With no contradictory field, even a partially parsed same-symbol order
	// is plausible competition for the full close and must block.
	return strings.TrimSpace(order.Symbol) == "" || strings.EqualFold(strings.TrimSpace(order.Symbol), strings.TrimSpace(contract.Symbol))
}

func optionExitSnapshotRemaining(order ibkrlib.OrderLifecycleEvent) float64 {
	if order.Remaining > 0 {
		return order.Remaining
	}
	if remaining := order.TotalQuantity - order.Filled; remaining > 0 {
		return remaining
	}
	return 0
}

func proposalIsOptionExit(p rpc.TradeProposal) bool {
	option := strings.EqualFold(p.SecType, "OPT") || strings.EqualFold(p.SecType, "OPTION") ||
		strings.EqualFold(p.Contract.SecType, "OPT") || strings.EqualFold(p.Contract.SecType, "OPTION")
	return option && (p.Bucket == rpc.TradeProposalBucketOptionLossExit || p.Bucket == rpc.TradeProposalBucketOptionExpiryClose ||
		p.Bucket == rpc.TradeProposalBucketOptionExitReview || p.Bucket == rpc.TradeProposalBucketTrailingStop && p.OptionExit != nil)
}

func proposalDuplicateOrderIsOptionExit(v rpc.OrderView, p rpc.TradeProposal) bool {
	if !v.Open || !strings.EqualFold(v.Action, p.Action) || !orderViewMatchesProposalContract(v, p) {
		return false
	}
	return orderViewRemainingQuantity(v) > 0
}

func proposalDuplicateOrderIsProtective(v rpc.OrderView, p rpc.TradeProposal) bool {
	if !v.Open || !strings.EqualFold(v.Action, p.Action) {
		return false
	}
	if !protectionCoverageOrderIsStopLike(v) || protectionCoverageOrderIsProblem(v) {
		return false
	}
	if !strings.EqualFold(v.OpenClose, "C") && !strings.EqualFold(v.Source, proposalOrderSource) {
		return false
	}
	if !orderViewMatchesProposalContract(v, p) {
		return false
	}
	return orderViewActionCanCloseQuantity(v, p.PositionQuantity, orderViewRemainingQuantity(v))
}

func orderViewMatchesProposalContract(v rpc.OrderView, p rpc.TradeProposal) bool {
	if v.ConID != 0 && p.Contract.ConID != 0 {
		return v.ConID == p.Contract.ConID
	}
	if strings.EqualFold(v.SecType, "OPT") || strings.EqualFold(v.SecType, "OPTION") ||
		strings.EqualFold(p.SecType, "OPT") || strings.EqualFold(p.SecType, "OPTION") ||
		strings.EqualFold(p.Contract.SecType, "OPT") || strings.EqualFold(p.Contract.SecType, "OPTION") {
		if v.LocalSymbol != "" && p.Contract.LocalSymbol != "" {
			return strings.EqualFold(v.LocalSymbol, p.Contract.LocalSymbol)
		}
		return strings.EqualFold(v.Symbol, p.Symbol) &&
			equivalentStockSecType(v.SecType, p.SecType) &&
			strings.EqualFold(v.Expiry, p.Contract.Expiry) &&
			strings.EqualFold(v.Right, p.Contract.Right) &&
			math.Abs(v.Strike-p.Contract.Strike) < 1e-9
	}
	return strings.EqualFold(v.Symbol, p.Symbol) && equivalentStockSecType(v.SecType, p.SecType)
}

func equivalentStockSecType(a, b string) bool {
	norm := func(s string) string {
		s = strings.ToUpper(strings.TrimSpace(s))
		// Position rows carry the wire label "STOCK"; order views carry
		// "STK". Both must normalize together or conid-less orders (manual
		// CLI previews, especially non-US) match no position and get falsely
		// classified as uncovered (seen live in a paper rehearsal).
		if s == "ETF" || s == "STOCK" {
			return "STK"
		}
		return s
	}
	return norm(a) == norm(b)
}

// previewNotSubmitEligibleBlockers keeps the stable blocker code but carries
// the broker's own WhatIf verdict as the message when one exists — "error
// code 110: price does not conform to the minimum price variation" is
// actionable, "did not make this submit-eligible" is not. Every surface that
// renders blockers (SPA leg rows, CLI JSON) gets the concrete cause for free.
func previewNotSubmitEligibleBlockers(preview *rpc.OrderPreviewResult) []rpc.TradingBlocker {
	blocker := rpc.TradingBlocker{
		Code:    "preview_not_submit_eligible",
		Message: "broker WhatIf did not make this proposal submit-eligible",
		Action:  "Resolve broker WhatIf availability and preview again before submitting a broker-managed stop.",
	}
	if preview != nil {
		if cause := strings.TrimSpace(preview.WhatIf.Message); cause != "" {
			blocker.Message = truncateBlockerCause(cause)
		}
		if action := strings.TrimSpace(preview.WhatIf.Action); action != "" {
			blocker.Action = action
		}
	}
	return []rpc.TradingBlocker{blocker}
}

// truncateBlockerCause bounds broker-originated text so a verbose reject
// cannot flood the mobile leg rows or the journal.
func truncateBlockerCause(s string) string {
	const maxRunes = 200
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes-1]) + "…"
}

func (e *proposalEngine) Ignore(p rpc.TradeProposalIgnoreParams) rpc.TradeProposalIgnoreResult {
	now := e.clock()
	key := strings.TrimSpace(p.Key)
	revision := strings.TrimSpace(p.Revision)
	if key == "" {
		return rpc.TradeProposalIgnoreResult{Accepted: false, Message: "proposal key is required", AsOf: now}
	}
	scope := e.currentScope()
	if !brokerScopeConcrete(scope) {
		return rpc.TradeProposalIgnoreResult{Accepted: false, Key: key, Revision: strings.TrimSpace(p.Revision), Message: "proposal ignore requires a concrete account and paper/live mode", AsOf: now}
	}
	snap := e.Snapshot(false)
	refuse := func(message string) rpc.TradeProposalIgnoreResult {
		return rpc.TradeProposalIgnoreResult{Accepted: false, Key: key, Revision: revision, Message: message, AsOf: now}
	}
	if snap.LoadedFromState || !sameBrokerScope(stateio.RecordScope(snap.Broker, snap.AccountID, snap.AccountMode), scope) {
		return refuse("proposal ignore requires a current snapshot for the connected account and mode; refresh proposals")
	}
	if snap.Revision == "" {
		return refuse("proposal revision is stale; refresh proposals before ignoring")
	}
	served, ok := servedProposal(snap, key)
	if ok && revision != "" && revision != served.Revision {
		return refuse("proposal revision is stale; refresh proposals before ignoring")
	}
	if !ok || served.Revision == "" {
		return refuse("proposal key is not present in the current snapshot")
	}
	// An omitted revision means the currently served proposal, never an
	// arbitrary future key. Persist the revision the dismissal actually saw.
	revision = served.Revision
	ev := proposalEvent{At: now, Type: "ignored", Key: key, Revision: revision, Reason: strings.TrimSpace(p.Reason), Message: "proposal ignored",
		AccountID:   scope.Account,
		AccountMode: scope.Mode,
		Broker:      scope.BrokerField()}
	if err := e.appendEvent(ev); err != nil {
		return rpc.TradeProposalIgnoreResult{Accepted: false, Key: key, Revision: strings.TrimSpace(p.Revision), Message: "proposal ignore was not persisted", AsOf: now}
	}
	e.mu.Lock()
	if e.ignored == nil {
		e.ignored = map[string]struct{}{}
	}
	e.ignored[scopedIgnoreKey(scope, key)] = struct{}{}
	e.mu.Unlock()
	return rpc.TradeProposalIgnoreResult{Accepted: true, Key: key, Revision: revision, Message: "proposal ignored", AsOf: now}
}

func (e *proposalEngine) revalidatedProposal(ctx context.Context, key, revision string, forPreparation bool) (rpc.TradeProposal, []rpc.TradingBlocker, error) {
	key, revision = strings.TrimSpace(key), strings.TrimSpace(revision)
	if key == "" || revision == "" {
		return rpc.TradeProposal{}, []rpc.TradingBlocker{{Code: "bad_request", Message: "proposal key and revision are required"}}, nil
	}
	preparing := ""
	if forPreparation {
		preparing = key
	}
	snap, err := e.refreshServed(ctx, false, preparing)
	if err != nil && len(snap.Proposals) == 0 {
		return rpc.TradeProposal{}, snap.Blockers, err
	}
	if len(snap.Blockers) > 0 && len(snap.Proposals) == 0 {
		return rpc.TradeProposal{}, snap.Blockers, nil
	}
	if len(snap.AutoTrade.Blockers) > 0 {
		return rpc.TradeProposal{}, snap.AutoTrade.Blockers, nil
	}
	prop, ok := servedProposal(snap, key)
	if !ok {
		return rpc.TradeProposal{}, []rpc.TradingBlocker{{Code: "proposal_not_found", Message: "proposal key is not present in the current snapshot"}}, nil
	}
	if prop.Revision != revision {
		return rpc.TradeProposal{}, []rpc.TradingBlocker{{Code: "stale_revision", Message: "proposal revision is stale; refresh proposals before preview or submit"}}, nil
	}
	if len(snap.Blockers) > 0 {
		return prop, mergeTradingBlockers(snap.Blockers, prop.Blockers), nil
	}
	return prop, prop.Blockers, nil
}
