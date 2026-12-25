// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	edgecore "github.com/osauer/canary/v5/internal/edge"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/scorecard"
)

func TestScorecardLedgerAppendsEachDecisionOnceAndReloads(t *testing.T) {
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	srv := &Server{coreStore: store}
	scope := scorecardLedgerScopePrefix + "scope_test"
	at := time.Date(2026, 1, 12, 15, 0, 0, 0, time.UTC)
	ledger := []scorecard.Decision{
		{ID: "decision_a", Sleeve: "owner", Underlying: "SYNA", UnderlyingConID: 1, ConID: 1, Symbol: "SYNA", Instrument: scorecard.InstrumentStock, Action: "open", Side: "buy", Sign: 1, Quantity: 10, ExecutedAt: at, ClusterKey: "owner:2026-W03"},
		{ID: "decision_b", Sleeve: "owner", Underlying: "SYNA", UnderlyingConID: 1, ConID: 1, Symbol: "SYNA", Instrument: scorecard.InstrumentStock, Action: "exit", Side: "sell", Sign: -1, Quantity: 10, ExecutedAt: at.AddDate(0, 0, 9), ClusterKey: "owner:2026-W04"},
	}
	known, err := srv.loadScorecardLedger(t.Context(), scope)
	if err != nil || len(known) != 0 {
		t.Fatalf("fresh ledger = %v, %v", known, err)
	}
	if err := srv.appendScorecardDecisions(t.Context(), scope, known, ledger); err != nil {
		t.Fatal(err)
	}
	reloaded, err := srv.loadScorecardLedger(t.Context(), scope)
	if err != nil || len(reloaded) != 2 || !reloaded["decision_a"] || !reloaded["decision_b"] {
		t.Fatalf("reloaded ledger = %v, %v", reloaded, err)
	}
	// A second pass with the same derivation appends nothing; a new
	// decision appends once.
	ledger = append(ledger, scorecard.Decision{ID: "decision_c", Sleeve: "owner", ConID: 2, UnderlyingConID: 2, Instrument: scorecard.InstrumentStock, ExecutedAt: at.AddDate(0, 0, 20)})
	if err := srv.appendScorecardDecisions(t.Context(), scope, reloaded, ledger); err != nil {
		t.Fatal(err)
	}
	rows, err := store.ListObservations(t.Context(), corestore.ObservationQuery{ScopeKey: scope, Source: scorecardSource, Kind: scorecardDecisionKind})
	if err != nil || len(rows) != 3 {
		t.Fatalf("observations = %d, %v", len(rows), err)
	}
	for _, row := range rows {
		if row.DecisionEligible {
			t.Fatalf("ledger row %d is decision-eligible", row.ID)
		}
	}
}

func TestScorecardReadBoundsToSleeveAndPage(t *testing.T) {
	t.Parallel()
	result := rpc.ScorecardResult{
		Sleeves:   []rpc.ScorecardSleeve{{Sleeve: "owner", Horizon: 10, Clusters: 3}, {Sleeve: "algo", Horizon: 10, Clusters: 1}},
		Decisions: []rpc.ScorecardDecision{{ID: "1", Sleeve: "owner"}, {ID: "2", Sleeve: "algo"}, {ID: "3", Sleeve: "owner"}, {ID: "4", Sleeve: "owner"}},
	}
	got, err := scorecardBoundResult(result, rpc.ScorecardReadParams{Sleeve: "owner", Limit: 2})
	if err != nil || len(got.Sleeves) != 1 || got.Sleeves[0].Clusters != 3 || got.DecisionsTotal != 3 || len(got.Decisions) != 2 || got.Decisions[1].ID != "3" {
		t.Fatalf("bound = %+v, %v", got, err)
	}
	if _, err := scorecardBoundResult(result, rpc.ScorecardReadParams{Sleeve: "nobody", Limit: 2}); err == nil {
		t.Fatal("unknown sleeve was accepted")
	}
	all, err := scorecardBoundResult(result, rpc.ScorecardReadParams{Limit: 50})
	if err != nil || len(all.Sleeves) != 2 || all.DecisionsTotal != 4 || len(all.Decisions) != 4 {
		t.Fatalf("unbounded = %+v, %v", all, err)
	}
}

func TestScorecardSleeveResolverTagsRuleOriginsNeverOwner(t *testing.T) {
	t.Parallel()
	events := []orderbook.OrderJournalEvent{
		{ExecID: "e-stop", OrderRef: "canary-stop-1", Origin: rpc.OrderOriginPairedDevice},
		{ExecID: "e-sweep", OrderRef: "canary-sweep-1", Origin: rpc.OrderOriginPairedDevice},
		{ExecID: "e-pre", OrderRef: "canary-pre-1", Origin: rpc.OrderOriginDaemonPreAuthorised},
		{ExecID: "e-daemon", OrderRef: "canary-d-1", TransmitOrigin: corestore.OriginDaemon},
		{ExecID: "e-hand", OrderRef: "canary-hand-1", Origin: rpc.OrderOriginHumanTTY},
	}
	proposals := []proposallog.Event{
		{Type: "submitted", OrderRef: "canary-stop-1", Bucket: rpc.TradeProposalBucketTrailingStop},
		{Type: "submitted", OrderRef: "canary-sweep-1", Bucket: rpc.TradeProposalBucketCashSweep},
		{Type: "previewed", OrderRef: "canary-hand-1", Bucket: rpc.TradeProposalBucketTrailingStop},
	}
	resolve := scorecardSleeveResolver(events, proposals)
	for _, tc := range []struct {
		exec       string
		wantSleeve string
		wantOrigin string
	}{
		{"e-stop", rpc.ScorecardSleeveRule, "proposal:trailing_stop"},
		{"e-sweep", rpc.ScorecardSleeveRule, "proposal:cash_sweep"},
		{"e-pre", rpc.ScorecardSleeveRule, "origin:" + rpc.OrderOriginDaemonPreAuthorised},
		{"e-daemon", rpc.ScorecardSleeveRule, "origin:daemon_internal"},
		{"e-hand", scorecard.SleeveOwner, ""},
		{"e-tws", scorecard.SleeveOwner, ""},
	} {
		got := resolve(edgecore.PositionChange{ExecutionIDs: []string{tc.exec}})
		if got.Name != tc.wantSleeve || got.Origin != tc.wantOrigin {
			t.Fatalf("%s resolved to %+v, want %s %q", tc.exec, got, tc.wantSleeve, tc.wantOrigin)
		}
	}
}

// The mandate's forced reduction is a rule's sale, never the owner's: a fill
// of a mandate_reduction row approved on the paired device counts as rule,
// as one the daemon placed under pre-authorisation does by its origin.
func TestScorecardSleeveResolverTagsMandateReductionAsRule(t *testing.T) {
	t.Parallel()
	if !scorecardRuleBucket(rpc.TradeProposalBucketMandateReduction) {
		t.Fatal("mandate_reduction is not a rule bucket")
	}
	events := []orderbook.OrderJournalEvent{
		{ExecID: "e-mandate", OrderRef: "canary-mandate-1", Origin: rpc.OrderOriginPairedDevice},
		{ExecID: "e-mandate-auto", OrderRef: "canary-mandate-2", Origin: rpc.OrderOriginDaemonPreAuthorised},
	}
	proposals := []proposallog.Event{
		{Type: "submitted", OrderRef: "canary-mandate-1", Bucket: rpc.TradeProposalBucketMandateReduction},
		{Type: "submitted", OrderRef: "canary-mandate-2", Bucket: rpc.TradeProposalBucketMandateReduction},
	}
	resolve := scorecardSleeveResolver(events, proposals)
	for _, exec := range []string{"e-mandate", "e-mandate-auto"} {
		got := resolve(edgecore.PositionChange{ExecutionIDs: []string{exec}})
		if got.Name != rpc.ScorecardSleeveRule || got.Origin != "proposal:"+rpc.TradeProposalBucketMandateReduction {
			t.Fatalf("%s resolved to %+v, want rule proposal:mandate_reduction", exec, got)
		}
	}
}

// TestScorecardSectorMapNamesOneFundPerSector: a name in the registry gets
// its sector fund once however many decisions it has; a name off the list
// and an index underlying get none.
func TestScorecardSectorMapNamesOneFundPerSector(t *testing.T) {
	t.Parallel()
	registry := map[string]string{"SYNA": "Information Technology", "SYNB": "Health Care"}
	sectorOf := func(symbol string) (string, bool) {
		sector, ok := registry[symbol]
		return sector, ok
	}
	ledger := []scorecard.Decision{
		{UnderlyingConID: 1, Underlying: "SYNA"}, {UnderlyingConID: 1, Underlying: "SYNA"}, {UnderlyingConID: 2, Underlying: "SYNB"},
		{UnderlyingConID: 3, Underlying: "SYNX"}, {UnderlyingConID: 4, Underlying: "SPY"}, {UnderlyingConID: 0, Underlying: "SYNA"},
	}
	funds, names := scorecardSectorMap(ledger, sectorOf)
	if len(funds) != 2 || funds[1] != "XLK" || funds[2] != "XLV" || names[1] != "Information Technology" || names[2] != "Health Care" {
		t.Fatalf("funds = %v names = %v", funds, names)
	}
}

// TestScorecardFillCostsMatchByExecutionIDThenByTime: a decision whose
// statement execution ids met retained records sums their half-spreads; one
// without such ids takes the retained fill on the same contract nearest in
// time within five minutes, and none further away; a record whose quote was
// unavailable carries its reason and no cost.
func TestScorecardFillCostsMatchByExecutionIDThenByTime(t *testing.T) {
	t.Parallel()
	s, _ := newFillQuoteTestServer(t, filepath.Join(t.TempDir(), "daemon.db"))
	at := fillQuoteTestAt
	quoted := func(execID string, conID int, execAt time.Time, price, mid float64, side string, qty float64) rpc.FillQuoteRecord {
		return rpc.FillQuoteRecord{Version: fillQuoteVersion, ExecID: execID, Source: rpc.FillQuoteSourceBroker, Seen: rpc.FillQuoteSeenPoll,
			Contract: rpc.ContractParams{ConID: conID, Symbol: "SYNX", SecType: "OPT", Currency: "USD", Multiplier: 100}, Side: side, Quantity: qty, Price: price, ExecTime: execAt, ObservedAt: execAt,
			Quote:        rpc.FillQuote{Status: rpc.FillQuoteQuoted, Bid: new(mid - 0.05), Ask: new(mid + 0.05), Mid: new(mid), DataType: rpc.MarketDataLive, QuoteAt: execAt.Add(2 * time.Second), GapMS: new(int64(2000))},
			BaseCurrency: "EUR", FXRate: new(0.9)}
	}
	for _, rec := range []rpc.FillQuoteRecord{
		quoted("e-1", 900001, at, 1.30, 1.25, rpc.OrderActionBuy, 2),
		quoted("e-2", 900001, at.Add(30*time.Second), 1.28, 1.25, rpc.OrderActionBuy, 1),
		quoted("e-3", 900002, at.Add(2*time.Minute), 10.40, 10.50, rpc.OrderActionSell, 100),
	} {
		if err := s.accounts.fillQuotes.append("DU1234567", rec); err != nil {
			t.Fatal(err)
		}
	}
	unavailable := quoted("e-4", 900003, at, 5, 5, rpc.OrderActionBuy, 1)
	unavailable.Quote = rpc.FillQuote{Status: rpc.FillQuoteUnavailable, Reason: "timeout"}
	if err := s.accounts.fillQuotes.append("DU1234567", unavailable); err != nil {
		t.Fatal(err)
	}
	ledger := []scorecard.Decision{
		{ID: "by-exec", ConID: 900001, ExecutedAt: at, Lineage: scorecard.Lineage{ExecutionIDs: []string{"e-1", "e-2", "e-missing"}}},
		{ID: "by-time", ConID: 900002, ExecutedAt: at.Add(4 * time.Minute), Lineage: scorecard.Lineage{ExecutionIDs: []string{"statement-only"}}},
		{ID: "too-far", ConID: 900002, ExecutedAt: at.Add(20 * time.Minute)},
		{ID: "unquoted", ConID: 900003, ExecutedAt: at, Lineage: scorecard.Lineage{ExecutionIDs: []string{"e-4"}}},
	}
	costs := s.scorecardFillCosts(ledger)
	byExec := costs["by-exec"]
	// (1.30 − 1.25) × 2 × 100 + (1.28 − 1.25) × 1 × 100 = 13 USD, 11.70 EUR;
	// 400 bp and 240 bp weighted 2:1.
	if byExec.Match != "exec_id" || byExec.Fills != 3 || byExec.Quoted != 2 || byExec.HalfSpread == nil || math.Abs(*byExec.HalfSpread-13) > 1e-9 || byExec.HalfSpreadBase == nil || math.Abs(*byExec.HalfSpreadBase-11.7) > 1e-9 || byExec.Currency != "USD" || byExec.Bp == nil || math.Abs(*byExec.Bp-1040.0/3) > 1e-6 || byExec.GapMS == nil || *byExec.GapMS != 2000 || byExec.Reason != "" {
		t.Fatalf("by exec id = %+v (half %v base %v bp %v)", byExec, derefFloat(byExec.HalfSpread), derefFloat(byExec.HalfSpreadBase), derefFloat(byExec.Bp))
	}
	byTime := costs["by-time"]
	// A sell of 100 contracts at 10.40 against a mid of 10.50 pays
	// 0.10 × 100 × 100 = 1,000 USD.
	if byTime.Match != "time" || byTime.Fills != 1 || byTime.Quoted != 1 || byTime.HalfSpread == nil || math.Abs(*byTime.HalfSpread-1000) > 1e-9 {
		t.Fatalf("by time = %+v", byTime)
	}
	if _, ok := costs["too-far"]; ok {
		t.Fatal("a fill twenty minutes from the retained one was matched")
	}
	unq := costs["unquoted"]
	if unq.Quoted != 0 || unq.HalfSpread != nil || unq.Reason != "timeout" {
		t.Fatalf("unquoted = %+v", unq)
	}
}

// TestScorecardFillCostsMeetTheStatementClockInItsZone: the statement writes
// its trade time on the broker's Eastern clock (11:30:00) while the retained
// record keeps the true instant (15:30:20 UTC, twenty seconds later). The
// ledger built from that statement must meet the record within the
// five-minute tolerance; read as UTC it would miss by four hours and the
// decision would be called execution_not_observed.
func TestScorecardFillCostsMeetTheStatementClockInItsZone(t *testing.T) {
	t.Parallel()
	s, _ := newFillQuoteTestServer(t, filepath.Join(t.TempDir(), "daemon.db"))
	xml := `<FlexQueryResponse><FlexStatements><FlexStatement accountId="DU1234567" fromDate="20261019" toDate="20261019" whenGenerated="20261020;010203">
<Trades><Trade accountId="DU1234567" assetCategory="STK" currency="USD" fxRateToBase="0.9" symbol="SYNX" conid="900002" tradeID="t1" ibOrderID="o1" ibExecID="statement-only" dateTime="20261019;113000" tradeDate="20261019" buySell="BUY" quantity="100" tradePrice="10.40" multiplier="1" ibCommission="-1" taxes="0" openCloseIndicator="O" levelOfDetail="EXECUTION" /></Trades>
<EquitySummaryInBase><EquitySummaryByReportDateInBase reportDate="20261019" total="10000"/></EquitySummaryInBase>
</FlexStatement></FlexStatements></FlexQueryResponse>`
	statements, err := flexstmt.Parse([]byte(xml))
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := edgecore.PositionChanges(statements, "EUR")
	if err != nil {
		t.Fatal(err)
	}
	ledger, _ := scorecard.BuildLedger(evidence, nil)
	if len(ledger) != 1 {
		t.Fatalf("ledger = %+v", ledger)
	}
	instant := time.Date(2026, 10, 19, 15, 30, 20, 0, time.UTC)
	rec := rpc.FillQuoteRecord{Version: fillQuoteVersion, ExecID: "seen-by-poll", Source: rpc.FillQuoteSourceBroker, Seen: rpc.FillQuoteSeenPoll,
		Contract: rpc.ContractParams{ConID: 900002, Symbol: "SYNX", SecType: "STK", Currency: "USD"}, Side: rpc.OrderActionBuy, Quantity: 100, Price: 10.40, ExecTime: instant, ObservedAt: instant,
		Quote:        rpc.FillQuote{Status: rpc.FillQuoteQuoted, Bid: new(10.30), Ask: new(10.40), Mid: new(10.35), DataType: rpc.MarketDataLive, QuoteAt: instant.Add(2 * time.Second), GapMS: new(int64(2000))},
		BaseCurrency: "EUR", FXRate: new(0.9)}
	if err := s.accounts.fillQuotes.append("DU1234567", rec); err != nil {
		t.Fatal(err)
	}
	cost, ok := s.scorecardFillCosts(ledger)[ledger[0].ID]
	if !ok || cost.Match != "time" || cost.Quoted != 1 || cost.HalfSpread == nil || math.Abs(*cost.HalfSpread-5) > 1e-9 {
		t.Fatalf("statement fill at 11:30 Eastern did not meet the record at 15:30:20Z: %+v (ledger executed at %s)", cost, ledger[0].ExecutedAt)
	}
}

// TestScorecardFillCostsBindARecordOnce: a record a decision claimed by
// execution id is not also the nearest-in-time stand-in for a second
// decision on the same contract minutes later; that decision stays without
// a cost, whichever order the ledger lists them in.
func TestScorecardFillCostsBindARecordOnce(t *testing.T) {
	t.Parallel()
	s, _ := newFillQuoteTestServer(t, filepath.Join(t.TempDir(), "daemon.db"))
	at := fillQuoteTestAt
	rec := rpc.FillQuoteRecord{Version: fillQuoteVersion, ExecID: "e-1", Source: rpc.FillQuoteSourceBroker, Seen: rpc.FillQuoteSeenPoll,
		Contract: rpc.ContractParams{ConID: 900001, Symbol: "SYNX", SecType: "OPT", Currency: "USD", Multiplier: 100}, Side: rpc.OrderActionBuy, Quantity: 2, Price: 1.30, ExecTime: at, ObservedAt: at,
		Quote:        rpc.FillQuote{Status: rpc.FillQuoteQuoted, Bid: new(1.20), Ask: new(1.30), Mid: new(1.25), DataType: rpc.MarketDataLive, QuoteAt: at.Add(2 * time.Second), GapMS: new(int64(2000))},
		BaseCurrency: "EUR", FXRate: new(0.9)}
	if err := s.accounts.fillQuotes.append("DU1234567", rec); err != nil {
		t.Fatal(err)
	}
	claimed := scorecard.Decision{ID: "by-exec", ConID: 900001, ExecutedAt: at.Add(2 * time.Minute), Lineage: scorecard.Lineage{ExecutionIDs: []string{"e-1"}}}
	later := scorecard.Decision{ID: "statement-only", ConID: 900001, ExecutedAt: at.Add(time.Minute), Lineage: scorecard.Lineage{ExecutionIDs: []string{"not-retained"}}}
	for _, ledger := range [][]scorecard.Decision{{claimed, later}, {later, claimed}} {
		costs := s.scorecardFillCosts(ledger)
		if got := costs["by-exec"]; got.Match != "exec_id" || got.Quoted != 1 {
			t.Fatalf("exec-id match = %+v", got)
		}
		if got, ok := costs["statement-only"]; ok {
			t.Fatalf("the record bound twice: %+v", got)
		}
	}
}
