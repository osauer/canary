// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/alertshadow"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/stress"
	"github.com/osauer/canary/v5/pkg/ibkr"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// The size of an aged store: a year of a desk that trades every day. The
// decision and outcome histories are longer than one page of the event reader
// (stateio.EventPageSize), so a start reads them across a page boundary.
const (
	agedYear            = 365 * 24 * time.Hour
	agedWorking         = 3 // orders still working at the broker
	agedRuleTransitions = 2_000
	agedOutcomesADay    = 30
	agedProposalEvery   = 10 // one ended order in so many was sent for a proposal
	agedAlertRounds     = 20 // rounds of agedAlertsARound alerts that opened and recovered
	agedAlertsARound    = 10
	agedStatements      = 250 // Flex reports, one a business day
	agedStatementDays   = 21  // business days each report covers

	// The daemon's order ids go on above those of the ended orders.
	agedFirstOrderID = 100_000
	agedFirstPermID  = 5_000_000
	agedDamageMark   = "aged record to be damaged"
)

var (
	agedOrders      = agedRows(5_000)  // ended orders; one in five was cancelled
	agedDecisions   = agedRows(11_000) // regime decisions, and as many stress decisions
	agedOutcomeDays = agedRows(365)    // days with agedOutcomesADay proposals each
	// agedDamageOrder is the ended order whose first event carries
	// agedDamageMark, text that stands nowhere else in the database.
	agedDamageOrder = agedOrders / 2
)

// agedRows is how many of n rows are written. Under the race detector a row
// takes some fifteen times as long, and what it looks for does not depend on
// how many there are, so a fifth has to do.
func agedRows(n int) int {
	if raceBuild {
		return n / 5
	}
	return n
}

// agedEvery is the pause between n rows spread over the year.
func agedEvery(n int) time.Duration { return agedYear / time.Duration(n) }

// agedStore is a simulated broker and the state directory of a daemon that
// has run for a year against it. No daemon runs yet: start starts one.
type agedStore struct {
	t   *testing.T
	sim *twssim.Server
	db  string
	// end is the moment of the newest aged record but the working orders, two
	// days before today, so that no daily count or window of the running
	// daemon takes one in.
	end time.Time
	// seq is the event sequence of the last aged event: what is after it, a
	// daemon wrote.
	seq     int64
	working []string // the working orders' references
	// before is the store's content as it was written.
	before agedContents
}

// newAgedStore writes a year of records for the default book. Everything goes
// through the product's own writers, against a database the daemon's own start
// created; the two exceptions (regime decisions, rule transitions) are in the
// product's own payload types and say why. The records are the same in every
// run but for the dates, which follow today.
func newAgedStore(t *testing.T) *agedStore {
	t.Helper()
	requireSimTier(t)
	sim := startSim(t, twssim.Options{})
	dir := shortTempDir(t)
	for key, sub := range map[string]string{"XDG_STATE_HOME": "state", "XDG_CONFIG_HOME": "config", "XDG_CACHE_HOME": "cache", "XDG_DATA_HOME": "data", "HOME": "home"} {
		t.Setenv(key, filepath.Join(dir, sub))
	}
	if err := WriteSimulatorPolicies(config.PolicyDir(), sim.Book().Base()); err != nil {
		t.Fatal(err)
	}
	a := &agedStore{t: t, sim: sim, db: filepath.Join(dir, "daemon.db"), end: time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -2)}
	started := time.Now()
	a.step("Flex reports", a.writeStatements)
	a.step("the daemon's own first open", a.bootstrap)
	broker := a.restWorkingOrders()
	core, err := corestore.Open(t.Context(), corestore.Options{Path: a.db})
	if err != nil {
		t.Fatal(err)
	}
	a.step("orders and proposals", func() { a.writeOrders(core, broker) })
	a.step("proposal outcomes", func() { a.writeOutcomes(core) })
	a.step("decisions", func() { a.writeDecisions(core) })
	a.step("alerts", func() { a.writeAlerts(core) })
	head, err := core.AuthorityHead(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	a.seq = head.LastEventSeq
	a.before = agedContentsOf(t, core, a.seq)
	if err := core.Close(); err != nil {
		t.Fatal(err)
	}
	// The watermark the daemon writes after each commit, once for all.
	if err := stateio.WriteAuthorityWatermark(a.db+".head", head); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(a.db)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("aged store written in %s: daemon.db %d MB; %s", time.Since(started).Round(time.Millisecond), info.Size()>>20, a.before)
	return a
}

func (a *agedStore) step(what string, write func()) {
	a.t.Helper()
	started := time.Now()
	write()
	if took := time.Since(started); took > time.Second {
		a.t.Logf("%s: %s", what, took.Round(time.Millisecond))
	}
}

// options are the daemon's, as startExitPlanDaemon sets them.
func (a *agedStore) options(out *lockedBuffer) Options {
	a.t.Helper()
	cfg, err := (&config.Config{
		Gateway: config.Gateway{Host: "127.0.0.1", Port: new(a.sim.Port()), ClientID: new(15), Account: SimulatorAccount, TLS: new(false)},
		Trading: config.Trading{Mode: "live"},
	}).Resolve()
	if err != nil {
		a.t.Fatal(err)
	}
	cfg.CashLedger.URL = "http://127.0.0.1:1/never"
	cfg.Daemon.SetIdleTimeout(0)
	return Options{Config: cfg, SocketPath: filepath.Join(filepath.Dir(a.db), "ibkr.sock"), Version: "v3.44.1", Logger: NewLogger(out, "info"),
		StateDatabasePath: a.db, DisableMacroSources: true, Simulator: true}
}

// start starts a daemon on the store, waits until it is ready and until it
// has published the market's regime once more on top of the aged decisions.
func (a *agedStore) start() (*simDesk, func()) {
	a.t.Helper()
	started := time.Now()
	d, stop := startExitPlanDaemon(a.t, a.sim, a.db)
	ready := time.Since(started)
	// The stored regime was saved a moment ago, by this scenario: it is made
	// as old as the records it stands for, so the next read refreshes it.
	held := a.regimeRevision(d)
	d.srv.regime.regimeSnapshots.SetLastSuccessAtForTest(a.end)
	d.waitFor("a regime published on the aged history", 60*time.Second, func() bool {
		dispatchedRegime(a.t, d.srv)
		return a.regimeRevision(d) > held
	})
	a.t.Logf("the daemon was ready after %s and had published a regime after %s", ready.Round(time.Millisecond), time.Since(started).Round(time.Millisecond))
	return d, stop
}

// regimeRevision is the last regime publication every projection of it has
// accepted.
func (a *agedStore) regimeRevision(d *simDesk) int64 {
	a.t.Helper()
	receipt, _, err := regimecore.LoadProjectionReceipt(a.t.Context(), d.srv.coreStore)
	if err != nil {
		a.t.Fatal(err)
	}
	return receipt.SnapshotRevision
}

// startRefused starts a daemon that must not come up and returns its error
// and its log.
func (a *agedStore) startRefused() (string, string) {
	a.t.Helper()
	out := &lockedBuffer{}
	srv := New(a.options(out))
	serving := make(chan struct{}, 1)
	srv.testSeams.initialAcceptLoopStartedForTest = func() { serving <- struct{}{} }
	ctx, cancel := context.WithCancel(a.t.Context())
	defer cancel()
	ended := make(chan error, 1)
	go func() { ended <- srv.Start(ctx) }()
	select {
	case err := <-ended:
		if err == nil {
			a.t.Fatal("the daemon ended without an error")
		}
		return err.Error(), out.String()
	case <-serving:
		cancel()
		<-ended
		a.t.Fatal("the daemon serves a damaged store")
	case <-time.After(60 * time.Second):
		a.t.Fatal("the daemon neither served nor ended")
	}
	return "", ""
}

// bootstrap has the daemon's own start create daemon.db, its watermark and its
// preview signer, and project the reports kept so far. Nothing connects.
func (a *agedStore) bootstrap() {
	a.t.Helper()
	srv := New(a.options(&lockedBuffer{}))
	if err := srv.openCoreStore(a.t.Context()); err != nil {
		a.t.Fatal(err)
	}
	if err := srv.closeCoreStore(); err != nil {
		a.t.Fatal(err)
	}
}

// status is the trading status the aged orders were sent under: the route the
// daemon will connect over.
func (a *agedStore) status() rpc.TradingStatus {
	return rpc.TradingStatus{Endpoint: fmt.Sprintf("127.0.0.1:%d", a.sim.Port()), ClientID: 15, Account: SimulatorAccount, Mode: "live"}
}

func (a *agedStore) scope() stateio.BrokerScope {
	return stateio.BrokerScope{Account: SimulatorAccount, Mode: "live"}
}

// ---- orders ----

// restWorkingOrders gives the broker the orders the aged journal calls
// working, sent under the daemon's client id by the daemon's own wire client:
// day buys far under the market, sent a moment before the daemon starts.
func (a *agedStore) restWorkingOrders() []twssim.Order {
	t := a.t
	t.Helper()
	cfg := ibkr.DefaultConfig()
	cfg.Host, cfg.Port, cfg.ClientID, cfg.Account = "127.0.0.1", a.sim.Port(), 15, SimulatorAccount
	cfg.UseTLS, cfg.EnableTLSFallback, cfg.AutoReconnect = false, false, false
	conn := ibkr.NewConnector(&ibkr.ConnectorConfig{BaseConfig: cfg})
	if err := conn.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Stop() }()
	bind, ok := conn.CaptureSession()
	if !ok {
		t.Fatal("no session for the working orders")
	}
	for i := range agedWorking {
		id, err := conn.ReserveOrderIDForSession(bind)
		if err != nil {
			t.Fatal(err)
		}
		draft := agedDraft(fmt.Sprintf("canary-aged-working-%d", i), rpc.OrderActionBuy, 1+i, 60+float64(i))
		contract := libStock
		if err := conn.SubmitOrderForSessionGuarded(t.Context(), bind, &contract, &ibkr.RawOrder{OrderID: id, ClientID: 15, Account: SimulatorAccount, OrderRef: draft.OrderRef,
			Action: draft.Action, OrderType: draft.OrderType, LmtPrice: draft.LimitPrice, TotalQty: draft.Quantity, TIF: draft.TIF, OpenClose: draft.OpenClose}, nil); err != nil {
			t.Fatal(err)
		}
		a.working = append(a.working, draft.OrderRef)
	}
	var held []twssim.Order
	for deadline := time.Now().Add(10 * time.Second); len(held) < agedWorking; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the broker works %+v, want %d orders", a.sim.Book().Orders(), agedWorking)
		}
		held = held[:0]
		for _, o := range a.sim.Book().Orders() {
			if o.Working() {
				held = append(held, o)
			}
		}
	}
	return held
}

func agedDraft(ref, action string, quantity int, limit float64) rpc.OrderDraft {
	return rpc.OrderDraft{Action: action, Quantity: quantity, OrderType: "LMT", LimitPrice: limit, TIF: "DAY", OrderRef: ref, OpenClose: "O",
		Contract: rpc.ContractParams{ConID: 900002, Symbol: "SYNB", SecType: "STK", Exchange: "SMART", PrimaryExch: "NYSE", Currency: "USD", LocalSymbol: "SYNB", TradingClass: "SYNB"}}
}

func agedOrderRef(i int) string { return fmt.Sprintf("canary-aged-%05d", i) }

// agedOrderEnd is the status the ended order i has.
func agedOrderEnd(i int) string {
	if i%5 == 4 {
		return "Cancelled"
	}
	return "Filled"
}

// agedOrderAt is when the ended order i was previewed.
func (a *agedStore) agedOrderAt(i int) time.Time {
	return a.end.Add(-agedYear + time.Duration(i)*agedEvery(agedOrders))
}

// agedOrder is one order of the aged journal; its event sequence is the one
// the daemon writes for an order it places.
type agedOrder struct {
	draft    rpc.OrderDraft
	at       time.Time
	id, perm int
	end      string // Filled, Cancelled, or Submitted while it works
	note     string // the preview event's message
}

func (o agedOrder) events(status rpc.TradingStatus) []orderbook.OrderJournalEvent {
	token := "tok-" + o.draft.OrderRef
	at := o.at
	event := func(kind string, change func(*orderbook.OrderJournalEvent)) orderbook.OrderJournalEvent {
		at = at.Add(250 * time.Millisecond)
		ev := orderJournalEventForDraft(o.draft, kind, status, token, o.id, at)
		change(&ev)
		return ev
	}
	broker := func(kind, state string, filled int, more func(*orderbook.OrderJournalEvent)) orderbook.OrderJournalEvent {
		return event(kind, func(ev *orderbook.OrderJournalEvent) {
			ev.PermID, ev.Status, ev.ActionKind = o.perm, state, corestore.ActionPlace
			ev.Filled, ev.Remaining = float64(filled), float64(o.draft.Quantity-filled)
			ev.SendState = orderbook.OrderSendStateBrokerAcknowledged
			if state != "Submitted" {
				ev.SendState = orderbook.OrderSendStateTerminal
			}
			if filled > 0 {
				ev.AvgFillPrice, ev.LastFillPrice = o.draft.LimitPrice, o.draft.LimitPrice
			}
			if more != nil {
				more(ev)
			}
		})
	}
	sent := func(ev *orderbook.OrderJournalEvent) {
		ev.AttemptID, ev.ActionKind, ev.SendState = "att-"+o.draft.OrderRef, corestore.ActionPlace, orderbook.OrderSendStateSendAttempted
	}
	out := []orderbook.OrderJournalEvent{
		event(orderbook.OrderJournalEventPreviewed, func(ev *orderbook.OrderJournalEvent) { ev.ReservedOrderID, ev.Message = 0, o.note }),
		event(orderbook.OrderJournalEventTokenConfirmed, func(ev *orderbook.OrderJournalEvent) { ev.AddWarningsAccepted = true }),
		event(orderbook.OrderJournalEventSendAttempted, func(ev *orderbook.OrderJournalEvent) {
			sent(ev)
			ev.Origin, ev.Message = rpc.OrderOriginAgent, "live broker placeOrder transmit attempted"
			ev.FeeUpper, ev.FeeCurrency = new(1.0), "USD"
		}),
		event(orderbook.OrderJournalEventSendCompleted, func(ev *orderbook.OrderJournalEvent) {
			sent(ev)
			ev.Message = orderbook.OrderSendAwaitingBrokerMessage
		}),
		broker(orderbook.OrderJournalEventBrokerAcknowledged, "Submitted", 0, nil),
		broker(orderbook.OrderJournalEventStatusUpdated, "Submitted", 0, nil),
	}
	switch o.end {
	case "Filled":
		out = append(out,
			broker(orderbook.OrderJournalEventStatusUpdated, "Filled", o.draft.Quantity, func(ev *orderbook.OrderJournalEvent) {
				ev.ExecID, ev.ExecShares = "aged."+o.draft.OrderRef, float64(o.draft.Quantity)
				ev.ExecTime = at.Format("20060102-15:04:05")
				ev.ExecSide = "BOT"
				if o.draft.Action == rpc.OrderActionSell {
					ev.ExecSide = "SLD"
				}
			}),
			broker(orderbook.OrderJournalEventStatusUpdated, "Filled", o.draft.Quantity, nil))
	case "Cancelled":
		out = append(out,
			event(orderbook.OrderJournalEventCancelRequested, func(ev *orderbook.OrderJournalEvent) {
				ev.AttemptID, ev.ActionKind, ev.Origin = "cxl-"+o.draft.OrderRef, corestore.ActionCancel, rpc.OrderOriginAgent
				ev.Status, ev.Remaining, ev.Message = "Submitted", float64(o.draft.Quantity), "live broker cancel attempted"
			}),
			broker(orderbook.OrderJournalEventStatusUpdated, "Cancelled", 0, nil))
	}
	return out
}

// writeOrders journals the ended orders through the journal's own store, the
// newest one through the pre-transmit stage that raises the order-id floor,
// then the working ones. One order in ten was sent for a proposal and has its
// submission and its fill among the proposals' own records.
func (a *agedStore) writeOrders(core *corestore.Store, broker []twssim.Order) {
	t, ctx := a.t, a.t.Context()
	t.Helper()
	journal := orderbook.NewOrderJournalStore("")
	proposals := proposallog.NewProposals(nil, time.Now)
	outcomes := proposallog.NewOutcomes(time.Now)
	if err := errors.Join(journal.UseCoreStore(core), outcomes.BindCore(core)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := proposals.BindCore(ctx, core); err != nil {
		t.Fatal(err)
	}
	status := a.status()
	var batch []orderbook.OrderJournalEvent
	flush := func() {
		if err := journal.AppendAll(batch); err != nil {
			t.Fatal(err)
		}
		batch = batch[:0]
	}
	for i := range agedOrders {
		o := agedOrder{at: a.agedOrderAt(i), id: agedFirstOrderID + i, perm: agedFirstPermID + i, end: agedOrderEnd(i),
			note: "preview token minted with broker WhatIf acceptance; no broker order was placed"}
		action := rpc.OrderActionBuy
		if i%2 == 1 {
			action = rpc.OrderActionSell
		}
		if i == agedDamageOrder {
			o.note = agedDamageMark
		}
		o.draft = agedDraft(agedOrderRef(i), action, 1+i%7, 100+float64(i%400)/10)
		forProposal := i%agedProposalEvery == 0
		if forProposal {
			o.draft.Source = orderbook.SourceProposals
		}
		events := o.events(status)
		if i == agedOrders-1 {
			batch = append(batch, events[:2]...)
			flush()
			head, err := core.AuthorityHead(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := journal.StagePreTransmit("", head.AuthorityEpoch, head.SignerGeneration, o.id, corestore.ActionPlace, corestore.OriginAgentCLI, events[2:3]); err != nil {
				t.Fatal(err)
			}
			events = events[3:]
		}
		batch = append(batch, events...)
		if len(batch) >= 1000 {
			flush()
		}
		if !forProposal {
			continue
		}
		proposal := agedProposal(i%agedOutcomesADay, o.at)
		proposal.Key = "aged_sent:" + o.draft.OrderRef
		submitted := proposallog.EventFor("submitted", proposal, o.at, "tok-"+o.draft.OrderRef, o.draft.OrderRef, "proposal submitted")
		submitted.AccountID, submitted.AccountMode = status.Account, status.Mode
		if err := errors.Join(proposals.AppendEvent(submitted), outcomes.AppendMark(proposallog.FilledMark(events[len(events)-1], submitted, o.at))); err != nil {
			t.Fatal(err)
		}
	}
	for _, b := range broker {
		o := agedOrder{at: b.Placed.UTC(), id: b.OrderID, perm: b.PermID, end: b.Status,
			draft: agedDraft(b.OrderRef, b.Action, int(b.Quantity), b.LimitPrice)}
		batch = append(batch, o.events(status)...)
	}
	flush()
}

// ---- proposals ----

// agedProposal is a protection row as the engine served one.
func agedProposal(i int, at time.Time) rpc.TradeProposal {
	mark := func(version, what string) rpc.Fingerprint {
		return rpc.Fingerprint{Version: version, Key: stateio.OpaqueIdentity("aged", what, at.Format(time.RFC3339), fmt.Sprint(i))}
	}
	return rpc.TradeProposal{
		Key: fmt.Sprintf("aged_stop:%04d", i), Revision: mark("", "revision").Key, Bucket: rpc.TradeProposalBucketTrailingStop,
		Symbol: "SYNB", SecType: "STK", Action: rpc.OrderActionSell, Quantity: 1 + i, LimitPrice: new(100 + float64(i)),
		PolicyID: "protection-mvp", PolicyVersion: 1, PolicyFingerprint: mark("protection-policy-fp-v1", "policy"),
		SourceFingerprints: rpc.TradeProposalSourceFingerprints{
			Account: new(mark("account-fp-v1", "account")), Positions: new(mark("positions-fp-v1", "positions")),
			Rulebook: new(mark("rulebook-fp-v8", "rulebook")), Regime: new(mark("regime-fp-v2", "regime")),
		},
	}
}

// writeOutcomes marks each day's proposals through the outcome store, one
// commit a mark, as the engine does.
func (a *agedStore) writeOutcomes(core *corestore.Store) {
	a.t.Helper()
	outcomes := proposallog.NewOutcomes(time.Now)
	if err := outcomes.BindCore(core); err != nil {
		a.t.Fatal(err)
	}
	for day := range agedOutcomeDays {
		at := a.end.AddDate(0, 0, day-agedOutcomeDays).Add(15 * time.Hour)
		for i := range agedOutcomesADay {
			if err := outcomes.AppendMark(proposallog.DailyMark(agedProposal(i, at), at)); err != nil {
				a.t.Fatal(err)
			}
		}
	}
}

// ---- decisions ----

// agedRegime is a complete regime snapshot at a stage.
func agedRegime(at time.Time, stage string) *rpc.RegimeSnapshotResult {
	snapshot := regimeSnapshotCacheFixture(at, "aged")
	snapshot.Lifecycle.Stage = stage
	snapshot.Fingerprint = rpc.BuildRegimeFingerprint(snapshot)
	return snapshot
}

// writeDecisions writes a year of regime and stress decisions and rule
// transitions. The stress journal writes its own. The regime's writer reads
// the whole history for each publication, so a year of them would take hours:
// all decisions but the last are appended here as BuildDecisionLine renders
// them, under the key and the revision a publication has, and the last goes
// through the journal with the projections, the marker and the receipt a
// daemon leaves. Rule transitions are read by this version but no longer
// written, so they are the payload type its reader decodes.
func (a *agedStore) writeDecisions(core *corestore.Store) {
	t, ctx := a.t, a.t.Context()
	t.Helper()
	var inputs []corestore.EventInput
	flush := func() {
		if len(inputs) == 0 {
			return
		}
		if _, err := core.AppendEvents(ctx, inputs); err != nil {
			t.Fatal(err)
		}
		inputs = inputs[:0]
	}
	add := func(input corestore.EventInput) {
		input.ScopeKey, input.Action, input.Origin = stateio.DaemonStateScope, stateio.CoreEventActionRecord, stateio.CoreEventOriginDaemon
		inputs = append(inputs, input)
		if len(inputs) == 1000 {
			flush()
		}
	}
	stages := []string{rpc.LifecycleQuiet, rpc.LifecycleEarlyWarning}
	stressJournal := &stressDecisionJournal{core: core}
	for i := range agedDecisions {
		at := a.end.Add(-agedYear + time.Duration(i)*agedEvery(agedDecisions))
		snapshot := agedRegime(at, stages[i%len(stages)])
		decided := stress.ComputeStress(rpc.StressInput{Now: at, Regime: *snapshot, Account: rpc.AccountResult{AccountID: SimulatorAccount, BaseCurrency: "USD", NetLiquidation: 105_000, AsOf: at}})
		if err := stressJournal.append(at, SimulatorAccount, "live", &decided); err != nil {
			t.Fatal(err)
		}
		if i == agedDecisions-1 {
			break
		}
		revision := int64(i + 1)
		line := regimecore.BuildDecisionLine(at, snapshot, regimecore.SnapshotPublication{Revision: revision, PublishedAt: at, Fingerprint: snapshot.Fingerprint})
		payload, err := json.Marshal(line)
		if err != nil {
			t.Fatal(err)
		}
		var indicators []corestore.RegimeIndicatorProjection
		for _, indicator := range regimecore.StreakIndicators {
			v := line.Indicators[indicator.Key()]
			row := corestore.RegimeIndicatorProjection{Indicator: indicator.Key(), Status: v.Status, Band: v.Band, Value: v.Value, Depth: v.Depth,
				Freshness: v.Freshness, Eligible: v.Eligible, Latched: v.Latched, ThresholdsLabel: v.ThresholdsLabel}
			if v.StreakSessions != 0 {
				row.StreakSessions = new(int64(v.StreakSessions))
			}
			indicators = append(indicators, row)
		}
		key := regimeDecisionTestKey(revision)
		add(corestore.EventInput{EventKey: key, Type: regimecore.DecisionEventType, OccurredAt: at, PayloadJSON: payload,
			Projection: corestore.EventProjection{RegimeDecision: &corestore.RegimeDecisionProjection{DecisionKey: key, Stage: line.Stage, Severity: line.Severity,
				Readiness: line.Readiness, Confidence: line.Confidence, Verdict: line.Verdict, Fingerprint: line.Fingerprint, Indicators: indicators}}})
	}
	for i := range agedRuleTransitions {
		at := a.end.Add(-agedYear + time.Duration(i)*agedEvery(agedRuleTransitions))
		line := sqliteRuleTransitionLine{At: at, Rule: fmt.Sprintf("aged_rule_%02d", i%20), Status: "watch", Was: "pass", Evidence: agedRuleEvidence(i),
			PolicyID: "rulebook", PolicyVersion: 1, PolicyFingerprint: stateio.OpaqueIdentity("aged", "rulebook")}
		payload, err := json.Marshal(line)
		if err != nil {
			t.Fatal(err)
		}
		add(corestore.EventInput{EventKey: stateio.CoreEventKey(coreEventRuleTransition, at, payload, i), Type: coreEventRuleTransition, OccurredAt: at, PayloadJSON: payload,
			Projection: corestore.EventProjection{RuleTransition: &corestore.RuleTransitionProjection{RuleID: line.Rule, Status: line.Status, PreviousStatus: line.Was,
				PolicyID: line.PolicyID, PolicyFingerprint: line.PolicyFingerprint, PolicyVersion: new(int64(line.PolicyVersion))}}})
	}
	flush()
	a.publishLastRegime(core, agedRegime(a.end, rpc.LifecycleQuiet))
}

func agedRuleEvidence(i int) string { return fmt.Sprintf("aged evidence %04d", i) }

// publishLastRegime stores the snapshot at the revision after the aged
// decisions, with the projections a daemon leaves behind it. The document's
// earlier revisions held snapshots no one can read any more, so what they
// held does not matter: only their count does.
func (a *agedStore) publishLastRegime(core *corestore.Store, snapshot *rpc.RegimeSnapshotResult) {
	t, ctx := a.t, a.t.Context()
	t.Helper()
	raw, _, err := regimecore.EncodeSnapshotDocument(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	save := func(kind string, revision int64, doc []byte) corestore.StateDocument {
		saved, err := core.CompareAndSwapStateDocument(ctx, corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: kind, ExpectedRevision: revision, JSON: doc})
		if err != nil {
			t.Fatalf("save %s at revision %d: %v", kind, revision+1, err)
		}
		return saved
	}
	for revision := range int64(agedDecisions - 1) {
		save(regimecore.SnapshotStateKind, revision, []byte(`{}`))
	}
	saved := save(regimecore.SnapshotStateKind, int64(agedDecisions-1), raw)
	publication := regimecore.SnapshotPublication{Revision: saved.Revision, PublishedAt: saved.UpdatedAt.UTC(), Fingerprint: snapshot.Fingerprint}
	projectionRecoverySeedStreakStore(t, core, publication, nil)
	stage, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, stateKindRulesRegimeStage)
	if err != nil || !ok {
		t.Fatalf("the fresh store has no rule stage: %v", err)
	}
	// The stage was calm at the publication before, whose decision is the last
	// one writeDecisions appended.
	calmAt := a.end.Add(-agedYear + time.Duration(agedDecisions-2)*agedEvery(agedDecisions))
	calm := rulesRegimeStageState{Version: rulesRegimeStageStateVer, Bucket: risk.RegimeBucketCalm, Stage: rpc.LifecycleQuiet, AsOf: calmAt,
		publication: regimecore.SnapshotPublication{Revision: publication.Revision - 1, PublishedAt: calmAt, Fingerprint: agedRegime(calmAt, rpc.LifecycleQuiet).Fingerprint}}
	state, err := json.Marshal(projectedRulesRegimeStageState(calm, snapshot, publication))
	if err != nil {
		t.Fatal(err)
	}
	save(stateKindRulesRegimeStage, stage.Revision, state)
	if err := errors.Join(
		regimecore.SeedDecisionForTest(ctx, core, snapshot, publication, regimecore.DecisionEventRecorded),
		regimecore.RecordProjectionReceiptForTest(ctx, core, publication, regimecore.DecisionEventRecorded)); err != nil {
		t.Fatal(err)
	}
}

// ---- alerts ----

// writeAlerts has the alert producer see orders in conflict and then resolved,
// in rounds over the year: each leaves a recovered alert. The registry keeps
// at most 256 of those, so the rounds stay below that and the running daemon
// has room for its own.
func (a *agedStore) writeAlerts(core *corestore.Store) {
	t, ctx := a.t, a.t.Context()
	t.Helper()
	registry, err := alertshadow.NewEpisodeRegistry(ctx, core)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := alertshadow.NewBrokerScope(a.scope())
	if err != nil {
		t.Fatal(err)
	}
	producer := alertshadow.NewComposer(registry)
	var now time.Time
	producer.SetNowForTest(func() time.Time { return now })
	observe := func(orders []rpc.OrderView) {
		now = now.Add(time.Minute)
		if _, err := producer.ObserveOrderIntegrity(ctx, scope, alertshadow.OrderIntegrityInput{AsOf: now, EvidenceAsOf: now,
			Status: alertshadow.OrderIntegrityHealthCurrent, Scope: a.scope(), Orders: orders}); err != nil {
			t.Fatal(err)
		}
	}
	for round := range agedAlertRounds {
		now = a.end.Add(-agedYear + time.Duration(round)*agedEvery(agedAlertRounds+1))
		var orders []rpc.OrderView
		for i := range agedAlertsARound {
			orders = append(orders, rpc.OrderView{OrderRef: fmt.Sprintf("canary-aged-alert-%02d-%02d", round, i), Endpoint: a.status().Endpoint, ClientID: 15,
				Account: SimulatorAccount, Mode: "live", Open: true, Remaining: 1, ReconciliationKind: rpc.OrderReconciliationKindShortEntryFull,
				ReconciliationSeverity: rpc.OrderReconciliationSeverityCritical, BrokerTruthAsOf: now})
		}
		observe(orders) // seen once
		observe(orders) // confirmed: the alerts open
		observe(nil)    // resolved: they recover
	}
}

// ---- Flex reports ----

// writeStatements keeps one report a business day, each covering the month
// before it, so a trade stands in some twenty reports as it does in real
// ones. The product names, checks and writes the files (flexstatements.Retain).
func (a *agedStore) writeStatements() {
	t := a.t
	t.Helper()
	var days []time.Time
	for day := a.end; len(days) < agedStatements+agedStatementDays; day = day.AddDate(0, 0, -1) {
		if wd := day.Weekday(); wd != time.Saturday && wd != time.Sunday {
			days = append(days, day)
		}
	}
	slices.Reverse(days)
	none := func(context.Context) ([]flexstmt.Statement, []string, error) { return nil, nil, nil }
	for i := range agedStatements {
		raw := agedFlexReport(days, i+1, i+1+agedStatementDays)
		if _, err := flexstatements.Retain(t.Context(), raw, flexstatements.Selection{}, false, none); err != nil {
			t.Fatal(err)
		}
	}
}

// agedFlexReport renders the report over days[from:to], in the attributes the
// parser reads (cmd/canary-sim's showcase report has the same). A day's rows
// are the same in every report that covers it.
func agedFlexReport(days []time.Time, from, to int) []byte {
	const layout = "20060102"
	var trades, equity, rates bytes.Buffer
	for n := from; n < to; n++ {
		day := days[n].Format(layout)
		for i := range 4 {
			side, open, sign := "BUY", "O", -1.0
			if i%2 == 1 {
				side, open, sign = "SELL", "C", 1
			}
			price, realized := 110+float64(n%20)+float64(i)/4, 0.0
			if open == "C" {
				realized = 0.25*5 - 2
			}
			fmt.Fprintf(&trades, `<Trade accountId=%q assetCategory="STK" currency="USD" fxRateToBase="1" symbol="SYNB" conid="900002" underlyingConid="0" underlyingSymbol="" multiplier="1" tradeID="t-%[2]d-%[3]d" ibOrderID="o-%[2]d-%[3]d" ibExecID="e-%[2]d-%[3]d" transactionID="x-%[2]d-%[3]d" dateTime="%[4]s;15%02[3]d00" tradeDate="%[4]s" tradeTime="15%02[3]d00" buySell="%[5]s" quantity="5" tradePrice="%.2[6]f" proceeds="%.2[7]f" ibCommission="-1" ibCommissionCurrency="USD" taxes="0" openCloseIndicator="%[8]s" cost="%.2[9]f" fifoPnlRealized="%.2[10]f" mtmPnl="0" closePrice="%.2[6]f" netCash="%.2[11]f" levelOfDetail="EXECUTION" />`+"\n",
				SimulatorAccount, n, i, day, side, price, sign*5*price, open, 5*price+1, realized, sign*5*price-1)
		}
		fmt.Fprintf(&equity, `<EquitySummaryByReportDateInBase reportDate="%s" total="%d"/>`, day, agedEquity(n))
		fmt.Fprintf(&rates, `<ConversionRate dateTime="%[1]s;000000" fromCurrency="USD" toCurrency="USD" rate="1" /><ConversionRate dateTime="%[1]s;000000" fromCurrency="HKD" toCurrency="USD" rate="0.1282" />`, day)
	}
	last := days[to-1]
	return fmt.Appendf(nil, `<FlexQueryResponse><FlexStatements><FlexStatement accountId=%q fromDate="%s" toDate="%s" whenGenerated="%s;010000">
<Trades>
%s</Trades>
<SecuritiesInfo><SecurityInfo assetCategory="STK" currency="USD" symbol="SYNB" description="SYNTHETIC B CORP" conid="900002" underlyingConid="0" underlyingSymbol="" multiplier="1" strike="0" expiry="" putCall="" listingExchange="NYSE" /></SecuritiesInfo>
<OpenPositions></OpenPositions>
<OptionEAE></OptionEAE>
<CorporateActions></CorporateActions>
<Transfers></Transfers>
<CashTransactions><CashTransaction transactionID="d-%d" type="Dividends" currency="USD" fxRateToBase="1" amount="5" dateTime="%s;120000" settleDate="%s" description="Synthetic dividend distribution" /></CashTransactions>
<EquitySummaryInBase>%s</EquitySummaryInBase>
<ConversionRates>%s</ConversionRates>
</FlexStatement></FlexStatements></FlexQueryResponse>
`, SimulatorAccount, days[from].Format(layout), last.Format(layout), last.AddDate(0, 0, 1).Format(layout), trades.Bytes(),
		to-1, last.Format(layout), last.Format(layout), equity.Bytes(), rates.Bytes())
}

// agedEquity is the account's value on business day n of the statements. It
// ends near the default book's.
func agedEquity(n int) int { return 105_000 - 20*(agedStatements+agedStatementDays-n) }

// statementFiles are the kept reports: each path with the file's size, time
// and digest.
func (a *agedStore) statementFiles() map[string]string {
	a.t.Helper()
	dir, err := flexstatements.Dir()
	if err != nil {
		a.t.Fatal(err)
	}
	paths, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil {
		a.t.Fatal(err)
	}
	out := map[string]string{}
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			a.t.Fatal(err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			a.t.Fatal(err)
		}
		out[path] = fmt.Sprintf("%d bytes of %s, %x", info.Size(), info.ModTime().Format(time.RFC3339Nano), sha256.Sum256(raw))
	}
	return out
}

// ---- what a store holds ----

// agedStream is how many rows of one kind a store holds, and their digest.
type agedStream struct {
	rows   int
	bytes  int64
	digest [sha256.Size]byte
}

// agedContents is what a store holds of the aged records, by kind.
type agedContents map[string]agedStream

func (c agedContents) String() string {
	var parts []string
	for kind, stream := range c {
		parts = append(parts, fmt.Sprintf("%s %d rows (%d KB)", kind, stream.rows, stream.bytes>>10))
	}
	slices.Sort(parts)
	return strings.Join(parts, ", ")
}

// agedDaemonEvents are the event kinds of the daemon's own scope that an aged
// store has.
var agedDaemonEvents = []string{regimecore.DecisionEventType, coreEventStressDecision, coreEventRuleTransition, "proposal_outcome", "trade_proposal_event"}

// agedContentsOf reads every aged record back through the store's typed reads:
// the events up to seq, the statements, and the alerts that recovered before
// the last day.
func agedContentsOf(t *testing.T, core *corestore.Store, seq int64) agedContents {
	t.Helper()
	ctx := t.Context()
	type counter struct {
		agedStream
		hash hash.Hash
	}
	counters := map[string]*counter{}
	add := func(kind string, parts ...any) {
		c := counters[kind]
		if c == nil {
			c = &counter{hash: sha256.New()}
			counters[kind] = c
		}
		c.rows++
		for _, part := range parts {
			n, _ := fmt.Fprintf(c.hash, "%s\x00", part)
			c.bytes += int64(n)
		}
	}
	for _, kind := range agedDaemonEvents {
		if err := stateio.EachEventPage(ctx, core, kind, stateio.EventPageSize, func(page []corestore.EventRecord) {
			for _, ev := range page {
				if ev.EventSeq <= seq {
					add(kind, ev.EventKey, ev.OccurredAt.Format(time.RFC3339Nano), ev.PayloadJSON)
				}
			}
		}); err != nil {
			t.Fatal(err)
		}
	}
	for after := int64(0); after < seq; {
		page, err := core.LoadOrderEvents(ctx, corestore.OrderQuery{AfterEventSeq: after, Limit: 2_000})
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for _, ev := range page {
			if ev.EventSeq <= seq {
				add("order_event", ev.EventKey, ev.RawJSON)
			}
		}
		after = page[len(page)-1].EventSeq
	}
	files, err := core.LoadStatementFiles(ctx, flexstatements.BaseScope)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		add("statement_file", file.FileKey, file.SHA256[:])
	}
	projection, err := core.LoadStatementProjectionSnapshot(ctx, flexstatements.BaseScope, flexstatements.MaxRows*25, flexstatements.MaxRows)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range projection.Records {
		add("statement_record", record.Kind, record.RecordKey, record.RawJSON)
	}
	for _, day := range projection.EquityDays {
		add("statement_equity_day", day.Day, day.EquityBaseText)
	}
	// An alert stands in the registry or, once nobody has observed it for a
	// week, among the settled ones. One that stood in both would count twice.
	type agedAlert struct {
		Key     string                `json:"occurrence_key"`
		State   rpc.AlertEpisodeState `json:"state"`
		Changed time.Time             `json:"state_changed_at"`
	}
	var alerts struct {
		Scopes []struct {
			Episodes []agedAlert `json:"episodes"`
		} `json:"scopes"`
		Episodes []agedAlert `json:"episodes"`
	}
	for _, kind := range []string{alertshadow.EpisodeRegistryStateKind, alertshadow.SettledEpisodesStateKind} {
		doc, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, kind)
		if err == nil && ok {
			err = json.Unmarshal(doc.JSON, &alerts)
		}
		if err != nil || !ok && kind == alertshadow.EpisodeRegistryStateKind {
			t.Fatalf("read %s: %t %v", kind, ok, err)
		}
	}
	for _, scope := range alerts.Scopes {
		alerts.Episodes = append(alerts.Episodes, scope.Episodes...)
	}
	slices.SortFunc(alerts.Episodes, func(a, b agedAlert) int { return strings.Compare(a.Key, b.Key) })
	for _, alert := range alerts.Episodes {
		if time.Since(alert.Changed) > 24*time.Hour {
			add("alert", alert.Key, alert.State, alert.Changed.Format(time.RFC3339Nano))
		}
	}
	out := agedContents{}
	for kind, c := range counters {
		c.hash.Sum(c.digest[:0])
		out[kind] = c.agedStream
	}
	return out
}

// requireIntact fails unless the store still holds every aged record as it was
// written.
func (a *agedStore) requireIntact(when string, core *corestore.Store) {
	a.t.Helper()
	now := agedContentsOf(a.t, core, a.seq)
	for kind, want := range a.before {
		if got := now[kind]; got != want {
			a.t.Errorf("%s: the aged %s rows changed: %d rows (%d bytes), were %d (%d bytes)", when, kind, got.rows, got.bytes, want.rows, want.bytes)
		}
	}
}
