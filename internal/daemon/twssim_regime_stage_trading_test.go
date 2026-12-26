// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// synaMax is the SYNA add sized by the Rulebook's limits.
var synaMax = rpc.AddParams{Contract: synaAdd.Contract, LimitPrice: synaAdd.LimitPrice, Max: true}

// addFills previews and places the ten-share add and proves it reached the
// broker once and filled.
func (d *simDesk) addFills() {
	d.t.Helper()
	before := len(d.realPlaces())
	preview, rerr := d.preview(synaAdd)
	if rerr != nil || !preview.TokenMinted {
		d.t.Fatalf("add.preview: %+v", rerr)
	}
	placed, rerr := d.place(preview.PreviewToken)
	if rerr != nil || !placed.Accepted {
		d.t.Fatalf("order.place: %+v %+v", rerr, placed)
	}
	d.waitStatus(placed.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Filled" && v.Filled == 10 })
	sent := d.realPlaces()[before:]
	if len(sent) != 1 || sent[0].Action != "BUY" || sent[0].ConID != planSYNA || sent[0].Quantity != 10 || !sent[0].Transmit {
		d.t.Fatalf("the add's frames: %+v", sent)
	}
}

// addWaits waits until an add is refused because no current stage can be read,
// then proves a preview is refused too and that no order left for the broker.
func (d *simDesk) addWaits(budget time.Duration) {
	d.t.Helper()
	const why = "current regime evidence is unavailable"
	before := len(d.realPlaces())
	d.waitFor("add waiting for the stage", budget, func() bool {
		plan := d.plan(synaAdd)
		return slices.ContainsFunc(plan.Blockers, func(b risk.StockAddBlocker) bool { return strings.Contains(b.Message, why) })
	})
	if preview, rerr := d.preview(synaAdd); rerr == nil || preview.TokenMinted || !strings.Contains(rerr.Message, why) {
		d.t.Fatalf("a preview while the stage is unread: %+v, minted %t", rerr, preview.TokenMinted)
	}
	if n := len(d.realPlaces()); n != before {
		d.t.Fatalf("%d orders sent while the add waits", n-before)
	}
}

// The stage follows the market's prices through the real projection to the
// order. With calm inputs the add is sized and one fills. VIX above VIX3M
// beside a weak HYG confirms stress: the same add at its maximum is held by
// the confirmed set's protection band, and the add previewed while the market
// was calm is refused at the send, with nothing on the wire. Calm prices size
// it again.
func TestSimulatedTWSRegimeStageDecidesTheAdd(t *testing.T) {
	d := startRegimeDesk(t, nil)
	pol, _ := d.srv.activeRulebookPolicy()
	band := func(set string, watch float64) func(risk.RuleRow) bool {
		return func(r risk.RuleRow) bool {
			return r.RegimeSet == set && r.WatchThreshold != nil && *r.WatchThreshold == watch
		}
	}
	if row := d.hedgeRow("rule 12 on the calm set", band(risk.RegimeBucketCalm, pol.RegimeCalm.HedgeBandMinPct)); row.Status != risk.RuleStatusPass {
		t.Fatalf("rule 12 in a calm market: %s %s", row.Status, row.Evidence)
	}
	calm := d.plan(synaMax)
	if len(calm.Blockers) != 0 || calm.Quantity <= 0 {
		t.Fatalf("the maximum in a calm market: %d, %+v", calm.Quantity, calm.Blockers)
	}
	d.addFills()
	early, rerr := d.preview(synaAdd)
	if rerr != nil || !early.TokenMinted {
		t.Fatalf("add.preview in a calm market: %+v", rerr)
	}

	d.sim.Book().SetPrice(regimeVIX, regimeVIXInverted)
	d.regimeReads(risk.RegimeBucketConfirmed)
	if r := dispatchedRegime(t, d.srv); r.Lifecycle.Stage != rpc.LifecycleConfirmedStress || !slices.Equal(r.Lifecycle.ConfirmedBy, []string{"vol", "credit"}) {
		t.Fatalf("inverted VIX beside a weak HYG reads %s by %v", r.Lifecycle.Stage, r.Lifecycle.ConfirmedBy)
	}
	if row := d.hedgeRow("rule 12 on the confirmed set", band(risk.RegimeBucketConfirmed, pol.RegimeConfirmed.HedgeBandMinPct)); row.Status == risk.RuleStatusPass {
		t.Fatalf("rule 12 in confirmed stress: %s %s", row.Status, row.Evidence)
	}
	held := d.plan(synaMax)
	if len(held.Blockers) == 0 || held.Blockers[0].Code != "add_risk_hold" || held.Quantity != 0 {
		t.Fatalf("the maximum in confirmed stress: %d, %+v", held.Quantity, held.Blockers)
	}
	sent := len(d.realPlaces())
	placed, rerr := d.place(early.PreviewToken)
	if rerr == nil || placed.Accepted || !strings.Contains(rerr.Message, "add warnings changed") {
		t.Fatalf("an add previewed in a calm market, sent in confirmed stress: %+v %+v", rerr, placed)
	}
	if n := len(d.realPlaces()); n != sent {
		t.Fatalf("the refused add sent %d frames", n-sent)
	}
	t.Logf("calm maximum %d; in confirmed stress held: %s; the calm token: %s %s", calm.Quantity, held.Blockers[0].Message, rerr.Code, rerr.Message)

	d.sim.Book().SetPrice(regimeVIX, regimeVIXCalm)
	d.regimeReads(risk.RegimeBucketCalm)
	if again := d.plan(synaMax); len(again.Blockers) != 0 || again.Quantity <= 0 {
		t.Fatalf("the maximum once calm returned: %d, %+v", again.Quantity, again.Blockers)
	}
}

// VIX goes dark after stress was confirmed. The snapshot's stage blanks and
// the Rulebook keeps the confirmed limits; once the held stage is older than
// the policy trusts it, adds and portfolio plan entries wait, still under the
// confirmed limits, until VIX reads again.
func TestSimulatedTWSRegimeOutageAfterConfirmedStress(t *testing.T) {
	d := startRegimeDesk(t, func(dir string) {
		withSYNATarget(t, dir)
		withShortStageAge(t, dir)
	})
	d.sim.Book().SetPrice(regimeVIX, regimeVIXInverted)
	d.regimeReads(risk.RegimeBucketConfirmed)
	d.feed(regimeVIX, twssim.FeedNone)
	if r := d.regimeBlanks(); !hidesConfirmation(r) {
		t.Fatalf("the blank does not say what it hid: %+v", r.Lifecycle.Governors)
	}
	confirmed := func(r risk.RuleRow) bool {
		return r.RegimeSet == risk.RegimeBucketConfirmed && r.Status != risk.RuleStatusPass
	}
	d.hedgeRow("rule 12 on the confirmed set through the outage", confirmed)
	if plan := d.plan(synaMax); len(plan.Blockers) == 0 {
		t.Fatalf("the maximum through the outage: %d", plan.Quantity)
	}
	d.addWaits(100 * time.Second)
	if latch := d.srv.rulesRegimeStageSnapshot(); latch.Bucket != risk.RegimeBucketConfirmed {
		t.Fatalf("the outage moved the latch: %+v", latch)
	}
	d.hedgeRow("rule 12 on the confirmed set once it is carried", func(r risk.RuleRow) bool {
		return confirmed(r) && slices.ContainsFunc(r.Notes, func(n string) bool { return strings.Contains(n, "worse of carried/calm") })
	})
	if target := d.planTarget(); target.Decision != "cannot_evaluate" || !strings.Contains(target.Reason, "regime evidence is unavailable") {
		t.Fatalf("a portfolio plan entry while the stage is unread: %+v", target)
	}

	d.feed(regimeVIX, twssim.FeedLive)
	d.regimeReads(risk.RegimeBucketConfirmed)
	if target := d.planTarget(); target.Decision != "add" {
		t.Fatalf("the portfolio plan entry once the stage reads: %+v", target)
	}
	d.addFills()
}

// HYG goes dark while the market is calm, then VIX inverts: the two together
// are a confirmed stress, the outage hides it, and what still reads is an
// early warning. The calm latch is raised to the early-warning limits at once
// and, as no stage was read, adds and portfolio plan entries wait. With HYG
// back the stage reads confirmed and the add goes through.
func TestSimulatedTWSRegimeOutageHidesAConfirmedStress(t *testing.T) {
	d := startRegimeDesk(t, func(dir string) { withSYNATarget(t, dir) })
	if target := d.planTarget(); target.Decision != "add" {
		t.Fatalf("the portfolio plan entry in a calm market: %+v", target)
	}
	d.feed(regimeHYG, twssim.FeedNone)
	if r := d.regimeBlanks(); hidesConfirmation(r) {
		t.Fatalf("an outage in a calm market hid a confirmation: %+v", r.Lifecycle.Governors)
	}
	if latch := d.srv.rulesRegimeStageSnapshot(); latch.Bucket != risk.RegimeBucketCalm {
		t.Fatalf("an outage in a calm market moved the latch: %+v", latch)
	}

	d.sim.Book().SetPrice(regimeVIX, regimeVIXInverted)
	d.addWaits(60 * time.Second)
	if r := dispatchedRegime(t, d.srv); !hidesConfirmation(r) {
		t.Fatalf("stage %s, governors %+v", r.Lifecycle.Stage, r.Lifecycle.Governors)
	}
	if latch := d.srv.rulesRegimeStageSnapshot(); latch.Bucket != risk.RegimeBucketEarlyWarning || !latch.AsOf.IsZero() {
		t.Fatalf("the latch behind the outage: %+v", latch)
	}
	pol, _ := d.srv.activeRulebookPolicy()
	d.hedgeRow("rule 12 on the early-warning set", func(r risk.RuleRow) bool {
		return r.RegimeSet == risk.RegimeBucketEarlyWarning && r.WatchThreshold != nil && *r.WatchThreshold == pol.RegimeEarlyWarning.HedgeBandMinPct
	})
	if target := d.planTarget(); target.Decision != "cannot_evaluate" || !strings.Contains(target.Reason, "regime evidence is unavailable") {
		t.Fatalf("a portfolio plan entry while the stage is unread: %+v", target)
	}

	d.feed(regimeHYG, twssim.FeedLive)
	d.regimeReads(risk.RegimeBucketConfirmed)
	if target := d.planTarget(); target.Decision != "add" {
		t.Fatalf("the portfolio plan entry once the stage reads: %+v", target)
	}
	d.addFills()
}
