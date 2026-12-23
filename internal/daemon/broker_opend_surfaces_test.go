// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/daemon/markettape"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/futu"
	"github.com/osauer/canary/v5/pkg/futu/futusim"
)

// Health carries OpenD's own state and what the broker does not serve; the verdict
// does not degrade for the gap.
func TestOpenDHealthCarriesItsOwnRows(t *testing.T) {
	sim := futusim.Start(t, futusim.Options{})
	srv, stop := startOpenDServer(t, sim, opendTestAccount)
	defer stop()
	waitOpenDReady(t, srv)
	sim.PushQuoteRights(3, 2)
	h := srv.statusHealthSnapshot()
	o := h.OpenD
	if o == nil || o.ProgramStatus != "Ready" || o.ServerVersion != int(futu.MinServerVersion) || o.MinServerVersion != int(futu.MinServerVersion) ||
		!o.QuoteLoggedIn || !o.TradeLoggedIn || o.Environment != "simulate" || o.ConnID == 0 || len(o.Markets) != 3 || len(o.NotServed) == 0 {
		t.Fatalf("OpenD block %+v", o)
	}
	if h.GatewayAPI != nil {
		t.Fatal("the TWS API row survives under OpenD")
	}
	caps := h.Trading.BrokerCapabilities
	if caps == nil || caps.Broker != "opend" || caps.Preview != rpc.BrokerPreviewMaxQuantity || caps.Edge || caps.Reconciliation {
		t.Fatalf("capabilities %+v", caps)
	}
}

func TestIBKRCapabilitiesReadWhatIf(t *testing.T) {
	caps := newTestServer(t).brokerCapabilities()
	if caps.Broker != "ibkr" || caps.Preview != rpc.BrokerPreviewWhatIf || !caps.Edge || !caps.Reconciliation || caps.Statements != "flex" {
		t.Fatalf("capabilities %+v", caps)
	}
}

// Data health never reports an IBKR-only source as stale under OpenD, and such a
// source never counts against the summary.
func TestOpenDDataHealthMarksIBKROnlySourcesNotApplicable(t *testing.T) {
	sim := futusim.Start(t, futusim.Options{})
	srv, stop := startOpenDServer(t, sim, opendTestAccount)
	defer stop()
	waitOpenDReady(t, srv)
	report, err := srv.handleDataHealth(rpc.DataHealthParams{Limit: 64})
	if err != nil {
		t.Fatal(err)
	}
	var notApplicable, connection int
	for offset := 0; ; {
		page, err := srv.handleDataHealth(rpc.DataHealthParams{Limit: 64, Offset: offset, Revision: report.Revision})
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range page.Sources {
			if dataHealthIBKROnly(row.ID) {
				if row.State != rpc.SourceStatusNotApplicable || row.Required {
					t.Errorf("%s: state %s required %v", row.ID, row.State, row.Required)
				}
				notApplicable++
			}
			if row.ID == "broker_connection" {
				connection++
				if row.Provider != "OpenD" || row.State != "current" {
					t.Errorf("connection row %+v", row)
				}
			}
			if row.Provider == "IBKR" && row.State != rpc.SourceStatusNotApplicable {
				t.Errorf("%s still names IBKR as its provider: %+v", row.ID, row)
			}
		}
		if page.NextOffset == nil {
			break
		}
		offset = *page.NextOffset
	}
	if notApplicable == 0 || connection != 1 {
		t.Fatalf("not applicable %d, connection rows %d", notApplicable, connection)
	}
	for _, concern := range report.Concerns {
		if dataHealthIBKROnly(concern.SourceID) {
			t.Errorf("an IBKR-only source raised a concern: %+v", concern)
		}
	}
}

// These read the IBKR connector. With an OpenD session up they used to answer
// gateway_unavailable, and the CLI told the reader to start IB Gateway.
func TestMethodsOnTheIBKRConnectorAreNotServedWhileOpenDIsUp(t *testing.T) {
	sim := futusim.Start(t, futusim.Options{})
	srv, stop := startOpenDServer(t, sim, opendTestAccount)
	defer stop()
	waitOpenDReady(t, srv)
	for _, method := range []string{
		rpc.MethodPortfolioSnapshot, rpc.MethodMarketTape, rpc.MethodMarketRead, rpc.MethodTechnical,
		rpc.MethodChainFetch, rpc.MethodChainExpiries, rpc.MethodGammaZeroSPX, rpc.MethodCoreResolve,
	} {
		res := dispatchRaw(t, srv, method, `{"symbol":"AAPL"}`)
		if res.Ok || res.Error.Code != rpc.CodeNotApplicable {
			t.Errorf("%s with the session up: %+v", method, res)
		}
	}
	if got := srv.brokerLinkBlockerCode(); got != brokerWritesNotServedCode {
		t.Errorf("readiness code with the session up: %s", got)
	}
	sim.Close()
	deadline := time.Now().Add(5 * time.Second)
	for srv.opendBroker.opend.Connector().IsReady() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := srv.brokerLinkBlockerCode(); got != "gateway_unavailable" {
		t.Errorf("readiness code with the session down: %s", got)
	}
}

// The tape joins on IBKR contract ids, so collecting it under OpenD would spend
// history quota and warn on every pass. It does not start. The collector
// decides during Start, before the daemon serves, and a collector that starts
// first marks its archive as collecting; under OpenD the archive stays not
// started. The regime's own refresh does draw OpenD history meanwhile, and
// that is not the tape's.
func TestMarketTapeCollectionDoesNotStartUnderOpenD(t *testing.T) {
	sim := futusim.Start(t, futusim.Options{})
	srv, stop := startOpenDServer(t, sim, opendTestAccount)
	defer stop()
	waitOpenDReady(t, srv)
	if srv.coreStore == nil {
		t.Fatal("no core store: the collector would stay off for that reason alone")
	}
	refreshRegimeFromOpenD(t, srv, sim)

	status, err := markettape.ReadArchiveStatus(t.Context(), srv.coreStore)
	if err != nil {
		t.Fatal(err)
	}
	if status.Status != "not_started" {
		t.Errorf("tape archive under OpenD: %+v, want not started", status)
	}
	if srv.marketCaches.marketTapeCollecting.Load() {
		t.Error("a tape collection pass is running under OpenD")
	}
}

// refreshRegimeFromOpenD runs one regime acquisition now, as the daemon's
// background refresh does, so a test sees the regime's OpenD requests whatever
// the loop's timing. It fails unless the acquisition drew OpenD history.
func refreshRegimeFromOpenD(t *testing.T, srv *Server, sim *futusim.Server) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, _, _, err := srv.acquireRegimeSnapshot(ctx); err != nil {
		t.Fatalf("regime acquisition under OpenD: %v", err)
	}
	if used, _, drawn := sim.Book().HistoryUsage(); used == 0 {
		t.Fatalf("the regime acquisition drew no OpenD history: %v", drawn)
	}
}

// The WSH feed comes through the IBKR connector, so OpenD never tries it.
func TestOpenDHasNoWSHEarningsProvider(t *testing.T) {
	sim := futusim.Start(t, futusim.Options{})
	srv, stop := startOpenDServer(t, sim, opendTestAccount)
	defer stop()
	if srv.earningsState.earnings.HasSecondaryProvider() {
		t.Errorf("provider %q installed under OpenD", srv.earningsState.earnings.SecondaryProvider())
	}
}

// The borrow sources are off for this broker, not unknown.
func TestBorrowSourcesReadAsIBKROnlyUnderOpenD(t *testing.T) {
	c := &marketEventCache{noIBKRHosts: true, now: time.Now}
	_, fee, err := c.loadBorrowFees(context.Background())
	if err != nil || fee.Status != rpc.SourceStatusNotApplicable {
		t.Errorf("borrow fee: %+v %v", fee, err)
	}
	inventory := c.borrowInventory(context.Background(), nil, nil, nil, nil, time.Now(), nil)
	if inventory.Status != rpc.SourceStatusNotApplicable {
		t.Errorf("borrow inventory: %+v", inventory)
	}
}

// The IBKR-only methods answer a typed not_applicable under OpenD, not an error of
// any other kind; the same request under IBKR reaches its handler.
func TestIBKROnlyMethodsAnswerNotApplicable(t *testing.T) {
	for _, method := range []string{rpc.MethodEdgeSnapshot, rpc.MethodReconStatus, rpc.MethodReportingStatus, rpc.MethodLendingMarket, rpc.MethodFinancingFees, rpc.MethodShortInterestScreen} {
		if c, ok := (&Server{}).capabilityOf(method); !ok || c.OpenD.Status != NotServed {
			t.Errorf("%s is not gated: %+v", method, c)
		}
	}
	sim := futusim.Start(t, futusim.Options{})
	srv, stop := startOpenDServer(t, sim, opendTestAccount)
	defer stop()
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	srv.dispatch(context.Background(), &rpc.Request{ID: "1", Method: rpc.MethodEdgeSnapshot}, enc, nil)
	var resp rpc.Response
	if err := json.Unmarshal([]byte(buf.String()), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Ok || resp.Error == nil || resp.Error.Code != rpc.CodeNotApplicable {
		t.Fatalf("response %+v", resp)
	}
}

// The brief names what OpenD does not serve in its coverage, and IBKR's never does.
func TestBriefCoverageNamesTheGapOnlyUnderOpenD(t *testing.T) {
	sim := futusim.Start(t, futusim.Options{})
	srv, stop := startOpenDServer(t, sim, opendTestAccount)
	defer stop()
	waitOpenDReady(t, srv)
	res, err := srv.handleBriefSnapshot(context.Background(), &rpc.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if !coverageNames(res, "Not on OpenD") {
		t.Fatalf("coverage %+v", res.Narrative.Overview.Coverage)
	}
	ibkr := briefview.ComposeNarrative(&rpc.BriefResult{})
	for _, line := range ibkr.Overview.Coverage {
		for _, run := range line.Runs {
			if strings.Contains(run.Text, "Not on OpenD") {
				t.Fatalf("IBKR coverage names OpenD: %+v", line)
			}
		}
	}
}

func coverageNames(res *rpc.BriefResult, text string) bool {
	if res == nil || res.Narrative == nil || res.Narrative.Overview == nil {
		return false
	}
	for _, line := range res.Narrative.Overview.Coverage {
		for _, run := range line.Runs {
			if strings.Contains(run.Text, text) {
				return true
			}
		}
	}
	return false
}

// Each verdict is in the reader's words and does not depend on OpenD's free text.
func TestOpenDVerdictWords(t *testing.T) {
	for _, tc := range []struct {
		health futu.Health
		want   string
	}{
		{futu.Health{LastError: &futu.ServerVersionError{Server: 1000, Minimum: 1010}}, "below the 1010"},
		{futu.Health{LastError: &futu.HandshakeError{Reply: &futu.Error{Message: "x"}}}, "remove the RSA key"},
		{futu.Health{LastError: &futu.SessionEndError{Reason: futu.EndForceUpdate}}, "requires a newer Canary"},
		{futu.Health{LastError: &futu.SessionEndError{Reason: futu.EndKickedOut}}, "logged in elsewhere"},
		{futu.Health{LastError: &futu.SessionEndError{Reason: futu.EndDeviceLock}}, "log in to OpenD again"},
		{futu.Health{LastError: &futu.SessionEndError{Reason: futu.EndScopeLost}}, "no longer reports"},
		{futu.Health{LastError: &futu.SessionEndError{Reason: futu.EndHeartbeat}}, "stopped answering"},
		{futu.Health{Phase: futu.PhaseProgramStatus, State: futu.GlobalState{ProgramStatus: "Loging"}}, "program status is Loging"},
		{futu.Health{Phase: futu.PhaseNotLoggedIn}, "not logged in"},
		{futu.Health{Phase: futu.PhaseUnscoped, Account: 42}, "does not report"},
		{futu.Health{Phase: futu.PhaseUnscoped}, "no real account"},
		{futu.Health{Phase: futu.PhaseUnscoped, AccountChoices: []futu.AccountChoice{{ID: 1000001, Type: "Margin", Markets: []string{"HK"}}, {ID: 1000002, Type: "Cash", Markets: []string{"US"}}}}, "2 real accounts on this login"},
	} {
		if got := opendVerdict(context.Background(), tc.health, opendEndpoint(&configWithOpenD), false); !strings.Contains(got, tc.want) {
			t.Errorf("%+v: %q, want %q", tc.health, got, tc.want)
		}
	}
}

var configWithOpenD = config.Resolved{Broker: config.Broker{Kind: "opend"}, OpenD: config.OpenD{Account: opendTestAccount}}

// Only what this broker has is listed, so a healthy OpenD session reads ready and
// the rows that describe an IBKR session are absent rather than alarming.
func TestOpenDStatusListsOnlyWhatTheBrokerHas(t *testing.T) {
	sim := futusim.Start(t, futusim.Options{})
	srv, stop := startOpenDServer(t, sim, opendTestAccount)
	defer stop()
	waitOpenDReady(t, srv)

	statusOf := func(subsystems []rpc.SubsystemHealth) map[string]string {
		out := map[string]string{}
		for _, row := range subsystems {
			out[row.Name] = row.Status
		}
		return out
	}
	up := statusOf(srv.subsystemHealth(true, nil))
	if up["quote"] != "ready" || up["history"] != "ready" {
		t.Fatalf("connected subsystems %v", up)
	}
	for _, name := range []string{"gamma", "breadth", "edge", "recon", "regime", "hmds"} {
		if _, listed := up[name]; listed {
			t.Errorf("%q is listed under OpenD: %v", name, up)
		}
	}
	if down := statusOf(srv.subsystemHealth(false, nil)); down["quote"] != "unavailable" || down["history"] != "unavailable" {
		t.Fatalf("disconnected subsystems %v", down)
	}

	h := srv.statusHealthSnapshot()
	if h.GatewaySetup != nil || h.Executions != nil || h.AnswerPath != nil {
		t.Fatalf("an IBKR session row survives: setup %+v executions %+v answer path %+v", h.GatewaySetup, h.Executions, h.AnswerPath)
	}
}

// A brief under OpenD says which holdings its figures leave out.
func TestBriefNamesAHoldingItDoesNotAnalyse(t *testing.T) {
	book := futusim.Default()
	book.AddHolding(futusim.Instrument{Code: "HK.TCH261230C400000", Name: "SYNTH CALL", Type: "option", LotSize: 100, Currency: "HKD", Start: 12.5, Tick: 0.01}, 1000001, 2, 10)
	sim := futusim.Start(t, futusim.Options{Book: book})
	srv, stop := startOpenDServer(t, sim, opendTestAccount)
	defer stop()
	waitOpenDReady(t, srv)
	res, err := srv.handleBriefSnapshot(context.Background(), &rpc.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if !coverageNames(res, "TCH261230C400000") {
		t.Fatalf("coverage %+v", res.Narrative.Overview.Coverage)
	}
}

func TestOpenDPinIsEmptyOrTheFullID(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		account uint64
		bad     bool
	}{{raw: ""}, {raw: "1234", account: 1234}, {raw: "1000001", account: 1000001}, {raw: "12a4", bad: true}, {raw: "U1234567", bad: true}} {
		account, err := opendPin(tc.raw)
		if (err != nil) != tc.bad || account != tc.account {
			t.Errorf("%q: %d %v", tc.raw, account, err)
		}
	}
}

// The refusal that reaches the log names no account; status lists them.
func TestSeveralRealAccountsReachStatusAndNotTheLogWords(t *testing.T) {
	book := futusim.Default()
	book.AddAccount(futusim.Account{ID: 2003456, Env: futusim.EnvReal, Markets: []string{"HK"}, Type: "Margin", Firm: "FutuSecurities", Cash: map[string]float64{"HKD": 1000}})
	sim := futusim.Start(t, futusim.Options{Book: book})
	srv, stop := startOpenDServer(t, sim, "")
	defer stop()
	deadline := time.Now().Add(5 * time.Second)
	for len(srv.opendBroker.opend.Connector().Health().AccountChoices) != 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	health := srv.opendBroker.opend.Connector().Health()
	words := opendUnscopedWords(health)
	if strings.Contains(words, "2003456") || strings.Contains(words, "1000002") {
		t.Errorf("the log words name an account: %s", words)
	}
	choices := srv.opendHealth().AccountChoices
	if len(choices) != 2 || choices[1].Account != "2003456" {
		t.Errorf("status choices %+v", choices)
	}
}
