// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/breadth/spx"
	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/datahealth"
	"github.com/osauer/canary/v5/internal/daemon/fillquotes"
	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/daemon/markettape"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/daemon/worklist"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// handleStatusHealth describes daemon + gateway state for status command.
// Takes connector + endpoint snapshots under mu so all IBKR-side fields
// describe the same point in time even if reconnectFlow races with this
// call (reconnect rewrites s.endpoint and s.connector).
//
// PortOrigin / TLSOrigin / Alternates come from the discovery layer and
// let `canary status` show whether the endpoint was pinned in config or
// found by probe — the user-visible contract for the AUTO-by-default
// design.
//
// When the daemon is currently degraded, kick off a background
// rediscover+reconnect (triggerReconnect throttles itself via the
// in-flight gate). Clearing lastConnectError as part of that turns this
// status response into "handshake in flight," which prompts the CLI's
// 25s status wait loop to keep polling — so a user who just moved IBKR
// from Gateway (4001) to TWS (7496) gets recovery in a single `ibkr
// status` invocation instead of having to restart the daemon.
func (s *Server) handleStatusHealth() *rpc.HealthResult {
	s.triggerReconnect()
	return s.statusHealthSnapshot()
}

// statusHealthSnapshot composes only daemon-owned cached state. Alert
// heartbeats use it so observation cannot trigger discovery, reconnect, or any
// broker request. User-invoked status retains self-heal in handleStatusHealth.
func (s *Server) statusHealthSnapshot() *rpc.HealthResult {
	s.mu.Lock()
	ep := s.endpoint
	c := s.connector
	lastErr := s.gateway.lastConnectError
	connectInFlight := s.gateway.connectInFlight
	// The rejection is current only while it is still the published
	// verdict; a later verdict of another kind supersedes it in place.
	rejection := s.gateway.lastPortRejection
	if rejection != nil && (lastErr == "" || lastErr != s.gateway.lastPortRejectionHint) {
		rejection = nil
	}
	s.mu.Unlock()

	res := &rpc.HealthResult{
		GatewayAPI:    gatewayAPIHealth(),
		DaemonVersion: s.version,
		DaemonStarted: s.startedAt,
		UptimeSeconds: int64(time.Since(s.startedAt).Seconds()),
		Account:       ep.Account,
		GatewayHost:   ep.Host,
		GatewayPort:   ep.Port,
		GatewayTLS:    ep.TLS,
		PortOrigin:    string(ep.PortOrigin),
		TLSOrigin:     string(ep.TLSOrigin),
		Alternates:    ep.Alternates,
		ClientID:      ep.ClientID,
		LastError:     lastErr,
	}
	accountForMode := ep.Account
	var farmStatuses []ibkrlib.DataFarmStatus
	setupComplete := s.gateway.postConnectSetupDone.Load()
	// The raw advertised value, kept local. Scope resolution below reasons about
	// the session's whole inventory and must keep seeing it; only the serialized
	// field is projected to one account, further down where the pin is known.
	advertisedAccount := ""
	if c != nil {
		advertisedAccount = strings.TrimSpace(c.AccountID())
		res.ConnectedAccount = advertisedAccount
		if advertisedAccount != "" {
			accountForMode = advertisedAccount
		}
		// Report IsReady, not IsConnected: the gateway being TCP-reachable
		// is not enough — handlers must be armed (post-handshake) for any
		// data verb to succeed. Reporting IsConnected here while every
		// other verb gates on IsReady made `status` lie when the connector
		// got stuck in the {ready=false, conn=true} state (overnight TWS
		// hiccups, market-data farm reconnects). User-invoked status triggers
		// recovery before entering this pure projection; heartbeats do not.
		//
		// AND gated on postConnectSetupDone: c.ready is flipped by the
		// connection read-loop goroutine in pkg/ibkr independently of
		// postConnectSetup's synchronous prewarm sentinel-setting. A
		// status RPC landing in the brief window between c.ready=true
		// and postConnectSetup's tail would otherwise see Connected=true
		// with an empty BackgroundTasks list — a symptom users have
		// reported (gamma + regime missing on the first status, present on
		// the second). The latch is one-way: once
		// postConnectSetup completes once, the daemon never re-enters
		// "starting up" state from the user's point of view, even
		// across reconnects (the prewarm Once guards mean reconnect
		// doesn't re-fire them anyway).
		res.Connected = c.IsReady() && setupComplete
		res.ServerVersion = c.ServerVersion()
		res.NegotiatedTLS = c.UsingTLS()
		farmStatuses = c.DataFarmStatuses()
		res.DataFarms = ibkrpoll.ImpairedFarms(farmStatuses)
		res.MarketDataAccess = statusMarketDataAccess(c.MarketDataAbsences())
	}
	localConnected, apiReady, backendDown := false, false, false
	if c != nil {
		localConnected = c.IsConnected()
		apiReady = c.IsReady()
		link := c.BackendLink()
		backendDown = link.Down
		if backendDown {
			res.GatewayPhaseAt = link.ChangedAt
		}
		if link.Losses > 0 || link.Down {
			res.BackendLink = &rpc.BackendLinkHealth{
				Down:                      link.Down,
				ChangedAt:                 link.ChangedAt,
				Losses:                    link.Losses,
				LossesInMaintenanceWindow: link.LossesInMaintenance,
				LastOutageSeconds:         int64(link.LastOutage / time.Second),
				LongestOutageSeconds:      int64(link.LongestOutage / time.Second),
			}
		}
	}
	if rejection != nil {
		res.PortRejection = &rpc.PortRejectionHealth{
			Host:  rejection.Host,
			Port:  rejection.Port,
			Ended: string(rejection.Verdict),
			App:   rejection.App.Name,
			PID:   rejection.App.PID,
		}
	}
	if s.opendBroker.opend != nil {
		// OpenD's session in the same fields: what a surface reads as connected,
		// account and server version means the same under either broker.
		health := s.opendBroker.opend.Health()
		res.Broker = string(broker.KindOpenD)
		advertisedAccount = health.Account
		res.ConnectedAccount = health.Account
		accountForMode = health.Account
		res.Connected = health.Ready
		res.ServerVersion = health.ServerVersion
		localConnected, apiReady, backendDown = health.Connected, health.Ready, health.BackendDown
		setupComplete = health.Ready
	}
	if s.opendBroker.opend != nil {
		res.OpenD = s.opendHealth()
		res.GatewayAPI = nil
	}
	res.GatewayPhase = statusGatewayPhase(
		localConnected,
		apiReady,
		setupComplete,
		connectInFlight,
		backendDown,
		rejection != nil,
		lastErr,
		time.Since(s.startedAt),
	)
	res.AccountMode = stateio.AccountMode(ep.Port, accountForMode)
	if s.opendBroker.opend != nil {
		res.AccountMode = s.opendBroker.opend.Scope().Mode
	}

	// BackgroundTasks lists daemon-internal long-running computes
	// running at the moment. Presence-as-state: a task appears here iff
	// its accessor returns busy; idle/ready/cold tasks are omitted.
	// Always emitted as a (possibly empty) slice so consumers can
	// rely on `len() == 0` to mean idle. Read from s.backgroundTasks
	// — the same source isBusy() and the regime partial-envelope
	// contention message ride, so the three surfaces never diverge.
	res.BackgroundTasks = s.backgroundTasks()
	res.AnswerPath = s.answerPaths(s.orderNow())
	res.Subsystems = s.subsystemHealth(res.Connected, farmStatuses)
	res.DataQuality = s.statusDataQuality()
	res.Members = s.membersHealth()
	res.Trading = *s.handleTradingStatus()
	res.PushDelivery = s.accounts.pushDeliveryProof.current()
	res.Executions = s.executionVisibilityHealth(ep)
	res.DiskWrites = s.storage.workLog.DiskWrites(s.nowUTC())
	res.GatewaySetup = s.gatewaySetupHealth(res)
	if s.opendBroker.opend != nil {
		res.GatewaySetup, res.Executions, res.AnswerPath = nil, nil, nil
	}
	configuredAccount := ""
	port := ep.Port
	if s.cfg != nil {
		configuredAccount = s.cfg.Gateway.Account
		if port == 0 && s.cfg.Gateway.Port != nil {
			port = *s.cfg.Gateway.Port
		}
	}
	shadowScope := s.scopeFromSnapshot(configuredAccount, ep.Account, port, advertisedAccount)
	// connected_account names one account or nothing. A login holding several
	// advertises the comma-joined managedAccounts list, which is a session
	// inventory rather than an account code, and every consumer that reads this
	// field wants the account the session is scoped to: the CLI already
	// guarded their rendering, but the SPA and the MCP status tool served the
	// list through unchanged. Guarding those two instead would have left the
	// same key carrying different values in `canary status --json` and in
	// canary_status, from one daemon. The pin is served instead, and scope
	// resolution above keeps the raw value. A single-account login is
	// byte-identical; an unpinned multi-account login serves nothing, which is
	// honest — there is no account to name. Naming the inventory as well needs a
	// second field, and nothing on the wire wants one yet.
	if !stateio.BrokerScopeAccountConcrete(res.ConnectedAccount) {
		res.ConnectedAccount = ""
		if pin := strings.TrimSpace(configuredAccount); stateio.BrokerScopeAccountConcrete(pin) {
			res.ConnectedAccount = pin
		}
	}
	gatewayPhase := alertShadowGatewayPhaseForHealth(res.GatewayPhase, setupComplete, connectInFlight, time.Since(s.startedAt))
	observedAt := time.Now().UTC()
	if s.now != nil {
		observedAt = s.now().UTC()
	}
	s.observeDataHealthAlertShadow(res, shadowScope, gatewayPhase, observedAt)
	if report, err := s.handleDataHealth(rpc.DataHealthParams{Limit: 1}); err == nil {
		report.Sources = nil
		report.NextOffset = nil
		report.Complete = false
		res.DataHealth = &report
	}
	res.GatewayRestart = s.gateway.gatewayRestart.snapshot(observedAt, res)
	res.Strategies = s.strategyHealth()
	res.Verdict = datahealth.Verdict(res)
	return res
}

// statusGatewayPhase classifies the exact connectivity boundary without
// parsing broker or dial error text. Startup grace preserves the existing
// "connecting" reading until the first verdict lands. portRejecting is the
// daemon's typed record that the listener ended the connection before the
// API handshake, which outranks the bare "port down" reading.
func statusGatewayPhase(localConnected, apiReady, setupComplete, connectInFlight, backendDown, portRejecting bool, lastError string, uptime time.Duration) string {
	if localConnected {
		if backendDown {
			return rpc.GatewayPhaseBackendLinkDown
		}
		if apiReady && setupComplete {
			return rpc.GatewayPhaseReady
		}
		return rpc.GatewayPhaseAPINotReady
	}
	if connectInFlight || (!setupComplete && strings.TrimSpace(lastError) == "" && uptime < alertShadowGatewayStartupGrace) {
		return rpc.GatewayPhaseConnecting
	}
	if portRejecting {
		return rpc.GatewayPhasePortRejecting
	}
	return rpc.GatewayPhasePortDown
}

func (s *Server) subsystemHealth(connected bool, farms []ibkrlib.DataFarmStatus) []rpc.SubsystemHealth {
	if s.opendBroker.opend != nil {
		return s.opendSubsystems(connected)
	}
	gatewayStatus := "ready"
	if !connected {
		gatewayStatus = "unavailable"
	}
	now := time.Now().UTC()
	if s.now != nil {
		now = s.now().UTC()
	}
	quoteWitnessCurrent := s.marketDataWitnessCurrent(now)
	out := []rpc.SubsystemHealth{
		s.authoritySubsystemHealth(),
		s.configSubsystemHealth(),
		s.watchlistSubsystemHealth(),
		ibkrpoll.FarmSubsystem("quote", ibkrpoll.MarketDataFarms(connected, farms, quoteWitnessCurrent, "quotes may time out")),
		ibkrpoll.FarmSubsystem("history", s.historyReadiness(connected, farms)),
		s.edgeSubsystemHealth(),
		ibkrpoll.ChainFarms(connected, farms, quoteWitnessCurrent),
	}
	gamma := rpc.SubsystemHealth{Name: "gamma", Status: gatewayStatus}
	if s.gamma != nil && s.gamma.IsComputing() {
		gamma.Status = "computing"
		gamma.Message = "dealer gamma compute is fanning out option legs"
	}
	out = append(out, gamma)
	out = append(out, s.breadthSubsystemHealth(gatewayStatus))
	if sub, ok := s.proposalSubsystemHealth(); ok {
		out = append(out, sub)
	}
	if sub, ok := s.opportunitySubsystemHealth(); ok {
		out = append(out, sub)
	}
	if sub, ok := s.terminalEvidenceSubsystemHealth(); ok {
		out = append(out, sub)
	}
	if sub, ok := s.statementsSubsystemHealth(); ok {
		out = append(out, sub)
	}
	if sub, ok := s.portfolioSubsystemHealth(now); ok {
		out = append(out, sub)
	}
	return out
}

// portfolioSubsystemHealth reports a held portfolio book while it lasts, with
// its start in StartedAt: the account reports positions that IBKR's portfolio
// download does not account for, so no positions read is current. Absent
// otherwise.
func (s *Server) portfolioSubsystemHealth(now time.Time) (rpc.SubsystemHealth, bool) {
	var hold broker.PortfolioHold
	held := false
	if s.testSeams.portfolioHoldFn != nil {
		var h ibkrlib.PortfolioHold
		h, held = s.testSeams.portfolioHoldFn(nil)
		hold = broker.PortfolioHold{Since: h.Since, Repairs: h.Repairs}
	} else if holds, ok := s.brokerReads().(broker.PortfolioHolds); ok {
		hold, held = holds.PortfolioHold()
	}
	if !held {
		return rpc.SubsystemHealth{}, false
	}
	age := max(now.Sub(hold.Since), 0).Round(time.Second)
	return rpc.SubsystemHealth{
		Name: "portfolio", Status: "degraded", StartedAt: hold.Since.UTC(),
		Message: fmt.Sprintf("IBKR has not sent the whole portfolio for %s; positions, the mandate and proposals wait for it", age),
	}, true
}

// terminalEvidenceSubsystemHealth reports a configured
// [rulebook].terminal_evidence_file: ready once its startup import applied,
// degraded while it was not, naming the revision still in force. Absent when
// no import is configured.
func (s *Server) terminalEvidenceSubsystemHealth() (rpc.SubsystemHealth, bool) {
	st := s.terminalEvidenceStatus()
	if st == nil || !st.ImportConfigured {
		return rpc.SubsystemHealth{}, false
	}
	sub := rpc.SubsystemHealth{Name: "terminal_evidence", Status: "ready",
		Message: fmt.Sprintf("revision %d, %d contract(s) in force", st.AuthorityRevision, st.Contracts)}
	if st.Status != rpc.TerminalEvidenceStatusOK {
		sub.Status = "degraded"
		sub.Message = st.Message
		sub.LastError = st.ImportError
		sub.LastErrorAt = st.ImportCheckedAt
	}
	return sub, true
}

// breadthSubsystemHealth reports the breadth lane against the connection
// breadth actually uses. The gateway-derived status this row used to carry
// came from the PRIMARY connector, and breadth's ~503-name fan-out rides a
// second one (see Server.breadthConnector): once the bulk socket died, the
// primary recovered 26 s later, and this row read "ready" for the seven hours
// breadth published nothing. gatewayStatus still wins when the primary is
// down — a dead primary is the larger fact and the bulk lane cannot outlive
// it.
func (s *Server) breadthSubsystemHealth(gatewayStatus string) rpc.SubsystemHealth {
	sub := rpc.SubsystemHealth{Name: "breadth", Status: gatewayStatus}
	if gatewayStatus == "ready" {
		if down, streak, lastAttempt := s.breadthLaneDown(); down {
			sub.Status = "degraded"
			sub.Message = "S&P 500 breadth runs on a second gateway connection and that connection is down; the primary connection is unaffected"
			if streak > 0 {
				sub.Message += fmt.Sprintf(" (%d redial attempts failed)", streak)
			}
			sub.LastError = "breadth_bulk_connector_down"
			// The dial attempt, never the next-retry time: a LastErrorAt
			// ahead of the health snapshot's as_of fails the whole
			// data-health alert source closed (alertShadowDataHealthFacts
			// checks every row before it filters down to its four subsystem
			// roots).
			sub.LastErrorAt = lastAttempt
			return sub
		}
	}
	if gatewayStatus == "ready" {
		s.mu.Lock()
		lane := s.breadthLane.breadthConnector
		s.mu.Unlock()
		if farm, impaired := breadthLaneFarmImpaired(lane); impaired {
			sub.Status = "degraded"
			sub.Message = fmt.Sprintf("S&P 500 breadth fan-out is deferred: farm %s is %s on the breadth connection", farm.Name, farm.Status)
			if strings.EqualFold(strings.TrimSpace(farm.Type), "historical") {
				sub.Message += "; recovery uses bounded serial reads"
			}
			sub.LastError = "breadth_hmds_farm_impaired"
			sub.LastErrorAt = farm.AsOf
			return sub
		}
		// The breadth connection keeps its own history stall; no farm notice
		// reports a Gateway that holds its requests unanswered.
		if since, stalled := lane.HistoricalServiceStalled(); stalled {
			sub.Status = "degraded"
			sub.Message = fmt.Sprintf("the Gateway has answered no historical data on the breadth connection since %s; the connection is redialled after %s", since.Format(time.TimeOnly), answerPathRedialAfter)
			sub.LastError = "gateway_history_stalled"
			sub.LastErrorAt = since
			return sub
		}
	}
	if s.breadthLane.breadth != nil && s.breadthLane.breadth.IsBusy() {
		sub.Status = "computing"
		sub.Message = "S&P 500 breadth refresh is running or waiting to retry"
		if s.breadthLane.breadth.CoverageShort() {
			cov, mc := s.breadthLane.breadth.LastRefreshCoverage()
			sub.Message = fmt.Sprintf("S&P 500 breadth refresh is retrying: last pass covered %d/%d constituents, below the publication threshold", cov, mc)
		}
	}
	return sub
}

// proposalSubsystemHealth reports the protection-proposal engine's refresh
// health. The engine preserves the last-good snapshot through transient
// refresh failures (err == nil, served as_of frozen), so the gateway can
// look healthy while the protection panel serves stale data — this row
// makes that state diagnosable from `canary status` alone. It stays "ready"
// below proposalRefreshWarnStreak because the first refreshes after a
// daemon start race the gateway connect by design.
func (s *Server) proposalSubsystemHealth() (rpc.SubsystemHealth, bool) {
	if s.engines.tradeProposals == nil {
		return rpc.SubsystemHealth{}, false
	}
	if s.cfg != nil && !s.cfg.AutoTrade.WithDefaults().ProposalsEnabledResolved() {
		return rpc.SubsystemHealth{Name: "proposals", Status: "disabled", Message: "manual protection proposals are disabled by config"}, true
	}
	sub := rpc.SubsystemHealth{Name: "proposals", Status: "ready"}
	h := s.engines.tradeProposals.RefreshHealth()
	if h.Streak >= proposalRefreshWarnStreak {
		sub.Status = "degraded"
		sub.Message = fmt.Sprintf("refresh blocked %d consecutive times since %s; serving snapshot as_of %s",
			h.Streak, h.Since.Format(time.RFC3339), h.ServedAsOf.Format(time.RFC3339))
		sub.LastError = strings.Join(h.Codes, ",")
		sub.LastErrorAt = h.Since
	}
	return sub, true
}

func (s *Server) opportunitySubsystemHealth() (rpc.SubsystemHealth, bool) {
	if s.engines.opportunities == nil {
		return rpc.SubsystemHealth{}, false
	}
	if s.cfg != nil && !s.cfg.Opportunities.WithDefaults().EnabledResolved() {
		return rpc.SubsystemHealth{Name: "opportunities", Status: "disabled", Message: "opportunities are disabled by config"}, true
	}
	sub := rpc.SubsystemHealth{Name: "opportunities", Status: "ready"}
	if s.policies.opportunityPolicies != nil {
		policy := s.policies.opportunityPolicies.Status()
		if policy.PolicyID != "" {
			sub.Message = fmt.Sprintf("policy %s v%d %s %s", policy.PolicyID, policy.PolicyVersion, policy.Status, policy.Fingerprint.Key)
		}
		if policy.Status == rpc.OpportunityPolicyStatusDrift || policy.Status == rpc.OpportunityPolicyStatusError {
			sub.Status = "degraded"
			sub.LastError = policy.Message
			sub.LastErrorAt = policy.LastCheckedAt
		}
	}
	h := s.engines.opportunities.RefreshHealth()
	if h.Streak >= proposalRefreshWarnStreak {
		sub.Status = "degraded"
		refreshMessage := fmt.Sprintf("refresh blocked %d consecutive times since %s; serving snapshot as_of %s",
			h.Streak, h.Since.Format(time.RFC3339), h.ServedAsOf.Format(time.RFC3339))
		if sub.Message != "" {
			sub.Message += "; " + refreshMessage
		} else {
			sub.Message = refreshMessage
		}
		sub.LastError = strings.Join(h.Codes, ",")
		sub.LastErrorAt = h.Since
	}
	return sub, true
}

// membersHealth assembles the rpc.MembersHealth wire shape for the
// status response. Source is "cache" when the engine loaded from the
// runtime-refreshed file, "embedded" otherwise. RefreshState reflects
// the refresher's current health, or empty when the refresher is
// disabled / nil (the CLI uses Source alone to render the row).
func (s *Server) membersHealth() rpc.MembersHealth {
	if s.breadthLane.breadth == nil {
		return rpc.MembersHealth{}
	}
	current := s.breadthLane.breadth.Members()
	mh := rpc.MembersHealth{
		Source: "embedded",
		AsOf:   sp500EmbeddedAsOf(),
		Count:  len(current),
	}
	// Prefer the runtime-refreshed file as the source signal when it
	// exists and parses cleanly. A stale file (older than the embedded
	// baseline) still counts as "cache" — the user sees the date and
	// can decide if it's stale; we don't second-guess them.
	if s.breadthLane.membersCachePath != "" {
		if _, asOf, ok := spx.LoadExternal(s.breadthLane.membersCachePath); ok {
			mh.Source = "cache"
			mh.AsOf = asOf
		}
	}
	if s.breadthLane.membersRefresher != nil {
		mh.RefreshState = string(s.breadthLane.membersRefresher.State())
	}
	return mh
}

// sp500EmbeddedAsOf returns the asOf of the embedded list. Wrapped in
// a helper so the per-call type-cast stays out of the status hot path.
func sp500EmbeddedAsOf() time.Time {
	_, asOf := spx.MemberList()
	return asOf
}

// handleMarketCalendar returns official exchange-session context for the
// supported markets, preserving their finite coverage and session windows.
func (s *Server) handleMarketCalendar(req *rpc.Request) (*rpc.MarketCalendarResult, error) {
	var p rpc.MarketCalendarParams
	if err := decodeFor(api.MarketCalendar, req.Params, &p); err != nil {
		return nil, err
	}
	market, ok := marketcal.NormalizeMarket(p.Market)
	if !ok {
		return nil, errBadRequest(fmt.Sprintf("unsupported market %q (supported: us, us-options, de, uk, jp, hk, sg, au, cn)", p.Market))
	}
	res, err := marketcal.New().Query(marketcal.Query{
		Market: market,
		Date:   p.Date,
		At:     p.At,
		Days:   p.Days,
	})
	if err != nil {
		return nil, errBadRequest(err.Error())
	}
	out := &rpc.MarketCalendarResult{
		Market:        string(res.Market),
		Label:         res.Label,
		Timezone:      res.Timezone,
		AsOf:          res.AsOf,
		CoverageStart: res.CoverageStart,
		CoverageEnd:   res.CoverageEnd,
		Source:        res.Source,
		SourceURL:     res.SourceURL,
		Session:       quotes.SessionRow(res.Session),
		Sessions:      make([]rpc.MarketSession, 0, len(res.Sessions)),
	}
	for _, s := range res.Sessions {
		out.Sessions = append(out.Sessions, quotes.SessionRow(s))
	}
	return out, nil
}

// handleBreadthSPX returns the current S&P 500 stocks-above-50DMA reading
// plus a trailing daily series for sparkline rendering. The headline
// number is the percentage of S&P 500 constituents trading above their
// own 50-day SMA, in [0, 100].
//
// Methodology — spx.MethodConstituentFanout: we compute S5FI locally
// from constituent daily closes pulled via IBKR's HMDS feed. IBKR
// does not redistribute S&P DJI's S5FI index on retail subscriptions
// (verified via reqContractDetails — see pkg/ibkr/symbols.go), so the
// daemon reproduces the math from data it already has access to.
// The handler is a thin projection of the engine state onto the wire.
func (s *Server) handleBreadthSPX(_ context.Context, req *rpc.Request) (*rpc.BreadthSPXResult, error) {
	return s.buildBreadthSPX(req, true)
}

func (s *Server) buildBreadthSPX(req *rpc.Request, allowRefresh bool) (*rpc.BreadthSPXResult, error) {
	var p rpc.BreadthSPXParams
	if err := decodeFor(api.BreadthSPX, req.Params, &p); err != nil {
		return nil, err
	}
	historyDays := p.HistoryDays
	if historyDays <= 0 {
		historyDays = 30
	}
	if historyDays > 90 {
		historyDays = 90
	}

	if s.breadthLane.breadth == nil {
		// Engine construction failed at New (e.g. unresolvable cache
		// dir). Match the pre-engine wire contract: surface as
		// gateway-unavailable so clients render a consistent "daemon
		// I/O dependency missing" state.
		return nil, ibkrlib.ErrIBKRUnavailable
	}

	// Opportunistic refresh trigger: on the first breadth call after
	// the NY-date rolls over, kick the members refresher if its
	// on-disk file is stale. Belt-and-suspenders against the 02:30
	// ET ticker missing (network outage, daemon paused). No-op when
	// the refresher is pinned off, or when the loaded file is
	// already from today, or when a fetch is already in flight
	// (singleflighted by the refresher).
	if allowRefresh && s.breadthLane.membersRefresher != nil && s.serverCtx != nil {
		s.breadthLane.membersRefresher.TriggerIfRolledOver(s.serverCtx)
	}

	res := &rpc.BreadthSPXResult{
		Source: "Computed from S&P-500 constituent daily bars (IBKR HMDS)",
		Method: spx.MethodConstituentFanout,
		AsOf:   time.Now(),
	}

	snap, ok := s.breadthLane.breadth.Get()
	active := s.breadthLane.breadth.IsBusy()
	res.State = classifyBreadthState(ok, active, s.breadthLane.breadth.CoverageShort())
	res.Refreshing = ok && active
	if progress, exists := s.breadthLane.breadth.Progress(); exists {
		res.Refresh = &rpc.BreadthRefreshProgress{
			SessionKey:  progress.SessionKey,
			StartedAt:   progress.StartedAt,
			Processed:   progress.Processed,
			Failed:      progress.Failed,
			Total:       progress.Total,
			Deadline:    progress.Deadline,
			LastFailure: rpc.BreadthRefreshFailure(progress.LastFailure),
		}
		if next, exists := s.breadthLane.breadth.NextAttempt(); exists {
			res.Refresh.NextAttempt = next
		}
	}

	if ok {
		res.PctAbove50DMA = snap.PctAbove50DMA
		res.MemberCount, res.Coverage50 = snap.MemberCount, snap.Coverage
		res.Coverage200, res.CoverageHighsLows = snap.Coverage200, snap.CoverageHighsLows
		if snap.Coverage200 > 0 {
			res.PctAbove200DMA = new(snap.PctAbove200DMA)
		}
		if snap.CoverageHighsLows > 0 {
			res.NewHighsToday, res.NewLowsToday = new(snap.NewHighsToday), new(snap.NewLowsToday)
			res.NetNewHighsPct = new(snap.NetNewHighsPct)
		}
		res.AsOf = snap.AsOf
		res.SessionKey = snap.SessionKey
		res.Stale = regimecore.BreadthStale(res, time.Now())

		history := s.breadthLane.breadth.History(historyDays)
		res.History = make([]rpc.BreadthDailyValue, 0, len(history))
		for _, h := range history {
			res.History = append(res.History, rpc.BreadthDailyValue{
				Participation:     markettape.Participation(h.Participation),
				Date:              h.Date,
				PctAbove50DMA:     h.PctAbove50DMA,
				PctAbove200DMA:    h.PctAbove200DMA,
				NewHighs:          h.NewHighs,
				NewLows:           h.NewLows,
				MemberCount:       h.MemberCount,
				Coverage50:        h.Coverage50,
				Coverage200:       h.Coverage200,
				CoverageHighsLows: h.CoverageHighsLows,
			})
		}
	}
	return res, nil
}

// classifyBreadthState projects the engine's (snapshot exists, refresh
// active, coverage-short) triple onto the wire-visible BreadthState.
//   - degraded: a snapshot is being served but the most recent completed
//     refresh pass stayed below the publication coverage threshold — the
//     served reading is last-good, not the current session's convergence.
//   - ready: a snapshot is served and the last pass met coverage.
//   - computing: no snapshot yet, refresh in flight or waiting to retry.
//   - cold: no snapshot AND no active refresh/retry.
func classifyBreadthState(snapshotExists, active, coverageShort bool) rpc.BreadthState {
	switch {
	case snapshotExists && coverageShort:
		return rpc.BreadthStateDegraded
	case snapshotExists:
		return rpc.BreadthStateReady
	case active:
		return rpc.BreadthStateComputing
	default:
		return rpc.BreadthStateCold
	}
}

// errBadRequest tags a typed error so dispatch can map it to CodeBadRequest
// instead of falling through to the catch-all internal classification.
func errBadRequest(msg string) error { return &rpc.BadRequest{Message: msg} }

// decodeFor decodes a request's params into the request type method m declares
// and tags a failure as a bad request. Empty params leave dst at its zero value.
// Naming m makes the compiler check that dst is the type every client sends.
func decodeFor[P, R any](_ rpc.Method[P, R], raw json.RawMessage, dst *P) error {
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return errBadRequest("decode params: " + err.Error())
	}
	return nil
}

// paramsFor returns dst unchanged. A handler that decodes its request its own
// way wraps its destination in it, so the compiler still checks that dst is
// the request type method m declares.
func paramsFor[P, R any](_ rpc.Method[P, R], dst *P) *P { return dst }

// workReadingsFile holds the hourly readings beside the store, never in it.
const workReadingsFile = "work-readings.jsonl"

// startWorkReadings records the store's counters now and once an hour, so the
// work list has something to subtract from. A reading only reads the store.
// An isolated test or offline database keeps no readings.
func (s *Server) startWorkReadings(ctx context.Context) {
	if s == nil || ctx == nil || ctx.Err() != nil || !s.storage.productionStateDatabase || s.coreStore == nil {
		return
	}
	s.storage.workLog = worklist.Open(filepath.Join(filepath.Dir(s.storage.coreStorePath), workReadingsFile), s.coreStore,
		worklist.Activity{OrdersSentEvent: orderbook.OrderJournalEventSendCompleted, FillObservation: fillquotes.ObservationKind}, s.now())
	if exe, err := os.Executable(); err == nil {
		s.storage.workLog.WatchDiskReports(worklist.DefaultDiskReportDir(), filepath.Base(exe))
	}
	s.bgWG.Go(func() {
		// The summary goes to the log at the first reading that has a window
		// and once a day after it, so that the log says what was saved to
		// someone who never asks for the list.
		var summarised time.Time
		reading := func() {
			list := s.takeWorkReading(ctx, true)
			if list == nil || !summarised.IsZero() && list.AsOf.Sub(summarised) < worklist.SummaryEvery {
				return
			}
			if figures := worklist.Summary(*list); len(figures) > 0 {
				s.logger.Event(worklist.SummaryEvent, worklist.SummaryMessage, figures...)
				summarised = list.AsOf
			}
		}
		reading()
		ticker := time.NewTicker(worklist.Every)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				reading()
			}
		}
	})
}

// takeWorkReading reads the store's counters and returns the work list as of
// now. The hourly loop records the reading; a request keeps none.
func (s *Server) takeWorkReading(ctx context.Context, record bool) *rpc.WorkList {
	if s.storage.workLog == nil {
		return nil
	}
	now := s.now()
	list, err := s.storage.workLog.Take(ctx, now, s.version, marketcal.USOptionsOpen(now), record)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Warnf("work list: the store's counters could not be read: %v", err)
		}
		return nil
	}
	return &list
}

// handleProfileTake writes one profile of the daemon beside its store: where
// processor time goes, sampled for some seconds, or what holds memory now.
func (s *Server) handleProfileTake(ctx context.Context, req *rpc.Request) (*rpc.ProfileResult, error) {
	var params rpc.ProfileParams
	if err := decodeFor(api.ProfileTake, req.Params, &params); err != nil {
		return nil, err
	}
	switch {
	case params.Kind != rpc.ProfileCPU && params.Kind != rpc.ProfileHeap:
		return nil, errBadRequest(fmt.Sprintf("profile kind must be %q or %q", rpc.ProfileCPU, rpc.ProfileHeap))
	case params.Kind == rpc.ProfileHeap && params.Seconds != 0:
		return nil, errBadRequest("seconds applies to the processor profile only")
	case params.Kind == rpc.ProfileCPU && params.Seconds == 0:
		params.Seconds = rpc.ProfileDefaultSeconds
	}
	if params.Seconds < 0 || params.Seconds > rpc.ProfileMaxSeconds {
		return nil, errBadRequest(fmt.Sprintf("seconds must be 1 to %d", rpc.ProfileMaxSeconds))
	}
	if s.storage.coreStorePathErr != nil {
		return nil, s.storage.coreStorePathErr
	}
	res, err := worklist.TakeProfile(ctx, filepath.Join(filepath.Dir(s.storage.coreStorePath), "profiles"), params.Kind, time.Duration(params.Seconds)*time.Second, s.now())
	if errors.Is(err, worklist.ErrProfileRunning) {
		return nil, errBadRequest(err.Error())
	}
	if err != nil {
		return nil, err
	}
	return &res, nil
}
