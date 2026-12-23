// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/discover"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// connectAttempter is the subset of *ibkrlib.Connector that the daemon's
// connect/handshake/failover path needs. *ibkrlib.Connector satisfies it
// structurally; defining the interface here lets the per-candidate
// handshake be unit-tested with a fake that decides per-port whether to
// return Connected, without needing a real TCP server.
type connectAttempter interface {
	Start(ctx context.Context) error
	Stop() error
	IsConnected() bool
	AccountID() string
	BackendLink() ibkrlib.BackendLinkReport
	UsingTLS() bool
	SetMarketDataType(int) error
	RequestAccountUpdates(account string) error
	SubscribeAccountPnL(account string) error
}

type lastErrorReporter interface {
	LastError() string
}

// connectErrorReporter is the optional attempter surface that keeps the
// connect error's wrapping, so the daemon can classify how an attempt
// failed rather than parse its text.
type connectErrorReporter interface {
	LastConnectError() error
}

// sessionStartReporter is the optional attempter surface that says why an
// API session did not start after the Gateway accepted the socket and
// answered the version handshake, and how many messages it sent after
// START_API.
type sessionStartReporter interface {
	SessionStartFailure() (messages int, err error)
}

// sessionStartVerdict is the verdict for an attempt whose Gateway accepted
// the API connection and sent messages after START_API while the session did
// not start: what was observed, never the socket settings the answering
// listener evidently has on. Empty when the attempter reports no such
// failure.
func sessionStartVerdict(a connectAttempter, ep discover.Endpoint) string {
	r, ok := a.(sessionStartReporter)
	if !ok {
		return ""
	}
	messages, err := r.SessionStartFailure()
	if err == nil || messages == 0 {
		return ""
	}
	return fmt.Sprintf("gateway %s:%d accepted the API connection and answered, but the session did not start: %v", ep.Host, ep.Port, err)
}

// newConnector constructs (but does not start) the IBKR connector from
// the supplied endpoint. Returns immediately — no network I/O.
//
// Endpoint is passed in (not read from s.endpoint) because reconnect
// rebuilds the connector against a freshly-resolved endpoint that may not
// yet be the published one — the caller decides which endpoint applies.
//
// EnableTLSFallback comes from the discovery layer, not the raw config:
// pinned tls (true or false) → strict, no fallback (issue #3). Auto →
// fallback enabled so the SDK retries the alternate mode if the primary
// gets no handshake response.
func (s *Server) newConnector(ep discover.Endpoint) (*ibkrlib.Connector, error) {
	if s.opendBroker.opend != nil {
		return nil, errNoIBKRConnector
	}
	conn := ibkrlib.DefaultConfig()
	conn.Host = ep.Host
	conn.Port = ep.Port
	conn.ClientID = ep.ClientID
	conn.Account = ep.Account
	conn.UseTLS = ep.TLS
	conn.EnableTLSFallback = ep.EnableTLSFallback
	// The daemon owns reconnect/failover through triggerReconnect and
	// reconnectFlow. Keep the low-level connection from racing that owner with
	// a second reconnect loop on the same client ID.
	conn.AutoReconnect = false
	conn.ManagedConnectionLogging = true
	conn.FXRateToBase = s.portfolioFootingFXRate

	cc := &ibkrlib.ConnectorConfig{
		PreferredClientID:        ep.ClientID,
		BaseConfig:               conn,
		OpenOrderSnapshotTimeout: s.orders.openOrderSnapshotProtocolTimeout,
	}
	connector := ibkrlib.NewConnector(cc)
	// No order ID at or under a staged order's: a second placeOrder on a
	// line that waits in TWS would change or transmit it.
	connector.RaiseOrderIDFloor(s.stagedOrderIDFloor())
	connector.SetBackendMaintenanceWindows(s.gateway.maintenanceWindows)
	connector.SetFarmTransitionLog(&s.gateway.farmTransitions)
	connector.SetBackendSessionOpen(func(at time.Time) bool { return s.gateway.gatewaySchedule.view.Load().required(at, at) })
	if s.sim.simulator {
		// The portfolio repair's pacing follows the simulator's clock.
		connector.SetAccountUpdatesClock(marketcal.SimulatedNow)
	}
	if s.cfg != nil && s.cfg.Daemon.LogCalendarMode == "scheduled" {
		connector.SetBackendLogRequired(s.gatewayLogRequired)
	}
	return connector, nil
}

// resolveMaintenanceWindows parses [gateway] maintenance_windows once for
// the daemon's lifetime. nil config means IBKR's documented North America
// defaults; an explicit empty list disables the classification.
func (s *Server) resolveMaintenanceWindows() error {
	if s.cfg == nil || s.cfg.Gateway.MaintenanceWindows == nil {
		windows, err := ibkrlib.DefaultIBKRMaintenanceWindows()
		if err != nil {
			return fmt.Errorf("default broker maintenance windows: %w", err)
		}
		s.gateway.maintenanceWindows = windows
		return nil
	}
	windows, err := ibkrlib.ParseMaintenanceWindows(s.cfg.Gateway.MaintenanceWindows)
	if err != nil {
		// A schedule typo is reported and the documented IBKR schedule runs:
		// it only annotates backend-link losses, so it never stops the daemon.
		s.addConfigIssue(config.Issue{Key: "gateway.maintenance_windows", Problem: err.Error() + "; IBKR's documented schedule is in force"})
		if windows, err = ibkrlib.DefaultIBKRMaintenanceWindows(); err != nil {
			return fmt.Errorf("default broker maintenance windows: %w", err)
		}
	}
	s.gateway.maintenanceWindows = windows
	return nil
}

// buildAttempter is the production attempter factory. Tests replace
// s.attempterFactory to inject fakes without touching the live SDK.
func (s *Server) buildAttempter(ep discover.Endpoint) connectAttempter {
	c, err := s.newConnector(ep)
	if err != nil {
		// A nil connector in this interface would be a typed nil that
		// tryOneHandshake calls. triggerReconnect keeps this path unreachable.
		return refusedAttempter{err}
	}
	return c
}

// refusedAttempter stands in for a connector the backstop refused: every call
// fails, so a path that somehow reached it connects to nothing.
type refusedAttempter struct{ err error }

func (r refusedAttempter) Start(context.Context) error { return r.err }
func (r refusedAttempter) Stop() error                 { return nil }
func (r refusedAttempter) IsConnected() bool           { return false }
func (r refusedAttempter) AccountID() string           { return "" }
func (r refusedAttempter) BackendLink() ibkrlib.BackendLinkReport {
	return ibkrlib.BackendLinkReport{}
}
func (r refusedAttempter) UsingTLS() bool                     { return false }
func (r refusedAttempter) SetMarketDataType(int) error        { return r.err }
func (r refusedAttempter) RequestAccountUpdates(string) error { return r.err }
func (r refusedAttempter) SubscribeAccountPnL(string) error   { return r.err }

// errNoIBKRConnector is the backstop refusal under another broker.
var errNoIBKRConnector = errors.New("this daemon serves another broker and holds no IBKR connector")

// runConnectAttempt is the single entry point for "do one full connect
// flow (including handshake failover across alternates) and clear
// connectInFlight when done" for Server.Start's initial attempt.
// reconnectFlow runs connectWithFailover itself under triggerReconnect's
// goroutine, which clears the same flag. Both paths setting and clearing
// one flag is what makes triggerReconnect's in-flight gate authoritative.
func (s *Server) runConnectAttempt(ctx context.Context, primary discover.Endpoint) {
	defer func() {
		s.mu.Lock()
		connected := s.connector != nil && s.connector.IsReady()
		s.gateway.lastReconnectAttemptAt = s.now()
		s.gateway.connectInFlight = false
		s.mu.Unlock()
		s.noteReconnectOutcome(ctx, connected)
	}()
	s.connectWithFailover(ctx, primary)
}

// connectWithFailover walks the primary endpoint then each alternate in
// preference order, building a fresh attempter for each and running its
// handshake under the watchdog. The first attempter to land Connected
// wins; it's published as s.connector and post-connect setup runs.
//
// Failover exists because the TCP probe in discover/ is coarse: a port
// can accept connections without its IBKR backend being ready to talk
// (e.g. Gateway is up but not logged in; API checkbox off; mid-startup).
// When both Gateway and TWS are running locally, discovery's preference
// order picks Gateway-live (4001) first, but if its handshake never
// completes, the daemon used to stay degraded forever even though TWS
// on 7496 was sitting right there in Endpoint.Alternates. This loop is
// what finally uses them.
//
// On a healthy primary the loop completes in one iteration. On an
// unhealthy primary, each failed candidate adds roughly pkg/ibkr's
// per-attempt budget (~20s with TLS fallback) before moving on — worst
// case can exceed `canary status`'s 25s budget, in which case the next
// status call surfaces the verdict.
func (s *Server) connectWithFailover(ctx context.Context, primary discover.Endpoint) {
	factory := s.gateway.attempterFactory
	if factory == nil {
		// Direct &Server{} construction (legacy tests) leaves the field
		// unset. Default to the production wrapper so the loop is
		// always callable.
		factory = s.buildAttempter
	}

	candidates := []discover.Endpoint{primary}
	for _, port := range primary.Alternates {
		alt := primary
		alt.Port = port
		alt.Alternates = nil
		candidates = append(candidates, alt)
	}

	// rejected collects the candidates whose listener ended the connection
	// before the API handshake, so the exhaustion verdict can be theirs.
	var rejected []discover.RejectedListener
	// refusals collects the process-aware verdicts for candidates whose
	// local port refused the dial, so the exhaustion verdict can be theirs.
	var refusals []string
	// notStarted collects the candidates whose Gateway answered START_API
	// without the session starting: such a listener is up and talking, so
	// the exhaustion verdict is theirs.
	var notStarted []string
	for i, cand := range candidates {
		if ctx.Err() != nil {
			return
		}
		if i > 0 {
			// WARN, not INFO: the default log level is WARN, and a port switch is
			// the one fact an operator needs when two IBKR apps are running.
			s.logger.Warnf("Failover: %s:%d did not handshake; trying alternate %s:%d (%d/%d)",
				candidates[i-1].Host, candidates[i-1].Port, cand.Host, cand.Port, i+1, len(candidates))
		}

		a := factory(cand)
		// Publish the candidate so handlers / status see the port the
		// daemon is currently talking to. The type assertion is safe in
		// production (buildAttempter returns *ibkrlib.Connector); test
		// fakes skip the s.connector publish but the loop still drives
		// the per-candidate handshake.
		if real, ok := a.(*ibkrlib.Connector); ok {
			s.loadEntitlementGaps()
			s.mu.Lock()
			memory := s.gateway.marketDataMemory
			s.mu.Unlock()
			real.InheritMarketDataMemory(memory)
			for {
				s.mu.Lock()
				expected := s.connector
				s.mu.Unlock()
				// The scheduled view stays published across candidates. Inventory
				// only widens the declaration, so the last view is never quieter
				// than the new session's; clearing it here made every failed dial
				// log at WARN all night.
				if s.withConnectorEvidencePublication(expected, real, func() {
					s.endpoint = cand
					s.gateway.lastConnectError = ""
					s.connector = real
					s.connectorEpoch++
				}) {
					break
				}
			}
			s.registerOrderLifecycleJournal(real)
			s.seedReviewedTerminalHoldings(real)
		} else {
			s.mu.Lock()
			s.endpoint = cand
			s.gateway.lastConnectError = ""
			s.mu.Unlock()
		}

		connected, rejection, refusal := s.tryOneHandshake(ctx, a, cand)
		if connected {
			s.mu.Lock()
			s.gateway.lastHandshakeFailedPort = 0
			s.mu.Unlock()
			s.postConnectSetup(a, cand)
			return
		}
		if rejection != nil {
			rejected = append(rejected, *rejection)
		}
		if refusal != "" {
			refusals = append(refusals, refusal)
		}
		if verdict := sessionStartVerdict(a, cand); verdict != "" {
			notStarted = append(notStarted, verdict)
		}
		if cand.PortOrigin == discover.OriginDiscovered {
			s.mu.Lock()
			s.gateway.lastHandshakeFailedPort = cand.Port
			s.mu.Unlock()
		}

		// This candidate failed. Unpublish it under the exclusive evidence
		// boundary before Stop, so callbacks already in flight drain against the
		// still-current identity and any callback in the unpublish-to-Stop window
		// reaches the retained receipt handler and fails closed as stale.
		if real, ok := a.(*ibkrlib.Connector); ok {
			s.withConnectorEvidencePublication(real, nil, func() {
				s.connector = nil
				s.connectorEpoch++
			})
		}
		if err := a.Stop(); err != nil {
			s.logger.Warnf("Failover: stop failed candidate %s:%d: %v", cand.Host, cand.Port, err)
		}
		if real, ok := a.(*ibkrlib.Connector); ok {
			s.forgetOrderLifecycleJournal(real)
		}
	}

	if ctx.Err() != nil {
		return
	}
	// All candidates exhausted. Publish a verdict that names what we
	// tried so `canary status` shows the user the full picture (not just
	// the original probe winner).
	names := make([]string, 0, len(candidates))
	for _, c := range candidates {
		names = append(names, fmt.Sprintf("%s:%d", c.Host, c.Port))
	}
	hint := fmt.Sprintf(
		"none of %d discovered endpoint(s) completed TWS handshake (tried %s); confirm the IBKR app you intend to use has 'Enable ActiveX and Socket Clients' on and is logged in",
		len(candidates), strings.Join(names, ", "),
	)
	var rejection *discover.RejectedListener
	sessionNotStarted := false
	if len(rejected) == len(candidates) {
		// Every listener ended the connection before the handshake: the
		// verdict is theirs, not a checkbox IB Gateway does not have.
		hints := make([]string, 0, len(rejected))
		for _, r := range rejected {
			hints = append(hints, r.Hint)
		}
		hint = strings.Join(hints, "; ")
		rejection = &rejected[0]
	} else if len(refusals) == len(candidates) {
		// Every local port refused the dial and the process list explained
		// why: the verdict is that explanation, not the handshake checklist.
		hint = strings.Join(refusals, "; ")
	} else if len(notStarted) > 0 {
		// A Gateway answered and its session did not start: the verdict is
		// what it sent, not the checklist for a listener that stays silent.
		hint = strings.Join(notStarted, "; ")
		sessionNotStarted = true
	}
	if len(refusals) != len(candidates) {
		// Something listened, or a failure was not an explained refusal: no
		// earlier reading of the process list may stretch the next dial.
		s.gateway.gatewayApp.reset()
	}
	s.mu.Lock()
	s.gateway.lastConnectError = hint
	if rejection != nil {
		s.gateway.lastPortRejection = rejection
		s.gateway.lastPortRejectionHint = hint
	}
	s.mu.Unlock()
	if sessionNotStarted {
		s.logGatewaySessionNotStarted(hint)
		return
	}
	s.logGatewayUnavailable(hint)
}

// tryOneHandshake runs a single candidate's connect under the watchdog
// and reports whether the attempter ended Connected. On failure it
// publishes the verdict to lastConnectError so `canary status` mid-failover
// shows the truth; when the listener ended the connection before the API
// handshake, the verdict is that listener's and is also returned, so the
// failover loop can advance even when pkg/ibkr's TLS-handshake retry hangs.
// When a local port refused the dial and the IBKR process list explains why,
// that explanation is the verdict and is returned as refusal.
func (s *Server) tryOneHandshake(ctx context.Context, a connectAttempter, ep discover.Endpoint) (connected bool, rejection *discover.RejectedListener, refusal string) {
	candidateCtx, candidateCancel := context.WithTimeout(ctx, perCandidateConnectBudget)
	defer candidateCancel()

	watchdogCtx, watchdogCancel := context.WithCancel(candidateCtx)
	defer watchdogCancel()
	go s.handshakeWatchdog(watchdogCtx, a, handshakeWatchdogDelay, ep)

	err := a.Start(candidateCtx)
	// Outer (daemon) ctx cancelled → shutdown raced with us; exit silently
	// so the surrounding loop's ctx check stops the iteration too.
	if ctx.Err() != nil {
		return false, nil, ""
	}
	switch {
	case err != nil && errors.Is(err, context.DeadlineExceeded):
		// Per-candidate budget expired with the SDK still in handshake
		// retry. This is the black-hole-TLS path: TCP accepted, TLS
		// ClientHello sent, no ServerHello ever arrived. Publish a
		// candidate-specific timeout hint so the user sees which port
		// burned the budget.
		hint := fmt.Sprintf("gateway %s:%d did not handshake within %s; check IB Gateway is running and 'Enable ActiveX and Socket Clients' is on",
			ep.Host, ep.Port, perCandidateConnectBudget)
		s.mu.Lock()
		s.gateway.lastConnectError = hint
		s.mu.Unlock()
		s.logGatewayUnavailable(hint)
		return false, nil, ""
	case err != nil && candidateCtx.Err() != nil:
		// SDK returned a wrapped ctx error (e.g. "tls handshake failed:
		// context deadline exceeded"). Treat as candidate-budget expiry
		// for the same reason as above.
		hint := fmt.Sprintf("gateway %s:%d did not handshake within %s; check IB Gateway is running and 'Enable ActiveX and Socket Clients' is on",
			ep.Host, ep.Port, perCandidateConnectBudget)
		s.mu.Lock()
		s.gateway.lastConnectError = hint
		s.mu.Unlock()
		s.logGatewayUnavailable(hint)
		return false, nil, ""
	case err != nil:
		hint := err.Error()
		rejection, isRejected := rejectedListener(ctx, a, err, ep)
		if isRejected {
			hint = rejection.Hint
		} else if classified, ok := s.classifyRefusedDial(ctx, ep, err); ok {
			hint, refusal = classified, classified
		}
		s.mu.Lock()
		s.gateway.lastConnectError = hint
		if isRejected {
			s.gateway.lastPortRejection, s.gateway.lastPortRejectionHint = rejection, hint
		}
		s.mu.Unlock()
		s.logGatewayUnavailable(hint)
		return false, rejection, refusal
	}

	// pkg/ibkr's pool returns success even when the underlying TCP
	// handshake hasn't completed (e.g. gateway unreachable, API socket
	// disabled). Probe IsConnected so we log the truth.
	if !a.IsConnected() {
		hint := connectorLastError(a)
		// A listener that ended the connection before the handshake gets
		// its own verdict: stable text, so the dedupe below holds across
		// cycles, and a hint for the app that owns the port instead of
		// the raw dial, setsockopt or write error the peer's reset left.
		rejection, isRejected := rejectedListener(ctx, a, nil, ep)
		notStarted := ""
		if isRejected {
			hint = rejection.Hint
		} else if notStarted = sessionStartVerdict(a, ep); notStarted != "" {
			hint = notStarted
		} else if classified, ok := s.classifyRefusedDial(ctx, ep, connectorConnectError(a)); ok {
			hint, refusal = classified, classified
		}
		if hint == "" {
			hint = fmt.Sprintf("gateway %s:%d did not complete TWS handshake; check IB Gateway is running and 'Enable ActiveX and Socket Clients' is on",
				ep.Host, ep.Port)
		}
		s.mu.Lock()
		s.gateway.lastConnectError = hint
		if isRejected {
			s.gateway.lastPortRejection, s.gateway.lastPortRejectionHint = rejection, hint
		}
		s.mu.Unlock()
		if notStarted != "" {
			s.logGatewaySessionNotStarted(hint)
		} else {
			s.logGatewayUnavailable(hint)
		}
		return false, rejection, refusal
	}
	if stateio.BrokerScopeAccountConcrete(ep.Account) {
		// managedAccounts can arrive just after the initial handshake. Stay
		// within the existing candidate budget rather than accepting no identity.
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for strings.TrimSpace(a.AccountID()) == "" {
			select {
			case <-candidateCtx.Done():
				return false, nil, ""
			case <-ticker.C:
			}
		}
		if strings.EqualFold(strings.TrimSpace(a.AccountID()), "All") || accountMismatchesConnected(ep.Account, a.AccountID()) {
			s.mu.Lock()
			s.gateway.lastConnectError = "API session does not confirm the configured account"
			s.mu.Unlock()
			return false, nil, ""
		}
	}
	return !a.BackendLink().Down, nil, ""
}

func connectorLastError(a connectAttempter) string {
	reporter, ok := a.(lastErrorReporter)
	if !ok {
		return ""
	}
	return strings.TrimSpace(reporter.LastError())
}

// rejectedListener classifies a failed connect attempt against ep. When the
// listener ended the connection before the API handshake — a reset at the
// dial, a socket option refused on a socket the peer had already shut down,
// a broken pipe on the version descriptor, or an EOF or reset in place of
// the reply — it returns the verdict for the app that owns the port and
// true. startErr is the error Start returned; when Start returned none, the
// attempter's kept connect error is consulted instead.
func rejectedListener(ctx context.Context, a connectAttempter, startErr error, ep discover.Endpoint) (*discover.RejectedListener, bool) {
	err := startErr
	if err == nil {
		err = connectorConnectError(a)
	}
	if !errors.Is(err, ibkrlib.ErrRejectedBeforeHandshake) {
		return nil, false
	}
	// A FIN before any byte reads as EOF; everything else the peer can do
	// to an accepted connection — a reset at the dial, EINVAL on the socket
	// option, a broken pipe on the write — is a reset.
	verdict := discover.ProbeReset
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		verdict = discover.ProbeClosed
	}
	r := discover.DescribeRejectedListener(ctx, ep.Host, ep.Port, verdict)
	return &r, true
}

// rejectingPorts lists the discovered ports whose listener ended the
// probe's connection before reading a byte, for the resolved-endpoint log
// line.
func rejectingPorts(ep discover.Endpoint) []int {
	ports := make([]int, 0, len(ep.Rejections))
	for _, r := range ep.Rejections {
		ports = append(ports, r.Port)
	}
	return ports
}

// gatewayUnavailableError is a read that needs the IBKR connector and has none.
// A daemon serving OpenD never has one, whether or not OpenD is up, so there the
// read is one this broker does not serve.
func (s *Server) gatewayUnavailableError() error {
	if s.opendBroker.opend != nil {
		return errIBKROnly
	}
	return s.sessionUnavailableError()
}

// sessionUnavailableError is a read through the broker seam that found no ready
// session: an outage of whichever broker the daemon serves.
func (s *Server) sessionUnavailableError() error {
	s.mu.Lock()
	lastErr := strings.TrimSpace(s.gateway.lastConnectError)
	s.mu.Unlock()
	return s.brokerUnavailable(lastErr)
}

// brokerUnavailable is the unavailable error of this daemon's broker, naming the
// gateway the reader must look at.
func (s *Server) brokerUnavailable(detail string) error {
	base := ibkrlib.ErrIBKRUnavailable
	if s.opendBroker.opend != nil {
		base = errOpenDUnavailable
	}
	if detail == "" {
		return base
	}
	return fmt.Errorf("%w: %s", base, detail)
}

// postConnectSetup runs the best-effort initialization that follows a
// successful handshake (market-data type + account-updates stream).
// Failures here are non-fatal: snapshot data still flows; only the
// streaming mark/value/P&L decoration on positions is degraded.
func (s *Server) postConnectSetup(a connectAttempter, ep discover.Endpoint) {
	s.mu.Lock()
	s.gateway.lastConnectError = ""
	s.gateway.lastPortRejection, s.gateway.lastPortRejectionHint = nil, ""
	// A completed handshake ends the outage: clear the reconnect backoff so a
	// later drop reconnects immediately instead of inheriting an escalated
	// quiet period (same reasoning as the gamma resetRetryBackoff below).
	s.gateway.reconnectFailStreak = 0
	s.gateway.gatewayApp.reset()
	s.mu.Unlock()
	s.logGatewayRecovered()
	s.logger.Infof("Connected to IB Gateway %s:%d (clientID=%d, tls=%v)",
		ep.Host, ep.Port, ep.ClientID, a.UsingTLS())

	// Default to type 2 (frozen-aware): IBKR returns live ticks for
	// entitled symbols during market hours and the last-known close
	// otherwise. Snapshot requests reliably terminate with
	// tickSnapshotEnd this way; pure live (type 1) can leave snapshots
	// hanging when the market is closed.
	if err := a.SetMarketDataType(2); err != nil {
		s.logger.Warnf("SetMarketDataType(frozen) failed: %v", err)
	}
	// One bounded read of the application's settings per session, on its own
	// socket once the main session has settled, so `canary status` can say
	// in plain words which settings differ from what Canary needs.
	go s.observeGatewaySetup(s.serverCtx)
	// A fresh handshake is the one event after which a previously
	// silent shortable feed (tick 236) can plausibly start delivering —
	// drop the market-events absence memory so the next snapshot
	// re-probes every held symbol. Same reasoning for the gamma retry
	// backoff: a farm outage ends with a reconnect, so the first compute
	// after one shouldn't sit out an escalated quiet period.
	if s.marketCaches.marketEvents != nil {
		s.marketCaches.marketEvents.clearShortableAbsence()
	}
	if s.gamma.zeroGamma != nil {
		s.gamma.zeroGamma.resetRetryBackoff()
	}
	if s.regime.regimeSnapshots != nil {
		s.regime.regimeSnapshots.AllowRefreshNow()
	}
	// Start the streaming account+portfolio subscription so position
	// rows carry live mark/value/P&L. The discovered session account can
	// be the aggregate "All" (or a multi-account list); those are not
	// account codes — TWS rejects them with error 321 and the portfolio
	// stream never starts, leaving positions empty for the entire daemon
	// lifetime. Prefer a concrete session account,
	// then the concrete scope account (config pin), then let the
	// connector resolve its bound code.
	account := strings.TrimSpace(ep.Account)
	if !stateio.BrokerScopeAccountConcrete(account) {
		account = s.currentBrokerStateScope().Account
	}
	if !stateio.BrokerScopeAccountConcrete(account) {
		account = ""
	}
	if err := a.RequestAccountUpdates(account); err != nil {
		s.logger.Warnf("RequestAccountUpdates failed (positions will lack marks): %v", err)
	}
	// Subscribe to the account-level Daily P&L stream (TWS msg 94). Failure
	// is non-fatal: account.summary keeps working without daily fields,
	// and per-position daily lookups still degrade gracefully because the
	// connector cache returns nil pointers on miss. Empty account means
	// neither the session nor the discover/config path yielded a concrete
	// one — skip the call entirely since reqPnL requires an account.
	if account != "" {
		if err := a.SubscribeAccountPnL(account); err != nil {
			s.logger.Warnf("SubscribeAccountPnL failed (account.summary will lack daily P&L): %v", err)
		}
	}

	// Load the persisted contract cache and seed the primary connector
	// BEFORE prewarm / breadth / gamma fire. Every cache hit here is
	// an IBKR rate-limit-bucket token saved: without persistence, each
	// daemon restart re-resolves all 503 SPX members + the 6 regime
	// seeds, draining IBKR's per-account reqContractDetails bucket
	// over and over. The members-hash check prunes stale entries when
	// SPX has reconstituted since the last save — added members fall
	// through to fresh resolution via the normal path.
	var real *ibkrlib.Connector
	if r, ok := a.(*ibkrlib.Connector); ok {
		real = r
	}
	s.seedFromContractStore(real)
	s.registerOrderLifecycleJournal(real)

	// Order-journal broker reconcile: a settle-delayed one-shot on EVERY
	// successful (re)connect — each reconnect is exactly when a terminal
	// callback may have been missed — plus a Once-gated standing loop.
	// Both live off serverCtx so daemon shutdown stops them.
	if s.serverCtx != nil {
		s.kickEdgeRebuild()
		go func(ctx context.Context) {
			select {
			case <-ctx.Done():
			case <-s.after(orderReconcileConnectDelay):
				s.reconcileOrderJournalWithBroker(ctx)
			}
		}(s.serverCtx)
		s.orders.orderReconcileLoopStarted.Do(func() {
			go s.runOrderReconcileLoop(s.serverCtx)
		})
	}

	// Spawn the periodic save loop. Guarded by contractCacheSaveStarted
	// so reconnect-driven postConnectSetup re-runs don't multiply the
	// goroutine. The loop runs for the daemon's lifetime, picking up
	// new resolutions from both connectors every minute.
	if s.marketCaches.contractStore != nil && s.serverCtx != nil {
		s.marketCaches.contractCacheSaveStarted.Do(func() {
			go s.contractCacheSaveLoop(s.serverCtx)
		})
	}

	// Pre-warm contract-details cache for the regime-dashboard symbols
	// in the background. Without this the first regime call after startup
	// races its parallel fetchers against fresh contract resolution —
	// confirmed observed at v0.22.0, with five fetchers then: the first
	// cold call returned with hyg_50dma and weekly_change_pct missing; the
	// second call (caches warm) returned all fields. Pre-warming
	// eliminates the variance without changing the regime request path.
	//
	// Sentinel set HERE (before `go`), not inside the goroutine: a
	// status RPC arriving in the brief window between this function
	// returning and the goroutine being scheduled would otherwise see
	// Connected=true but no background tasks. The goroutine's deferred
	// Store(false) is the load-bearing clear.
	s.regime.regimePrewarming.Store(true)
	go s.prewarmRegimeSymbols()

	// Stand up the dedicated bulk-historical IBKR client BEFORE
	// launching breadth.Run(). The scheduler's cold-start bootstrap
	// fan-outs 500 historical-bar fetches and would otherwise read
	// nil from breadthGatewayConnector on every leg until the bulk
	// handshake lands. Synchronous start (12-s ceiling) blocks
	// postConnectSetup briefly; in exchange, breadth.Run() launches
	// with a guaranteed-or-nil view of the bulk connector.
	//
	// Runs on EVERY successful primary handshake, not once per process.
	// A reconnect is the moment the bulk lane most needs rebuilding:
	// whatever killed the primary's socket almost always killed cid=16
	// alongside it. claimBreadthConnect makes the repeat a no-op when
	// the lane is already healthy, which is what the old sync.Once was
	// really there to guarantee.
	//
	// The 12-s ceiling therefore now bounds reconnects too, not just
	// the first connect. It only binds when the second cid cannot be
	// seated at all; a healthy local gateway seats it in about a
	// second, which is what the reconnect path actually costs.
	if s.breadthLane.breadth != nil && s.serverCtx != nil && s.claimBreadthConnect() {
		s.breadthConnectFlow(s.serverCtx, ep)
	}

	// Launch the breadth scheduler now that the gateway has handshaken.
	// The cold-start bootstrap inside Run() fan-outs 500 historical-bar
	// fetches via the bulk connector started above and would fail-and-
	// poison the cache if either connector weren't ready yet (v0.27.0
	// regression — see engine.finalise's minimum-coverage guard). The Once
	// guard means a reconnect-driven second postConnectSetup is a no-op
	// rather than spawning a duplicate scheduler loop.
	//
	// MarkPendingBootstrap is called BEFORE `go` so a status RPC arriving
	// in the goroutine-spawn window sees breadth-spx in BackgroundTasks
	// when a bootstrap Refresh is about to fire. No-op when the cached
	// snapshot is fresh enough that Run() would skip straight to the
	// daily-tick wait — so the flag never sticks.
	if s.breadthLane.breadth != nil && s.serverCtx != nil {
		s.breadthLane.breadthStarted.Do(func() {
			s.breadthLane.breadth.MarkPendingBootstrap()
			go s.breadthLane.breadth.Run(s.serverCtx)
		})
	}

	// Launch the runtime members refresher alongside the breadth
	// scheduler. The refresher's Run() no-ops immediately when the
	// pin gates fire — keeps the start path uniform regardless of
	// config. Once-guarded so reconnect-driven second postConnectSetup
	// is a no-op rather than spawning a duplicate ticker loop.
	if s.breadthLane.membersRefresher != nil && s.serverCtx != nil {
		s.breadthLane.membersRefresherStarted.Do(func() {
			go s.breadthLane.membersRefresher.Run(s.serverCtx)
		})
	}

	// Prewarm dealer zero-gamma for the first brief/rulebook/app consumer.
	// The Once gates the initial kick; kickOrJoin only acquires the in-flight
	// compute synchronously and does not wait for completion.
	if s.gamma.zeroGamma != nil && s.serverCtx != nil {
		s.gamma.gammaStarted.Do(func() {
			s.prewarmZeroGamma(s.serverCtx)
		})
		s.gamma.gammaRefreshStarted.Do(func() {
			go s.runGammaRefreshLoop(s.serverCtx)
		})
	}
	// Kick the proposal engine for an immediate refresh now that the
	// session is handshaken and RequestAccountUpdates (above) has started
	// the portfolio stream. Without this a reconnect after an outage
	// leaves the protection panel serving the stale snapshot until the
	// backed-off timer fires (a gateway back at 10:53 left the panel stale
	// until 10:59:15). Ordered last so the kicked refresh races
	// as little of the post-handshake setup as possible; the engine's
	// positions_pending guard covers the residual window where the
	// portfolio burst hasn't landed yet.
	s.engines.tradeProposals.Kick()
	if s.engines.opportunities != nil {
		s.engines.opportunities.Kick()
	}

	// Latch the postConnectSetup-done barrier. handleStatusHealth gates
	// its Connected field on this so a status RPC arriving in the brief
	// window between c.ready flipping true (set by the connection read
	// loop in pkg/ibkr) and the synchronous sentinel-setting above
	// finishing reports Connected=false — the CLI keeps polling and the
	// first user-visible response shows the full background-task list.
	s.seedSimulatedEvidence()
	s.gateway.postConnectSetupDone.Store(true)
	s.wakeRegimeRefreshOnBrokerReady()
	// The evaluator starts before the gateway handshake so daemon startup never
	// depends on an app process. Wake it now that account and portfolio streams
	// have been requested; a later Regime publication supplies another
	// coalesced wake after market authority advances.
	s.wakeStressEvaluation()
}

// prewarmZeroGamma kicks the first dealer zero-gamma compute of a
// daemon's lifetime so the first regime snapshot or gamma.zero_spx read
// doesn't block on the cold compute. Mirrors handleGammaZeroSPX's
// compute closure construction (connector + normalized default params
// + production leg fetcher) so the prewarm result and a subsequent
// user-triggered compute are interchangeable from the cache's
// perspective.
//
// No sequencing against breadth: with breadth running on a dedicated
// bulk-historical client (separate clientID, separate rate-limit
// budget), the two fan-outs no longer share the primary's 40-msg/sec
// or 60-historical/10-min budgets. Gamma can prewarm concurrently
// with breadth's cold-start refresh and still finish in its normal
// ~20 s wall-clock.
//
// Returns silently on connector unavailability — postConnectSetup
// runs after handshake so the connector is normally ready, but a
// race against immediate disconnect shouldn't crash startup. The
// next user-triggered kickOrJoin will kick the compute instead.
func (s *Server) prewarmZeroGamma(ctx context.Context) {
	s.kickZeroGamma(ctx, "startup")
}

const gammaRefreshPollInterval = time.Minute

func (s *Server) runGammaRefreshLoop(ctx context.Context) {
	ticker := time.NewTicker(gammaRefreshPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if gammaClassifySession(time.Now()) == rpc.SessionClosed {
			continue
		}
		s.kickZeroGamma(ctx, "scheduler")
	}
}

func (s *Server) kickZeroGamma(ctx context.Context, caller string) {
	c := s.gatewayConnector()
	if c == nil {
		if !s.logGatewayDependency("gamma gateway connector unavailable, skipping compute") {
			s.logger.Warnf("gamma %s: gateway connector unavailable, skipping compute", caller)
		}
		return
	}
	params := normalizeGammaParams(rpc.GammaZeroParams{})
	// Startup prewarm builds the canonical combined cache so the first
	// user-driven gamma.zero_spx read (default scope) hits ready instead of
	// kicking another multi-minute fan-out. computeGammaCombined holds
	// SPY then SPX serially via runUnderlyingPhase, and degrades to
	// SPY-only with a structured warning when SPX is unreachable (or to
	// SPX-only when SPY is) — the same path the handler uses for
	// scope="spy+spx". Refcounted
	// Holds via subManager so a concurrent regime snapshot on either
	// symbol is safe.
	compute := func(bgCtx context.Context, prog *atomic.Int32) (*rpc.GammaZeroComputed, error) {
		return computeGammaCombined(bgCtx, s, c, params, prog)
	}
	if _, fresh := s.gamma.zeroGamma.kickOrJoin(ctx, rpc.GammaZeroScopeCombined, time.Now(), computeETA, compute); fresh {
		s.logger.Infof("gamma %s: kicked compute (scope=combined)", caller)
	}
}

// regimeSymbolSeed is the static fallback used by prewarmRegimeSymbols
// when the gateway's reqContractDetails is unresponsive (per-account
// rate limit, post-restart cold state, or any other transient
// silence). These conIDs identify the spot instruments by their IBKR
// contract identity, which is stable across years for spot ETFs/FX/CBOE
// indices — observed unchanged in the daemon log over weeks. A live
// gateway response always wins over a seeded value (the
// SeedContractDetails guard refuses to overwrite a non-zero entry), so
// the seed is purely a fallback for the broken-gateway case. If IBKR
// ever renumbers one of these (extremely rare for spot instruments),
// the only symptom is the regime row's historical-derived field going
// stale until someone updates the constant.
var regimeSymbolSeed = map[string]ibkrlib.ContractDetailsLite{
	"VIX":     {Symbol: "VIX", ConID: 13455763, Exchange: "CBOE", PrimaryExch: "CBOE"},
	"VIX3M":   {Symbol: "VIX3M", ConID: 47511905, Exchange: "CBOE", PrimaryExch: "CBOE"},
	"HYG":     {Symbol: "HYG", ConID: 43652089, Exchange: "SMART", PrimaryExch: "ARCA"},
	"SPY":     {Symbol: "SPY", ConID: 756733, Exchange: "SMART", PrimaryExch: "ARCA"},
	"USD.JPY": {Symbol: "USD", ConID: 15016059, Exchange: "IDEALPRO", PrimaryExch: "IDEALPRO"},
	// SPX anchors the zero-gamma compute (Indicator 4). Without a
	// seeded underlying conID, the compute's first step — fetching
	// the option chain — can stall on the same reqContractDetails
	// silence that blocks the historical fetchers above.
	"SPX": {Symbol: "SPX", ConID: 416904, Exchange: "CBOE", PrimaryExch: "CBOE"},
}

// prewarmRegimeSymbols populates the connector's contract-details
// cache for the verified regime-dashboard symbols so the first
// user-initiated regime call's historical fetches don't depend on a
// fresh reqContractDetails round-trip.
//
// Two layers, applied in order:
//
//  1. Seed each symbol from regimeSymbolSeed (above) — fast and works
//     even when the gateway's reqContractDetails is silent (rate
//     limit, cold state). Without this the seed, a slow / wedged
//     reqContractDetails leaves hyg_50dma and weekly_change_pct
//     missing for the entire daemon lifetime.
//
//  2. Fire FetchContractDetails in parallel anyway. On a healthy
//     gateway the live response overwrites the seed in
//     SeedContractDetails' caller (the cleanup goroutine's "ConID==0
//     can be overwritten" guard ensures live wins over seed). On a
//     degraded gateway the live request times out at 30 s but the
//     seed remains in place, and the regime row still ranks.
//
// USD.JPY normalises to the IDEALPRO FX-pair contract via the same
// classifySymbol path the regime USD/JPY fetcher uses; the seed entry
// is keyed on the dotted-pair form so the look-up matches.
func (s *Server) prewarmRegimeSymbols() {
	// Clear the sentinel on every exit path. The matching Set is in the
	// caller (postConnectSetup) BEFORE the `go` so a status RPC arriving
	// during the goroutine-spawn window sees the in-flight prewarm.
	// The connector nil-return below depends on this defer running.
	defer s.regime.regimePrewarming.Store(false)
	c := s.gatewayConnector()
	if c == nil {
		return
	}
	syms := []string{"VIX", "VIX3M", "HYG", "SPY", "USD.JPY", "SPX"}
	for _, sym := range syms {
		if seed, ok := regimeSymbolSeed[sym]; ok {
			c.SeedContractDetails(sym, seed)
		}
	}
	var wg sync.WaitGroup
	for _, sym := range syms {
		wg.Go(func() {
			// 30 s budget per symbol. Empirically a healthy
			// weekday gateway resolves contract details in well
			// under a second; weekend/frozen state can stretch
			// past 20 s for some symbols (observed: HYG at 21 s
			// post-connect). The pre-warm goroutine is
			// fire-and-forget and doesn't gate any user-facing
			// path, so a generous budget here is cheap and the
			// payoff (first regime call lands without 5-way
			// contract-resolve contention) is real.
			if _, err := c.FetchContractDetails(sym, 30*time.Second); err != nil {
				s.logger.Warnf("regime pre-warm: %s contract details: %v (using seeded conID)", sym, err)
			}
		})
	}
	wg.Wait()
	s.logger.Infof("regime pre-warm: contract cache primed for %v", syms)
}

// handshakeWatchdog publishes a degraded-state hint to lastConnectError if
// the gateway hasn't connected by `delay`. Tests drive it with a fake
// attempter.
//
// The gate (s.lastConnectError == "") avoids clobbering a real error that
// the main path may have already set. The success branch in
// connectWithFailover clears the hint when the connect eventually
// lands (e.g. via the SDK's TLS fallback retry) — so the watchdog is
// informational only, not authoritative.
//
// A Gateway that accepted the API connection and answered while the session
// did not start gets what it sent as the hint. The silent-listener checklist
// once blamed the Gateway's settings all evening while the Gateway
// sent thirteen startup messages and the ten-message startup read failed.
func (s *Server) handshakeWatchdog(ctx context.Context, a connectAttempter, delay time.Duration, ep discover.Endpoint) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(delay):
	}
	if a.IsConnected() {
		return
	}
	hint := sessionStartVerdict(a, ep)
	notStarted := hint != ""
	if !notStarted {
		hint = fmt.Sprintf(
			"gateway %s:%d not responding to TWS handshake within %s; check IB Gateway is running and 'Enable ActiveX and Socket Clients' is on",
			ep.Host, ep.Port, delay,
		)
	}
	s.mu.Lock()
	if s.gateway.lastConnectError == "" {
		s.gateway.lastConnectError = hint
	}
	s.mu.Unlock()
	if notStarted {
		s.logGatewaySessionNotStarted(hint)
		return
	}
	s.logGatewayUnavailable(hint)
}

// reconnectBackoffBase / reconnectBackoffMax bound the quiet period between
// reconnect attempts. The cap is deliberately below the CLI's
// handshakeWaitBudget (25s) so a user moving IBKR from Gateway to TWS still
// recovers within a single `canary status` invocation.
const (
	reconnectBackoffBase = time.Second
	reconnectBackoffMax  = 15 * time.Second
)

// reconnectBackoff converts a consecutive-failed-reconnect count into the
// minimum spacing before the next attempt may start: 1s, 2s, 4s, 8s, then
// capped at reconnectBackoffMax. Reconnection is demand-driven — every read
// handler that finds the connector down calls triggerReconnect, and a dead
// gateway refuses the dial instantly, so without this gate a multi-hour
// outage retries as fast as callers poll (~2.6/s → 66,900 attempts over a 7h
// outage, each emitting an identical connect-failure
// line). Mirrors gammaRetryBackoff. The d <= 0 branch guards shift overflow
// on absurd streaks.
func reconnectBackoff(streak int) time.Duration {
	if streak <= 1 {
		return reconnectBackoffBase
	}
	d := reconnectBackoffBase << (streak - 1)
	if d <= 0 || d > reconnectBackoffMax {
		return reconnectBackoffMax
	}
	return d
}

// reconnectAllowed reports whether enough quiet time has elapsed since the
// last reconnect attempt to start another, given the current consecutive-
// failure streak. streak 0 is always allowed so a fresh gateway drop
// reconnects immediately; the spacing is measured from attempt start, so a
// slow handshake already counts as its own quiet period. Caller must hold
// s.mu. Mirrors gammaSlot.retryAllowed.
func (s *Server) reconnectAllowed(now time.Time) bool {
	if s.gateway.reconnectFailStreak == 0 {
		return true
	}
	return now.Sub(s.gateway.lastReconnectAttemptAt) >= s.gateway.gatewayApp.quietPeriod(s.gateway.reconnectFailStreak)
}

// triggerReconnect launches a rediscover+reconnect attempt in a
// background goroutine if (a) no connect attempt is already in flight,
// (b) the daemon is not already healthy (or AUTO discovery is due to look
// for another listener after a lost backend link), and (c) the reconnect
// backoff's quiet period has elapsed. Returns true iff a fresh attempt
// was started.
//
// The motivation is the AUTO discovery flow: discovery only ran once at
// daemon startup, and after a failed handshake the endpoint stayed pinned
// to the original probe winner forever. If the user closes IB Gateway
// (4001) and starts TWS (7496) instead, the daemon would render
// "degraded — gateway not connected" against 4001 indefinitely. Calling
// this from `gatewayConnector()` and from `handleStatusHealth` means each
// new request kicks off a rediscover, picks up the new listener, and
// recovers without a daemon restart.
//
// We clear lastConnectError when claiming the in-flight slot so the
// existing CLI status loop (which polls until either Connected or
// LastError != "") treats the recovery attempt as "in flight" and waits
// for a verdict — exactly the same UX as the initial connect path.
func (s *Server) triggerReconnect() bool {
	if s.opendBroker.opend != nil {
		// The one gate for all six callers: reconnectFlow probes the IBKR ports
		// before any connector exists, so it must never start under another broker.
		return false
	}
	s.mu.Lock()
	if s.gateway.connectInFlight {
		s.mu.Unlock()
		return false
	}
	// IsReady, not IsConnected: TCP-up is not enough. If the connector
	// landed in the {ready=false, conn=true} state (handlers cleared
	// during a transient gateway hiccup), we must re-establish — and the
	// only way out is to tear the old TCP socket down in reconnectFlow.
	if s.connector != nil && s.connector.IsReady() &&
		!autoBackendRediscoveryDue(s.cfg.Gateway.Port != nil, s.connector.BackendLink(), s.now()) {
		s.mu.Unlock()
		return false
	}
	if s.serverCtx == nil || s.serverCtx.Err() != nil {
		// Server.Start hasn't run yet, the daemon has already begun
		// shutting down, or this Server was constructed outside the
		// normal lifecycle (e.g. in a test that doesn't go through
		// Start). Nothing to do.
		s.mu.Unlock()
		return false
	}
	// Backoff gate: while the gateway is down every read handler that funnels
	// through gatewayConnector() calls this, and a refused dial returns
	// instantly, so absent a throttle the retries flood the log. Skip (never
	// sleep — this runs on the request hot path) while inside the current
	// failure streak's quiet period; the next poll after it elapses starts the
	// real attempt.
	now := s.now()
	if !s.reconnectAllowed(now) {
		s.mu.Unlock()
		return false
	}
	s.gateway.connectInFlight = true
	s.gateway.lastReconnectAttemptAt = now
	s.gateway.lastConnectError = ""
	s.gateway.gatewayApp.consumeAppeared()
	ctx := s.serverCtx
	s.mu.Unlock()

	go func() {
		defer func() {
			s.mu.Lock()
			s.gateway.connectInFlight = false
			s.mu.Unlock()
		}()
		s.reconnectFlow(ctx)
	}()
	return true
}

// reconnectFlow tears down any existing connector, re-runs port
// discovery, builds a fresh connector against whichever endpoint the
// probe winner produces, and runs the handshake. Caller must have
// already claimed connectInFlight; this function does not manage the
// flag itself (the goroutine wrapper in triggerReconnect does).
//
// Tearing down the old connector is required: pkg/ibkr's pool can't be
// "restarted" against a different host/port, and we may genuinely need
// to switch (e.g. GW on 4001 → TWS on 7496). Stop is idempotent and
// safe even when the old connector never finished its first handshake.
// The one exception: when a ready connector only lost its backend link
// under AUTO discovery, the flow first looks for another listener and
// returns without tearing anything down when there is none or the link
// has come back meanwhile.
func (s *Server) reconnectFlow(ctx context.Context) {
	s.mu.Lock()
	old, oldEndpoint := s.connector, s.endpoint
	s.mu.Unlock()
	// A local API can keep answering after losing its broker login. In Auto,
	// try another listener first; do not tear down the only remaining socket.
	var ep discover.Endpoint
	var derr error
	backendFailover := old != nil && old.IsReady() &&
		autoBackendRediscoveryDue(s.cfg.Gateway.Port != nil, old.BackendLink(), s.now())
	if backendFailover {
		ep, derr = discover.Resolve(ctx, partialFromConfig(s.cfg.Gateway))
		var alternate bool
		ep, alternate = preferAlternateEndpoint(ep, oldEndpoint.Port)
		if derr != nil || !alternate {
			s.noteReconnectOutcome(ctx, false)
			return
		}
		if !old.BackendLink().Down {
			return
		}
	}
	// A set-up session that ended is the incident this daemon owns: one line
	// with the cause opens it here, and postConnectSetup's recovery line
	// closes it; both follow the duty schedule. The wire layer logs the loss
	// at debug (ManagedConnectionLogging). A backend failover is announced by
	// the connector (1100), and a session the answer-path supervisor dropped
	// was announced there. The wire layer no longer warns three times per
	// client, off duty included, without an incident line.
	if old != nil && !old.IsReady() && s.gateway.postConnectSetupDone.Load() {
		if cause := old.SessionLossCause(); !errors.Is(cause, errAnswerPathRedial) {
			detail := "IBKR API session lost"
			if cause != nil {
				detail += ": " + cause.Error()
			}
			s.logGatewayUnavailable(detail)
		}
	}
	s.withConnectorEvidencePublication(old, nil, func() {
		s.connector = nil
		s.connectorEpoch++
	})
	if old != nil {
		memory := old.ExportMarketDataMemory()
		s.mu.Lock()
		s.gateway.marketDataMemory = memory
		s.mu.Unlock()
		s.persistEntitlementGaps(memory)
		if err := old.Stop(); err != nil {
			s.logger.Warnf("Reconnect: stop old connector: %v", err)
		}
		s.forgetOrderLifecycleJournal(old)
	}

	if !backendFailover {
		ep, derr = discover.Resolve(ctx, partialFromConfig(s.cfg.Gateway))
		if derr == nil {
			ep = s.demoteHandshakeFailedPort(ep)
		}
	}
	if derr == nil {
		if warning, log := s.noteMultipleListeners(ep); log {
			s.logger.Warnf("%s", warning)
		}
	}
	endpointSig := fmt.Sprintf("%s:%d tls=%v", ep.Host, ep.Port, ep.TLS)
	s.mu.Lock()
	s.endpoint = ep
	if derr != nil {
		s.gateway.lastConnectError = derr.Error()
	}
	// Dedupe the "endpoint resolved" INFO: with a pinned port this resolves to
	// the same endpoint every reconnect cycle, so log once per changed endpoint
	// and demote identical repeats to Debug. Captured under the lock as a local
	// so the log decision can't race a concurrent reconnect.
	endpointChanged := false
	if derr == nil {
		endpointChanged = s.gateway.lastEndpointResolvedSig != endpointSig
		s.gateway.lastEndpointResolvedSig = endpointSig
	}
	s.mu.Unlock()
	if derr != nil {
		// Nothing listened on any local candidate port. The discovery error
		// already carries the process-aware wording; the classification
		// only sets the pacing.
		_, _ = s.classifyClosedLocalPort(ctx, ep)
		// Failed discovery participates in the same episode as handshakes.
		s.logGatewayUnavailable(derr.Error())
		s.noteReconnectOutcome(ctx, false)
		return
	}
	const endpointFormat = "Reconnect: endpoint resolved: %s:%d (port=%s, tls=%v %s, alternates=%v, rejecting=%v)"
	if endpointChanged {
		s.logger.Infof(endpointFormat, ep.Host, ep.Port, ep.PortOrigin, ep.TLS, ep.TLSOrigin, ep.Alternates, rejectingPorts(ep))
	} else {
		s.logger.Debugf(endpointFormat, ep.Host, ep.Port, ep.PortOrigin, ep.TLS, ep.TLSOrigin, ep.Alternates, rejectingPorts(ep))
	}

	s.connectWithFailover(ctx, ep)
	// connectWithFailover publishes a ready connector on success (and
	// postConnectSetup zeroes the streak); if we are still not ready this
	// cycle failed — bump the streak so triggerReconnect's backoff paces the
	// next attempt.
	s.mu.Lock()
	connected := s.connector != nil && s.connector.IsReady()
	s.mu.Unlock()
	s.noteReconnectOutcome(ctx, connected)
}

// demoteHandshakeFailedPort moves the port that failed the previous cycle's
// handshake behind its alternates. Discovery orders listeners by port number,
// so an IB Gateway left at its login screen on 4001 would otherwise be tried
// before the TWS that holds the login on 7496, every cycle, for the full
// handshake budget. A pinned port and a sole listener are left alone.
func (s *Server) demoteHandshakeFailedPort(ep discover.Endpoint) discover.Endpoint {
	s.mu.Lock()
	failed := s.gateway.lastHandshakeFailedPort
	s.mu.Unlock()
	if failed == 0 {
		return ep
	}
	demoted, _ := preferAlternateEndpoint(ep, failed)
	return demoted
}

// noteMultipleListeners returns the one-time warning that more than one local
// IBKR API port answered the probe. IBKR grants one login per user, so two
// listeners mean one app is signed in and the other is waiting at its login
// screen; the daemon can only find out which by handshaking. The warning
// repeats only when the set of listeners changes, and clears when it shrinks
// to one so a later recurrence is reported again.
func (s *Server) noteMultipleListeners(ep discover.Endpoint) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ep.PortOrigin != discover.OriginDiscovered || len(ep.Alternates) == 0 {
		s.gateway.lastMultiListenerSig = ""
		return "", false
	}
	ports := append([]int{ep.Port}, ep.Alternates...)
	sig := fmt.Sprintf("%s %v", ep.Host, ports)
	if sig == s.gateway.lastMultiListenerSig {
		return "", false
	}
	s.gateway.lastMultiListenerSig = sig
	return fmt.Sprintf("Two IBKR API listeners on %s (ports %v): IBKR allows one login per user, so one app holds the session and the other is waiting at its login screen. Trying %d first and the rest on handshake failure; quit the app you are not using to avoid a handshake wait on every reconnect.", ep.Host, ports, ep.Port), true
}

// noteReconnectOutcome records the result of a reconnect cycle for the backoff
// gate: a failed cycle bumps reconnectFailStreak so triggerReconnect paces the
// next attempt. A successful handshake is handled by postConnectSetup, which
// zeroes the streak; a cycle cut short by daemon shutdown is ignored. Caller
// must not hold s.mu.
func (s *Server) noteReconnectOutcome(ctx context.Context, connected bool) {
	if connected || ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	s.gateway.reconnectFailStreak++
	s.mu.Unlock()
}

// stopConnector tears down the IBKR connector and forgets it. Idempotent.
// It unpublishes the connector under s.mu (and its evidence boundary)
// before calling Stop, so handlers reading s.connector via
// gatewayConnector() never receive a connector mid-Stop.
func (s *Server) stopConnector() {
	s.mu.Lock()
	c := s.connector
	s.mu.Unlock()
	if c != nil {
		// The successor inherits remembered entitlement gaps so a reconnect
		// does not re-probe them at warning level.
		memory := c.ExportMarketDataMemory()
		s.mu.Lock()
		s.gateway.marketDataMemory = memory
		s.mu.Unlock()
		s.persistEntitlementGaps(memory)
	}
	s.withConnectorEvidencePublication(c, nil, func() {
		s.connector = nil
		s.connectorEpoch++
	})
	if c == nil {
		return
	}
	if err := c.Stop(); err != nil {
		s.logger.Warnf("Connector.Stop: %v", err)
	}
	s.forgetOrderLifecycleJournal(c)
}
