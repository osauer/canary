// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"strings"

	"github.com/osauer/canary/v4/internal/rpc"

	"testing"
	"time"
)

func TestStatusAccountIDPrefersPinOverManagedAccountsAggregate(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		pinned    string
		connected string
		want      string
	}{
		{name: "single account login", pinned: "DU2222222", connected: "DU2222222", want: "DU2222222"},
		{name: "connected before the pin resolves", connected: "DU2222222", want: "DU2222222"},
		{name: "multi-account login shows the pin", pinned: "DU2222222", connected: "DU1111111,DU2222222", want: "DU2222222"},
		{name: "unpinned multi-account login names no sibling", connected: "DU1111111,DU2222222", want: "auto-detect"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := statusAccountID(rpc.HealthResult{Account: test.pinned, ConnectedAccount: test.connected})
			if got != test.want {
				t.Fatalf("statusAccountID = %q, want %q", got, test.want)
			}
		})
	}
}

func TestRenderStatus_PreservesDaemonVerdictWithSeparateDiagnostics(t *testing.T) {
	t.Parallel()
	var stdout bytes.Buffer
	env := &Env{Stdout: &stdout, Stderr: &bytes.Buffer{}}
	res := &rpc.HealthResult{
		Verdict:       rpc.HealthVerdict{State: "READY"},
		DaemonVersion: "v1.0.0",
		UptimeSeconds: 1842,
		GatewayHost:   "127.0.0.1",
		GatewayPort:   7496,
		ClientID:      15,
		Connected:     true,
		ServerVersion: 203,
		DataQuality: []rpc.DataQualityHealth{
			{Surface: "gamma", Status: "degraded", Summary: "degraded: SPX excluded", DegradedClusters: []string{"gamma"}},
			{Surface: "regime", Status: "stale", Summary: "stale: vol, credit", StaleClusters: []string{"vol", "credit"}},
		},
	}
	renderStatusText(env, res, nil)
	got := stdout.String()
	for _, want := range []string{
		"Canary  READY",
		"Data quality   gamma degraded",
		"SPX excluded",
		"regime stale",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("status missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Reason") {
		t.Fatalf("data-quality-only status should not duplicate Reason:\n%s", got)
	}
}

func TestRenderStatus_GatewaySetupRowSpeaksPlainly(t *testing.T) {
	t.Parallel()
	render := func(res *rpc.HealthResult) string {
		var stdout bytes.Buffer
		env := &Env{Stdout: &stdout, Stderr: &bytes.Buffer{}}
		renderStatusText(env, res, nil)
		return stdout.String()
	}
	base := func() *rpc.HealthResult {
		return &rpc.HealthResult{Verdict: rpc.HealthVerdict{State: "READY"}, Connected: true, ServerVersion: 203, ClientID: 15}
	}
	res := base()
	res.GatewaySetup = &rpc.GatewaySetupHealth{State: rpc.GatewaySetupAsExpected, AsOf: time.Date(2026, 10, 20, 6, 36, 0, 0, time.UTC)}
	if got := render(res); !strings.Contains(got, "Gateway setup  as expected · read ") {
		t.Fatalf("matching setup:\n%s", got)
	}
	res = base()
	res.GatewaySetup = &rpc.GatewaySetupHealth{State: rpc.GatewaySetupAttention, Notes: []string{
		"Master API client ID is not 15: orders and fills from TWS or other apps stay unseen.",
		"Open orders are not downloaded at connect: orders placed elsewhere stay unseen.",
	}}
	got := render(res)
	// Each difference starts its own line; the second carries no label.
	for _, want := range []string{"Gateway setup  Master API client ID is not 15", "\n                 Open orders are not downloaded"} {
		if !strings.Contains(got, want) {
			t.Fatalf("two differences, one row each, missing %q:\n%s", want, got)
		}
	}
	if strings.Count(got, "Gateway setup") != 1 {
		t.Fatalf("the label prints once:\n%s", got)
	}
	res = base()
	res.GatewaySetup = &rpc.GatewaySetupHealth{State: rpc.GatewaySetupUnknown, Reason: "not_read_yet"}
	if got := render(res); !strings.Contains(got, "Gateway setup  not read yet") || strings.Contains(got, "not_read_yet") {
		t.Fatalf("unknown setup:\n%s", got)
	}
	if got := render(base()); strings.Contains(got, "Gateway setup") {
		t.Fatalf("no row without a reading:\n%s", got)
	}
	// With the diagnostics flag the detail rows name the new settings too.
	res = base()
	res.GatewayAPI = &rpc.GatewayAPIHealth{ConfigState: "observed", Settings: &rpc.GatewayAPISettings{CreateAPILog: new(true), LoggingLevel: new("warning")},
		Precautions: &rpc.GatewayAPIPrecautions{Bypassed: []string{"bond warning"}}, LockAndExit: &rpc.GatewayLockAndExit{Type: "restart", Time: "01:45", Period: "am"}}
	got = render(res)
	for _, want := range []string{"Master client  not set", "API log        on · level warning", "Precautions    bypassed: bond warning", "Lock and exit  restart at 01:45 AM (Gateway clock)"} {
		if !strings.Contains(got, want) {
			t.Fatalf("detail rows missing %q:\n%s", want, got)
		}
	}
}

func TestStatusVerdict(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   rpc.HealthResult
		cli  string
		want string
	}{
		{
			name: "ready",
			in:   rpc.HealthResult{Connected: true},
			want: "READY",
		},
		{
			name: "background is still ready",
			in: rpc.HealthResult{
				Connected:       true,
				BackgroundTasks: []rpc.BackgroundTaskStatus{{Name: "gamma-zero"}},
			},
			want: "READY",
		},
		{
			name: "version drift",
			in:   rpc.HealthResult{DaemonVersion: "v1.2.3", Connected: true},
			cli:  "v1.2.4",
			want: "ATTENTION",
		},
		{
			name: "market data warning",
			in:   rpc.HealthResult{Connected: true, DataType: rpc.MarketDataDelayed},
			want: "ATTENTION",
		},
		{
			name: "trading blocked",
			in: rpc.HealthResult{
				Connected: true,
				Trading:   rpc.TradingStatus{Mode: "paper", Blocked: true},
			},
			want: "ATTENTION",
		},
		{
			name: "data farm warning",
			in: rpc.HealthResult{
				Connected: true,
				DataFarms: []rpc.DataFarmHealth{{
					Name:   "usopt",
					Type:   "market",
					Status: "disconnected",
				}},
			},
			want: "ATTENTION",
		},
		{
			name: "subsystem warning",
			in: rpc.HealthResult{
				Connected: true,
				Subsystems: []rpc.SubsystemHealth{{
					Name:   "history",
					Status: "degraded",
				}},
			},
			want: "ATTENTION",
		},
		{
			name: "starting",
			in:   rpc.HealthResult{},
			want: "STARTING",
		},
		{
			name: "offline",
			in:   rpc.HealthResult{LastError: "dial timeout"},
			want: "OFFLINE",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := statusVerdict(tc.in, tc.cli)
			if got.Text != tc.want {
				t.Fatalf("statusVerdict(%+v) = %q, want %q", tc.in, got.Text, tc.want)
			}
		})
	}
}

func TestRenderStatusAlertCoverageRow(t *testing.T) {
	t.Parallel()
	base := func() *rpc.HealthResult {
		return &rpc.HealthResult{DaemonVersion: "v1.0.0", Account: "DU0000000", AccountMode: rpc.AccountModePaper,
			GatewayHost: "127.0.0.1", GatewayPort: 4002, PortOrigin: "discovered", ClientID: 17, Connected: true, ServerVersion: 178}
	}
	partial := &rpc.AlertCandidateSnapshot{Coverage: rpc.AlertCoverage{
		State: rpc.AlertCoveragePartial, Freshness: rpc.AlertCoverageCurrent,
		ExpectedSources: []rpc.AlertSource{rpc.AlertSourceRulebook, rpc.AlertSourceRegime, rpc.AlertSourceProtection},
		CoveredSources:  []rpc.AlertSource{rpc.AlertSourceRulebook, rpc.AlertSourceProtection},
	}}
	var stdout bytes.Buffer
	renderStatusText(&Env{Stdout: &stdout, Stderr: &bytes.Buffer{}}, base(), partial)
	if !strings.Contains(stdout.String(), "Alerts         2/3 sources covered — missing: regime") {
		t.Fatalf("partial alert coverage row missing:\n%s", stdout.String())
	}

	stress := &rpc.AlertCandidateSnapshot{Coverage: rpc.AlertCoverage{
		State: rpc.AlertCoveragePartial, Freshness: rpc.AlertCoverageCurrent,
		ExpectedSources: []rpc.AlertSource{rpc.AlertSourceStress, rpc.AlertSourceOrderIntegrity, rpc.AlertSourceRulebook},
		CoveredSources:  []rpc.AlertSource{rpc.AlertSourceRulebook},
	}}
	stdout.Reset()
	renderStatusText(&Env{Stdout: &stdout, Stderr: &bytes.Buffer{}}, base(), stress)
	if !strings.Contains(stdout.String(), "Alerts         1/3 sources covered — missing: stress, order integrity") {
		t.Fatalf("missing sources are not named for a reader:\n%s", stdout.String())
	}

	complete := &rpc.AlertCandidateSnapshot{Coverage: rpc.AlertCoverage{
		State: rpc.AlertCoverageComplete, Freshness: rpc.AlertCoverageCurrent,
		ExpectedSources: []rpc.AlertSource{rpc.AlertSourceRulebook},
		CoveredSources:  []rpc.AlertSource{rpc.AlertSourceRulebook},
	}}
	stdout.Reset()
	renderStatusText(&Env{Stdout: &stdout, Stderr: &bytes.Buffer{}}, base(), complete)
	if !strings.Contains(stdout.String(), "Alerts         1/1 sources covered") {
		t.Fatalf("complete alert coverage row missing:\n%s", stdout.String())
	}

	stdout.Reset()
	renderStatusText(&Env{Stdout: &stdout, Stderr: &bytes.Buffer{}}, base(), nil)
	if strings.Contains(stdout.String(), "Alerts ") {
		t.Fatalf("alerts row rendered without a snapshot:\n%s", stdout.String())
	}
}

func TestRenderBriefTwoMovementsAndDegradation(t *testing.T) {
	var stdout bytes.Buffer
	env := &Env{Stdout: &stdout, Stderr: &bytes.Buffer{}}
	res := rpc.BriefResult{
		AsOf: time.Date(2026, 7, 18, 8, 0, 0, 0, time.Local), BriefFingerprint: "sha256:abcdef",
		Review: rpc.BriefReviewSection{
			SessionPnL:    rpc.BriefAccountRow{BriefRowState: rpc.BriefRowState{Status: "unavailable", Detail: "account down"}},
			LastSession:   rpc.BriefLastSessionRow{BriefRowState: rpc.BriefRowState{Status: "unavailable", Detail: "not captured for 2026-07-17"}, SessionDate: "2026-07-17"},
			Attribution:   rpc.BriefMoversRow{BriefRowState: rpc.BriefRowState{Status: "unavailable", Detail: "positions down"}},
			Rules:         rpc.BriefRulesRow{BriefRowState: rpc.BriefRowState{Status: "degraded", Detail: "current policy has unknown checks"}, Pass: 8, Unknown: 2},
			Proposals:     rpc.BriefProposalsRow{BriefRowState: rpc.BriefRowState{Status: "ok", Detail: "no proposals"}, Offered: 2, Acted: 1},
			Overrides:     rpc.BriefOverridesRow{BriefRowState: rpc.BriefRowState{Status: "ok", Detail: "none"}},
			CapitalEvents: rpc.BriefCapitalEventsRow{BriefRowState: rpc.BriefRowState{Status: "ok", Detail: "no capital events"}},
			Reconcile:     rpc.BriefReconcileRow{BriefRowState: rpc.BriefRowState{Status: "degraded", Detail: "never"}},
			AutoExtend:    rpc.BriefAutoExtendRow{BriefRowState: rpc.BriefRowState{Status: "ok", Detail: "none"}},
			WorkingOrders: rpc.BriefCountRow{BriefRowState: rpc.BriefRowState{Status: "ok", Detail: "journal"}},
		},
		Ready: rpc.BriefReadySection{
			Regime:        rpc.BriefRegimeRow{BriefRowState: rpc.BriefRowState{Status: "degraded", Detail: "gateway unavailable"}},
			Breadth:       rpc.BriefBreadthRow{BriefRowState: rpc.BriefRowState{Status: "unavailable", Detail: "cold"}},
			Gamma:         rpc.BriefGammaRow{BriefRowState: rpc.BriefRowState{Status: "unavailable", Detail: "cold"}},
			Stress:        rpc.BriefStressRow{BriefRowState: rpc.BriefRowState{Status: "degraded", Detail: "partial"}},
			Session:       rpc.BriefSessionRow{BriefRowState: rpc.BriefRowState{Status: "ok", Detail: "official"}},
			Capital:       rpc.BriefCapitalRow{BriefRowState: rpc.BriefRowState{Status: "attention", Detail: "block tier breached"}, Tier: "block", Enforcement: "shadow"},
			Latch:         rpc.BriefLatchRow{BriefRowState: rpc.BriefRowState{Status: "ok", Detail: "open"}},
			PremiumAtRisk: rpc.BriefMoneyCoverageRow{BriefRowState: rpc.BriefRowState{Status: "degraded", Detail: "nil values excluded"}},
			HedgeCost:     rpc.BriefMoneyCoverageRow{BriefRowState: rpc.BriefRowState{Status: "degraded", Detail: "nil greeks excluded"}},
			PolicyDrift:   rpc.BriefPolicyDriftRow{BriefRowState: rpc.BriefRowState{Status: "ok", Detail: "match"}},
		},
	}
	renderBrief(env, res)
	got := stdout.String()
	for _, want := range []string{"Review  (since the last close)", "Ready  (today)", "session P&L", "by underlying", "proposals", "capital events", "policy adherence", "gateway unavailable", "nil greeks excluded", "current policy has unknown checks", "attention", "tier block · enforcement shadow", "2 offered · 1 acted", "last session close", "2026-07-17 · not captured"} {
		if !strings.Contains(got, want) {
			t.Fatalf("brief render missing %q:\n%s", want, got)
		}
	}
	var regimeLine string
	for line := range strings.SplitSeq(got, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "regime ") {
			regimeLine = line
			break
		}
	}
	if regimeLine == "" || !strings.HasSuffix(regimeLine, " —") || strings.Contains(regimeLine, "·") {
		t.Fatalf("empty regime stage and verdict must render an em dash, got %q:\n%s", regimeLine, got)
	}
}

func TestRenderTradingStatusTextWriteBlockers(t *testing.T) {
	t.Parallel()
	var stdout bytes.Buffer
	env := &Env{Stdout: &stdout, Stderr: &bytes.Buffer{}}
	renderTradingStatusText(env, &rpc.TradingStatus{
		Mode:           "paper",
		Endpoint:       "127.0.0.1:7497",
		Account:        "DU1234567",
		AccountOrigin:  "pinned",
		ClientID:       15,
		ClientIDOrigin: "pinned",
		MCPTrading:     rpc.TradingMCPDisabled,
		CanPreview:     true,
		CanWrite:       false,
		WriteBlockers: []rpc.TradingBlocker{{
			Code:    "order_writes_unavailable",
			Message: "order writes are unavailable in this build",
			Action:  "Rebuild the daemon with the trading write capability.",
		}},
	})
	got := stdout.String()
	for _, want := range []string{
		"Canary Trading  READY",
		"Capabilities   preview=true write=false",
		"Write blockers:",
		"order_writes_unavailable: order writes are unavailable in this build",
		"action: Rebuild the daemon with the trading write capability.",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("trading status missing %q:\n%s", want, got)
		}
	}
}

func TestRenderTradingStatusTextShowsFreezeAndGeneration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status rpc.TradingStatus
		want   string
	}{
		{rpc.TradingStatus{Mode: "disabled", Freeze: true, TradingControlGeneration: 7}, "Freeze         on (generation 7)"},
		{rpc.TradingStatus{Mode: "paper", TradingControlGeneration: 8}, "Freeze         off (generation 8)"},
	} {
		var stdout bytes.Buffer
		env := &Env{Stdout: &stdout, Stderr: &bytes.Buffer{}}
		renderTradingStatusText(env, &tc.status)
		if got := stdout.String(); !strings.Contains(got, tc.want) {
			t.Fatalf("trading status missing %q:\n%s", tc.want, got)
		}
	}
}

func TestRenderOrdersOpenTextShowsOriginAndUntrackedOrders(t *testing.T) {
	t.Parallel()
	var stdout bytes.Buffer
	env := &Env{Stdout: &stdout, Stderr: &bytes.Buffer{}}
	renderOrdersOpenText(env, &rpc.OrdersOpenResult{
		Orders: []rpc.OrderView{
			{OrderRef: "canary-a", Action: "SELL", Quantity: 10, Symbol: "SYN", OrderType: "LMT", LimitPrice: 24, TIF: "GTC", LifecycleStatus: "submitted", Status: "Submitted", Origin: rpc.OrderOriginAgent},
			{OrderRef: "canary-b", Action: "SELL", Quantity: 5, Symbol: "SYN", OrderType: "LMT", LimitPrice: 25, TIF: "GTC", LifecycleStatus: "submitted", Status: "Submitted"},
		},
		Untracked:       []rpc.OrderView{{PermID: 7777, Action: "BUY", Quantity: 5, Symbol: "HND", OrderType: "LMT", LimitPrice: 12.5, TIF: "DAY", LifecycleStatus: "submitted", Status: "Submitted", Open: true}},
		UntrackedStatus: rpc.OrdersUntrackedCurrent,
	})
	got := stdout.String()
	for _, want := range []string{"origin agent", "origin none", "Working at the broker, not placed by Canary", "perm 7777  BUY 5 HND LMT 12.5000 DAY"} {
		if !strings.Contains(got, want) {
			t.Fatalf("orders open missing %q:\n%s", want, got)
		}
	}
	stdout.Reset()
	renderOrdersOpenText(env, &rpc.OrdersOpenResult{UntrackedStatus: rpc.OrdersUntrackedUnavailable})
	if got := stdout.String(); !strings.Contains(got, "No locally tracked open orders.") || !strings.Contains(got, "broker open-order inventory unavailable") {
		t.Fatalf("empty orders open with unavailable inventory:\n%s", got)
	}
}

func TestProposalAutomaticColumnNamesTheFreezeDeferral(t *testing.T) {
	t.Parallel()
	deferred := formatProposalAutomaticColumn(&rpc.TradeProposalAutomatic{PreAuthorised: true, State: rpc.TradeProposalAutomaticDeferred})
	if !strings.Contains(deferred, "deferred by the trading freeze") {
		t.Fatalf("deferred column = %q", deferred)
	}
	var stdout bytes.Buffer
	env := &Env{Stdout: &stdout, Stderr: &bytes.Buffer{}}
	renderProposalStatusText(env, &rpc.AutoTradeStatus{PreAuthorised: []string{"trailing_stop"}, VetoWindow: "30m0s", AutomaticPending: 1, AutomaticDeferred: 2})
	if got := stdout.String(); !strings.Contains(strings.Join(strings.Fields(got), " "), "trailing_stop (veto window 30m0s, 1 pending, 2 deferred by the freeze)") {
		t.Fatalf("proposal status:\n%s", got)
	}
}

func TestProposalAutomaticColumnNamesTheSettlingHold(t *testing.T) {
	t.Parallel()
	held := formatProposalAutomaticColumn(&rpc.TradeProposalAutomatic{PreAuthorised: true, State: rpc.TradeProposalAutomaticPending, HeldAt: time.Date(2026, 9, 25, 14, 0, 0, 0, time.UTC)})
	if !strings.Contains(held, "held while a hand order placed or modified since this proposal appeared works") {
		t.Fatalf("held column = %q", held)
	}
}

type statusExecutionsConn struct{ res rpc.HealthResult }

func (c statusExecutionsConn) Call(_ context.Context, method string, _ any, out any) error {
	if method == rpc.MethodStatusHealth {
		*out.(*rpc.HealthResult) = c.res
	}
	return nil
}
func (statusExecutionsConn) Stream(context.Context, string, any, func(json.RawMessage) error) error {
	return nil
}

// The JSON carries the same facts as the Executions row: the verdict, when it
// was proven, the client id and the TWS setting that widens visibility.
func TestStatusJSONCarriesExecutionVisibility(t *testing.T) {
	provenAt := time.Date(2026, 10, 18, 13, 35, 0, 0, time.UTC)
	for _, test := range []struct {
		name string
		row  rpc.ExecutionVisibilityHealth
		want map[string]any
	}{
		{name: "proven", row: rpc.ExecutionVisibilityHealth{Visibility: rpc.ExecutionVisibilityAllClients, ProvenAt: provenAt, ClientID: 15, Setting: rpc.ExecutionVisibilitySetting},
			want: map[string]any{"visibility": "all_clients", "proven_at": "2026-10-18T13:35:00Z", "client_id": float64(15), "setting": rpc.ExecutionVisibilitySetting}},
		{name: "unproven", row: rpc.ExecutionVisibilityHealth{Visibility: rpc.ExecutionVisibilityUnproven, ClientID: 15, Setting: rpc.ExecutionVisibilitySetting, Action: "set it"},
			want: map[string]any{"visibility": "own_orders_unproven", "client_id": float64(15), "setting": rpc.ExecutionVisibilitySetting, "action": "set it"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var out bytes.Buffer
			res := rpc.HealthResult{Connected: true, Verdict: rpc.HealthVerdict{State: "READY"}, Executions: &test.row}
			env := &Env{Conn: statusExecutionsConn{res}, Stdout: &out, Stderr: &bytes.Buffer{}}
			if code := runStatus(t.Context(), env, []string{"--json"}); code != 0 {
				t.Fatalf("exit %d: %s", code, out.String())
			}
			var got struct {
				Executions map[string]any `json:"executions"`
			}
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			for key, want := range test.want {
				if got.Executions[key] != want {
					t.Fatalf("executions.%s = %v, want %v\n%s", key, got.Executions[key], want, out.String())
				}
			}
			if _, present := got.Executions["proven_at"]; present != !test.row.ProvenAt.IsZero() {
				t.Fatalf("proven_at present = %v: %s", present, out.String())
			}
			if len(got.Executions) != len(test.want) {
				t.Fatalf("unexpected executions keys: %s", out.String())
			}
		})
	}
}

func TestRenderStatusExecutionsRow(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		row  rpc.ExecutionVisibilityHealth
		want string
	}{
		{rpc.ExecutionVisibilityHealth{Visibility: rpc.ExecutionVisibilityAllClients, ProvenAt: time.Date(2026, 10, 18, 13, 35, 0, 0, time.Local), ClientID: 15}, "Executions     all clients (proven 13:35)"},
		{rpc.ExecutionVisibilityHealth{Visibility: rpc.ExecutionVisibilityAllClients, ClientID: 15}, "Executions     all clients\n"},
		{rpc.ExecutionVisibilityHealth{Visibility: rpc.ExecutionVisibilityUnproven, ClientID: 15}, "Executions     other-client fills not yet observed"},
	} {
		var out bytes.Buffer
		env := &Env{Stdout: &out, Stderr: &bytes.Buffer{}}
		res := &rpc.HealthResult{Verdict: rpc.HealthVerdict{State: "READY"}, Connected: true, Executions: &test.row}
		renderStatusText(env, res, nil)
		if !strings.Contains(out.String(), test.want) {
			t.Fatalf("missing %q in\n%s", test.want, out.String())
		}
	}
}

// --details asks the daemon for the broker's API settings.
func TestStatusDetailsAsksForTheBrokerSettings(t *testing.T) {
	for _, flag := range []string{"--details"} {
		conn := &statusDetailsConn{}
		env := &Env{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, Conn: conn}
		if code := Run(t.Context(), env, "status", []string{flag}); code != 0 {
			t.Fatalf("%s: exit %d", flag, code)
		}
		if !conn.asked {
			t.Fatalf("%s did not ask the daemon for the broker settings", flag)
		}
	}
}

type statusDetailsConn struct{ asked bool }

func (c *statusDetailsConn) Call(_ context.Context, method string, params, out any) error {
	if p, ok := params.(rpc.HealthParams); ok && p.GatewayDiagnostics {
		c.asked = true
	}
	if method != rpc.MethodStatusHealth {
		return errors.New("not served")
	}
	raw, _ := json.Marshal(rpc.HealthResult{Connected: true, Verdict: rpc.HealthVerdict{State: "READY"}})
	return json.Unmarshal(raw, out)
}

func (*statusDetailsConn) Stream(context.Context, string, any, func(json.RawMessage) error) error {
	return errors.New("unexpected stream")
}
