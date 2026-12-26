// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// The put's strike and its bid, under what exercising it is worth.
const (
	exerciseStrike = 55.0
	exerciseBid    = 4.50
)

// exerciseDesk holds 100 SYNA at 50 and one put on them struck at 55, whose
// bid is under the 4.99 its exercise is worth. It returns the put's
// contract id and its expiry.
func exerciseDesk(t *testing.T) (*simDesk, int, string) {
	t.Helper()
	book, expiry := twssim.Default(), twssim.OptionExpiries(time.Now())[3]
	if err := book.ListOptions(900001, []string{expiry}, []float64{45, exerciseStrike}); err != nil {
		t.Fatal(err)
	}
	put, ok := book.OptionConIDFor(900001, expiry, exerciseStrike, "P")
	if !ok {
		t.Fatal("no put listed")
	}
	book.SetPosition(put, 1, 600)
	setSessions(t, true)
	d := startSimDesk(t, twssim.Options{Book: book}, true)
	if err := d.sim.SetTouch(put, exerciseBid, exerciseBid+0.1); err != nil {
		t.Fatal(err)
	}
	return d, put, expiry
}

// exerciseListed is the exercise opportunity the daemon lists on a contract.
func (d *simDesk) exerciseListed(conID int) (rpc.Opportunity, bool) {
	d.t.Helper()
	snap, rerr := dispatchJSON[rpc.OpportunitySnapshot](d.t, d.srv, rpc.MethodOpportunitiesRefresh, rpc.OpportunityRefreshParams{})
	if rerr != nil {
		return rpc.Opportunity{}, false
	}
	i := slices.IndexFunc(snap.Opportunities, func(o rpc.Opportunity) bool { return o.Contract.ConID == conID })
	if i < 0 {
		return rpc.Opportunity{}, false
	}
	return snap.Opportunities[i], true
}

// exerciseBuilt is the exercise of a held option as the opportunity engine
// builds it from the daemon's own positions once the option's row carries its
// quote, read here as the option exits read it (the positions leave it out,
// see TestSimulatedTWSExercisesAHeldPut), with the portfolio it was read from.
func (d *simDesk) exerciseBuilt(what string, conID int) rpc.Opportunity {
	d.t.Helper()
	e := d.srv.engines.opportunities
	var found rpc.Opportunity
	d.waitFor(what, 30*time.Second, func() bool {
		var health ibkrlib.PortfolioStreamHealth
		pos, err := d.srv.handlePositionsListCaptured(d.t.Context(), &rpc.Request{}, &health)
		if err != nil {
			return false
		}
		for i := range pos.Options {
			if pos.Options[i].ConID == conID {
				pos.Options[i], _ = d.srv.engines.tradeProposals.optionExitExactQuote(d.t.Context(), pos.Options[i])
			}
		}
		policy, status := d.srv.policies.opportunityPolicies.Active()
		for _, o := range e.generate(policy, status, pos, rpc.OpportunitySourceFingerprints{}, e.currentScope(), e.clock()) {
			if o.Contract.ConID != conID || slices.ContainsFunc(o.Blockers, func(b rpc.TradingBlocker) bool { return strings.Contains(b.Code, "quote_stale") }) {
				continue
			}
			o.BrokerSession = d.tokenSession()
			o.PortfolioGeneration, o.PortfolioAccount, o.Revision = health.ProjectionGeneration, health.Account, "scenario"
			found = o
			return true
		}
		return false
	})
	return found
}

// exercisePreview is the engine's preview of an exercise, its token included.
func (d *simDesk) exercisePreview(o rpc.Opportunity) rpc.OpportunityExercisePreviewResult {
	e := d.srv.engines.opportunities
	return e.previewRevalidatedOpportunity(rpc.OpportunityExercisePreviewParams{Key: o.Key, Revision: o.Revision, Quantity: o.Quantity, Origin: rpc.OrderOriginHumanTTY}, o, o.Blockers, e.clock())
}

// exerciseSend verifies a preview's token and sends the exercise, as the
// submit does once it has read the opportunity again.
func (d *simDesk) exerciseSend(o rpc.Opportunity, token string) (string, error) {
	payload, err := d.srv.engines.opportunities.verifyExercisePreviewToken(token, o, o.Quantity)
	if err != nil {
		return "", err
	}
	d.srv.brokerWrites.brokerWriteMu.Lock()
	defer d.srv.brokerWrites.brokerWriteMu.Unlock()
	return payload.Draft.OrderRef, d.srv.submitOptionExercise(d.t.Context(), payload, o, o.Quantity, rpc.OrderOriginHumanTTY)
}

// requireExercised checks one exercise of the put end to end once it was
// sent: the one exerciseOptions request as the broker reads it; the broker's
// book, where the put is gone, the shares are delivered at the strike and the
// cash is in; and the daemon, which reads the new holdings and keeps the
// request reserved until the broker's statement confirms it.
func (d *simDesk) requireExercised(put int, expiry, ref string, cash float64) {
	t := d.t
	t.Helper()
	d.waitFor("the exercise at the broker", 5*time.Second, func() bool { return len(d.framesNamed("exerciseOptions")) > 0 })
	frames := d.framesNamed("exerciseOptions")
	if len(frames) != 1 {
		t.Fatalf("%d exerciseOptions requests", len(frames))
	}
	req, err := twssim.DecodeExerciseOptions(frames[0])
	if err != nil {
		t.Fatal(err)
	}
	if req.TickerID <= 0 || req.ConID != put || req.Symbol != "SYNA" || req.SecType != "OPT" || req.Expiry != expiry || req.Strike != exerciseStrike || req.Right != "P" || req.Multiplier != "100" ||
		req.Exchange != "SMART" || req.Currency != "USD" || req.Action != 1 || req.Quantity != 1 || req.Account != SimulatorAccount || req.Override != 0 || req.CustomerAccount != "" || req.ProfessionalCustomer {
		t.Fatalf("exerciseOptions as the broker reads it: %+v", req)
	}
	book := d.sim.Book()
	d.waitFor("the exercise on the broker's book", 5*time.Second, func() bool { _, held := book.Position(put); return !held })
	if p, held := book.Position(900001); held {
		t.Fatalf("shares left at the broker: %+v", p)
	}
	if got := book.Cash("USD"); got != cash+100*exerciseStrike {
		t.Fatalf("cash %v after %v", got, cash)
	}
	d.waitFor("the daemon to read the new holdings", 20*time.Second, func() bool {
		pos, rerr := dispatchJSON[rpc.PositionsResult](t, d.srv, rpc.MethodPositionsList, struct{}{})
		return rerr == nil && !slices.ContainsFunc(append(pos.Stocks, pos.Options...), func(row rpc.PositionView) bool { return row.Quantity != 0 })
	})
	pending, rerr := dispatchJSON[rpc.ExercisePendingResult](t, d.srv, rpc.MethodOpportunitiesExercises, struct{}{})
	if rerr != nil || len(pending.Requests) != 1 || pending.Requests[0].RequestRef != ref || pending.Requests[0].Option.ConID != put || pending.Requests[0].Underlying.ConID != 900001 {
		t.Fatalf("pending exercises %+v %+v", rerr, pending.Requests)
	}
	if n := len(d.realPlaces()); n != 0 {
		t.Fatalf("%d orders beside the exercise", n)
	}
}

// Exercising a held put through the daemon's own methods: the listed
// opportunity, its preview and the submit.
func TestSimulatedTWSExercisesAHeldPut(t *testing.T) {
	d, put, expiry := exerciseDesk(t)
	cash := d.sim.Book().Cash("USD")
	var row rpc.PositionView
	d.waitFor("the put in the daemon's positions", 30*time.Second, func() bool {
		pos, rerr := dispatchJSON[rpc.PositionsResult](t, d.srv, rpc.MethodPositionsList, struct{}{})
		if rerr != nil || len(pos.Options) != 1 {
			return false
		}
		row = pos.Options[0]
		return row.ConID == put && row.Underlying != nil
	})
	opp, listed := d.exerciseListed(put)
	if !listed || len(opp.Blockers) != 0 || opp.Quantity != 1 || opp.PositionEffect != rpc.ExercisePositionEffectClose || opp.UnderlyingQuantityAfter != 0 {
		t.Fatalf("listed %t: %+v", listed, opp)
	}
	preview, rerr := dispatchJSON[rpc.OpportunityExercisePreviewResult](t, d.srv, rpc.MethodOpportunitiesPreviewExercise, rpc.OpportunityExercisePreviewParams{Key: opp.Key, Revision: opp.Revision, Quantity: 1, Origin: rpc.OrderOriginHumanTTY})
	if rerr != nil || !preview.TokenMinted || len(d.framesNamed("exerciseOptions")) != 0 {
		t.Fatalf("preview %+v %+v", rerr, preview.Blockers)
	}
	submit := rpc.OpportunityExerciseSubmitParams{Key: opp.Key, Revision: opp.Revision, Quantity: 1, PreviewToken: preview.PreviewToken, Origin: rpc.OrderOriginHumanTTY}
	sent, rerr := dispatchJSON[rpc.OpportunityExerciseSubmitResult](t, d.srv, rpc.MethodOpportunitiesSubmitExercise, submit)
	if rerr != nil || !sent.Accepted {
		t.Fatalf("submit %+v %q %+v", rerr, sent.Message, sent.Blockers)
	}
	d.requireExercised(put, expiry, sent.OrderRef, cash)
	if again, rerr := dispatchJSON[rpc.OpportunityExerciseSubmitResult](t, d.srv, rpc.MethodOpportunitiesSubmitExercise, submit); rerr == nil && again.Accepted || len(d.framesNamed("exerciseOptions")) != 1 {
		t.Fatal("the same exercise was sent twice")
	}
}

// The same exercise from the engine's preview down, with the option's quote
// supplied: the token, the reservation, the send and the broker's book.
func TestSimulatedTWSSendsAnExercise(t *testing.T) {
	d, put, expiry := exerciseDesk(t)
	cash := d.sim.Book().Cash("USD")
	opp := d.exerciseBuilt("an exercise of the put", put)
	if len(opp.Blockers) != 0 || opp.Quantity != 1 || opp.PositionEffect != rpc.ExercisePositionEffectClose {
		t.Fatalf("opportunity %+v", opp)
	}
	preview := d.exercisePreview(opp)
	if !preview.TokenMinted || len(d.framesNamed("exerciseOptions")) != 0 {
		t.Fatalf("preview %+v", preview.Blockers)
	}
	ref, err := d.exerciseSend(opp, preview.PreviewToken)
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if _, err := d.exerciseSend(opp, preview.PreviewToken); err == nil {
		t.Fatal("the same exercise was sent twice")
	}
	d.requireExercised(put, expiry, ref, cash)
}

// Exercises Canary must refuse reach the broker as nothing at all: a call
// that would add to the shares held, any exercise while trading is frozen,
// and a put whose shares a working sale already claims.
func TestSimulatedTWSRefusesAnExercise(t *testing.T) {
	d, put, expiry := exerciseDesk(t)
	call, _ := d.sim.Book().OptionConIDFor(900001, expiry, 45, "C")
	d.sim.Book().SetPosition(call, 1, 500)
	if err := d.sim.SetTouch(call, exerciseBid, exerciseBid+0.1); err != nil {
		t.Fatal(err)
	}
	d.sim.PushAccount()
	preview := d.exercisePreview(d.exerciseBuilt("an exercise of the call", call))
	if preview.TokenMinted || !hasBlockerCode(preview.Blockers, "exercise_not_reduce_only") {
		t.Errorf("an exercise that adds shares: token %t, blockers %+v", preview.TokenMinted, preview.Blockers)
	}

	// Frozen after the preview: neither a new token nor the one in hand sends.
	opp := d.exerciseBuilt("an exercise of the put", put)
	preview = d.exercisePreview(opp)
	if !preview.TokenMinted {
		t.Fatalf("preview of the put %+v", preview.Blockers)
	}
	d.planFreeze(true)
	if frozen := d.exercisePreview(opp); frozen.TokenMinted {
		t.Error("a frozen exercise was previewed for submit")
	}
	if _, err := d.exerciseSend(opp, preview.PreviewToken); err == nil || !strings.Contains(strings.ToLower(err.Error()), "freeze") && !strings.Contains(strings.ToLower(err.Error()), "frozen") {
		t.Errorf("an exercise under the freeze: %v", err)
	}
	d.planFreeze(false)

	// A sale of the same shares works at the broker, entered in TWS.
	opp = d.exerciseBuilt("an exercise of the put", put)
	preview = d.exercisePreview(opp)
	if !preview.TokenMinted {
		t.Fatalf("preview of the put %+v", preview.Blockers)
	}
	if _, err := d.sim.AddOutsideOrder(900001, "SELL", 100, 52); err != nil {
		t.Fatal(err)
	}
	if _, err := d.exerciseSend(opp, preview.PreviewToken); err == nil || !strings.Contains(err.Error(), "a working order competes") {
		t.Errorf("the put beside a working sale of its shares: %v", err)
	}

	if frames := d.framesNamed("exerciseOptions"); len(frames) != 0 {
		t.Fatalf("a refused exercise reached the broker: %q", frames)
	}
	if p, _ := d.sim.Book().Position(put); p.Quantity != 1 {
		t.Fatalf("puts at the broker %v", p.Quantity)
	}
}

// An exercise IBKR refuses leaves the shares reserved until the owner, who has
// checked TWS, releases them. The pending request carries the broker's own
// words, and nothing but a person at a terminal ends it.
func TestSimulatedTWSReleasesARefusedExercise(t *testing.T) {
	d, put, _ := exerciseDesk(t)
	opp := d.exerciseBuilt("an exercise of the put", put)
	preview := d.exercisePreview(opp)
	if !preview.TokenMinted {
		t.Fatalf("preview %+v", preview.Blockers)
	}
	d.sim.MovePrice(900001, exerciseStrike+5) // the put is worth nothing now, so the broker ignores its exercise
	ref, err := d.exerciseSend(opp, preview.PreviewToken)
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	var row rpc.ExercisePendingRequest
	d.waitFor("the broker's refusal on the pending request", 10*time.Second, func() bool {
		pending, rerr := dispatchJSON[rpc.ExercisePendingResult](t, d.srv, rpc.MethodOpportunitiesExercises, struct{}{})
		if rerr != nil || len(pending.Requests) != 1 {
			return false
		}
		row = pending.Requests[0]
		return row.BrokerCode != 0
	})
	if row.RequestRef != ref || !strings.Contains(row.BrokerMessage, "not in-the-money") {
		t.Fatalf("pending request %+v", row)
	}

	limit := exerciseStrike + 8
	sale := func() (rpc.OrderPlaceResult, *rpc.Error) {
		t.Helper()
		p, rerr := dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Action: "SELL",
			Contract: rpc.ContractParams{Symbol: "SYNA", SecType: "STK", Currency: "USD", Exchange: "SMART"}, Quantity: 100, OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY"})
		if rerr != nil || !p.TokenMinted {
			t.Fatalf("sale preview %+v", rerr)
		}
		return d.place(p.PreviewToken)
	}
	if placed, rerr := sale(); rerr == nil || placed.Accepted || !strings.Contains(rerr.Message, "is unresolved") {
		t.Fatalf("a sale of the reserved shares: %+v", rerr)
	}
	release := func(origin string) (rpc.ExerciseReconcileResult, *rpc.Error) {
		return dispatchJSON[rpc.ExerciseReconcileResult](t, d.srv, rpc.MethodOpportunitiesReconcileExercise, rpc.ExerciseReconcileParams{RequestRef: ref, Revision: row.Revision, ConfirmRefused: true, Origin: origin})
	}
	if res, rerr := release(rpc.OrderOriginAgent); rerr == nil || res.Accepted {
		t.Fatalf("an agent released the exercise: %+v", res)
	}
	if res, rerr := release(rpc.OrderOriginHumanTTY); rerr != nil || !res.Accepted || !res.Released || res.Replay {
		t.Fatalf("the owner's release: %+v %+v", rerr, res)
	}
	if placed, rerr := sale(); rerr != nil || !placed.Accepted {
		t.Fatalf("the sale after the release: %+v", rerr)
	}
	if n := len(d.framesNamed("exerciseOptions")); n != 1 {
		t.Fatalf("%d exercise requests at the broker", n)
	}
}
