// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/discover"
	"github.com/osauer/canary/v5/internal/rpc"
)

func (s *Server) handleTradingStatus() *rpc.TradingStatus {
	s.mu.Lock()
	ep := s.endpoint
	s.mu.Unlock()
	status := s.tradingStatus(ep)
	if s.opendBroker.opend == nil {
		status.BrokerPermissions = s.orders.brokerPermissions.view(s.currentBrokerStateScope())
	}
	return &status
}

func (s *Server) tradingStatus(ep discover.Endpoint) rpc.TradingStatus {
	return s.tradingStatusWithWriteProjection(ep, true)
}

// tradingStatusForCancel omits the runtime control projection. Cancellation
// must remain available while a human freeze/limit commit is in progress; the
// cancel authorization path applies every non-control blocker separately.
//
//lint:ignore U1000 Used by trading-tag broker writes.
func (s *Server) tradingStatusForCancel(ep discover.Endpoint) rpc.TradingStatus {
	return s.tradingStatusWithWriteProjection(ep, false)
}

func (s *Server) tradingStatusWithWriteProjection(ep discover.Endpoint, includeWriteProjection bool) rpc.TradingStatus {
	return s.tradingStatusFor(ep, includeWriteProjection, false)
}

// stagingTradingStatus is the trading status on the staging gate: where
// config.toml does not enable trading, the account staging is tied to stands
// in for the mode and the pins (order_staging.go). It is read only by the
// staging review, order.stage and the journal's binding of a transmitted
// staged order's reports, never by a placing path.
func (s *Server) stagingTradingStatus(ep discover.Endpoint) rpc.TradingStatus {
	return s.tradingStatusFor(ep, false, true)
}

func (s *Server) tradingStatusFor(ep discover.Endpoint, includeWriteProjection, staging bool) rpc.TradingStatus {
	if s != nil {
		// These hooks are exercised only by the trading-tag write tests, but
		// Server is compiled in the default read-only build too.
		_ = s.testSeams.orderReserveBrokerID
		_ = s.testSeams.orderPlaceBroker
		_ = s.testSeams.orderCancelBroker
		_ = s.testSeams.optionExerciseBroker
		_ = s.testSeams.orderWriteBindingForTest
		_ = s.testSeams.orderWriteBeforeBrokerSend
	}
	var cfg config.Resolved
	if s != nil && s.cfg != nil {
		cfg = *s.cfg
	}
	if staging {
		cfg = s.stagingConfig(cfg)
	}
	tr := cfg.Trading.WithDefaults()

	host := ep.Host
	if host == "" {
		host = cfg.Gateway.HostOrDefault()
	}
	port := ep.Port
	if port == 0 && cfg.Gateway.Port != nil {
		port = *cfg.Gateway.Port
	}
	account := cfg.Gateway.Account
	if account == "" {
		account = ep.Account
	}
	clientID := ep.ClientID
	if clientID == 0 {
		clientID = cfg.Gateway.ClientIDOrDefault()
	}

	status := rpc.TradingStatus{
		Mode:           tr.Mode,
		GatewayHost:    host,
		GatewayPort:    port,
		Endpoint:       endpointString(host, port),
		PortOrigin:     string(ep.PortOrigin),
		Account:        account,
		AccountOrigin:  originPinnedOrAuto(cfg.Gateway.Account != ""),
		ClientID:       clientID,
		ClientIDOrigin: originPinnedOrDefault(cfg.Gateway.ClientID != nil),
		MCPTrading:     rpc.TradingMCPDisabled,
		LiveOverride:   rpc.TradingLiveOverrideBlocked,
	}
	if s != nil && s.opendBroker.opend != nil {
		status.Broker = string(broker.KindOpenD)
		status.Account = strings.TrimSpace(cfg.OpenD.Account)
		status.AccountOrigin = originPinnedOrAuto(status.Account != "")
		status.AccountMode = s.opendBroker.opend.Scope().Mode
		status.GatewayHost = cfg.OpenD.HostOrDefault()
		status.GatewayPort = cfg.OpenD.PortOrDefault()
		status.Endpoint = endpointString(status.GatewayHost, status.GatewayPort)
		status.PortOrigin = string(discover.OriginFor(cfg.OpenD.Port != nil))
		status.ClientID = 0
		status.ClientIDOrigin = ""
		account = status.Account
	}
	status.BrokerCapabilities = s.brokerCapabilities()
	if status.PortOrigin == "" {
		if cfg.Gateway.Port != nil {
			status.PortOrigin = string(discover.OriginPinned)
		} else {
			status.PortOrigin = string(discover.OriginDiscovered)
		}
	}
	if s != nil {
		// Freeze engages in every mode, so it is reported before the
		// disabled-mode return; one snapshot keeps the flag and its
		// generation consistent with each other.
		controls := s.policies.platformSettings.snapshot()
		status.Freeze = controls.Trading.Freeze != nil && *controls.Trading.Freeze
		status.TradingControlGeneration = controls.TradingControlGeneration
	}
	if tr.Mode == config.TradingModeDisabled {
		return status
	}
	if s != nil {
		// The order limits in force, so every surface states the cap and
		// how it is bound; missing keys refuse previews, not the status.
		status.OrderLimits = new(s.orderLimitsInForce(""))
	}

	add := func(code, message, action string) {
		status.Blockers = append(status.Blockers, rpc.TradingBlocker{
			Code:    code,
			Message: message,
			Action:  action,
		})
	}
	if blocker, blocked := s.authorityTradingBlocker(); blocked {
		status.Blockers = appendTradingBlockerOnce(status.Blockers, blocker)
	}
	summary, journalErr := s.orderJournalSummary()
	if journalErr != nil {
		add("order_journal_unavailable", "order writes require a writable local order journal", "Fix the XDG state directory permissions before enabling trading.")
	} else {
		status.OpenOrders = summary.OpenOrders
		status.LastOrderEvent = summary.LastEvent
	}
	opend := s != nil && s.opendBroker.opend != nil
	if opend {
		if !s.opendBroker.opend.Connector().IsReady() {
			add("gateway_unavailable", "order preview and broker writes require a connected OpenD session", "Run `canary status` and wait for OpenD to be ready.")
		}
	} else if !s.tradingGatewayReady() {
		add("gateway_unavailable", "order preview and broker writes require a connected IBKR Gateway/TWS session", "Run `canary status` and wait for the gateway handshake to complete.")
	}

	switch tr.Mode {
	case config.TradingModePaper, config.TradingModeLive:
	default:
		add("invalid_mode", fmt.Sprintf("trading mode %q is invalid", tr.Mode), "Set [trading].mode to disabled, paper, or live.")
	}
	connectedAccount := s.connectedGatewayAccount()
	if strings.TrimSpace(connectedAccount) == "" || strings.EqualFold(strings.TrimSpace(connectedAccount), "All") {
		add("gateway_account_unconfirmed", "the broker session has not confirmed the authorized account", "Wait for the broker account handshake before trading.")
	}
	pin := cfg.Gateway.Account
	if opend {
		pin = strings.TrimSpace(cfg.OpenD.Account)
		// The session's account list either reports the pin or it does not;
		// OpenD assigns the connection itself, so there is no client id to pin.
		if strings.TrimSpace(connectedAccount) == "" && s.opendBroker.opend.Connector().Health().Connected {
			add("gateway_account_mismatch", opendUnscopedWords(s.opendBroker.opend.Connector().Health()), "Set [opend] account to an account OpenD lists.")
		}
	} else if cfg.Gateway.Account == "" {
		add("gateway_account_unpinned", "order submission requires a pinned account", "Set [gateway].account.")
	} else if strings.EqualFold(strings.TrimSpace(cfg.Gateway.Account), "All") {
		add("gateway_account_not_concrete", "order preview requires a concrete IBKR account, not the aggregate account \"All\"", "Pin the paper/live account code shown by TWS, such as a DU paper account.")
	} else if accountMismatchesConnected(cfg.Gateway.Account, connectedAccount) {
		add("gateway_account_mismatch", fmt.Sprintf("configured account %q does not match connected account %q", cfg.Gateway.Account, connectedAccount), "Pin [gateway].account to the account advertised by the connected TWS/Gateway session.")
	}
	if opend {
		// OpenD assigns connID itself; [opend] client_id is only a label.
	} else if cfg.Gateway.ClientID == nil {
		add("gateway_client_id_unpinned", "order submission requires a pinned client ID", "Set [gateway].client_id.")
	} else if ep.ClientID != 0 && ep.ClientID != *cfg.Gateway.ClientID {
		add("gateway_client_id_mismatch", "connected client ID differs from the pinned client ID", "Stop the conflicting API client or choose a free [gateway].client_id.")
	}

	switch tr.Mode {
	case config.TradingModePaper:
		if pin != "" && s.brokerAccountMode(account) != rpc.AccountModePaper {
			add("paper_endpoint_unconfirmed", "paper trading requires a paper account", "Select the authorized paper account.")
		}
	case config.TradingModeLive:
		if pin != "" && s.brokerAccountMode(account) != rpc.AccountModeLive {
			add("live_endpoint_unconfirmed", "live trading requires a live account", "Select the authorized live account in [gateway].account.")
		}
	}

	status.Blocked = len(status.Blockers) > 0
	status.CanPreview = tr.OrderEntryEnabled() && !status.Blocked
	if includeWriteProjection {
		writeAuth := s.brokerWriteAuthorization(status)
		status.CanWrite = writeAuth.Allowed
		if !writeAuth.Allowed && !status.Blocked {
			status.WriteBlockers = writeAuth.Blockers
		}
	}
	if tr.Mode == config.TradingModeLive && !status.Blocked {
		status.LiveOverride = rpc.TradingLiveOverrideReady
	}
	return status
}

func (s *Server) orderBrokerWritesEnabled() bool {
	return orderWritesAvailable
}

func (s *Server) tradingGatewayReady() bool {
	if s != nil && s.testSeams.gatewayReadyForTrading != nil {
		return s.testSeams.gatewayReadyForTrading()
	}
	if s == nil {
		return false
	}
	// Orders leave through IBKR only: a ready OpenD session reads and does
	// not send, so it is not ready for trading.
	reads := s.brokerReads()
	return reads != nil && reads.Kind() == broker.KindIBKR
}

type brokerWriteAuthorization struct {
	Status   rpc.TradingStatus
	Route    string
	Allowed  bool
	Blockers []rpc.TradingBlocker
}

// tradingFrozenBlockerCode marks the runtime trading-freeze blocker so the
// cancel path can recognise and strip it (see forCancel).
const tradingFrozenBlockerCode = "trading_frozen"

// tradingFrozenBlockerMessage is the freeze blocker's text and the message
// of the typed freeze refusal.
const tradingFrozenBlockerMessage = "trading writes are frozen by runtime platform settings"

// tradingControlsChangedBlockerCode marks a control commit, such as a freeze
// being set, that landed while a write was being admitted.
const tradingControlsChangedBlockerCode = "trading_controls_changed"

// errTradingFrozen is the typed cause of a broker-write refusal by the
// runtime trading.freeze brake. Only gates that run before any broker frame
// is written raise it, and it always travels wrapped with ErrTradingDisabled,
// so the refusal text and error class are what they were without the type.
var errTradingFrozen = errors.New(tradingFrozenBlockerMessage)

// tradingBlockersFreezeOnly reports whether the freeze is the whole cause of
// a refused write: a trading_frozen blocker, alongside at most the
// controls-changed blocker a freeze commit itself raises during admission.
func tradingBlockersFreezeOnly(blockers []rpc.TradingBlocker) bool {
	frozen := false
	for _, blocker := range blockers {
		switch blocker.Code {
		case tradingFrozenBlockerCode:
			frozen = true
		case tradingControlsChangedBlockerCode:
		default:
			return false
		}
	}
	return frozen
}

// tradingBlockersError renders a refused write authorization as the error
// its callers return, with the blockers and the typed freeze and
// standing-authority causes.
func tradingBlockersError(blockers []rpc.TradingBlocker) error {
	if tradingBlockersFreezeOnly(blockers) {
		return &tradingRefusal{err: fmt.Errorf("%w: %w", ErrTradingDisabled, errTradingFrozen), blockers: blockers}
	}
	var err error = &tradingRefusal{err: fmt.Errorf("%w: %s", ErrTradingDisabled, firstTradingBlockerMessage(blockers)), blockers: blockers}
	if automaticDisarmedRefusal(blockers) {
		return &automaticDisarmedError{err}
	}
	return err
}

// forCancel strips the runtime trading-freeze blocker from a write
// authorization: a freeze stops new and modified orders but must never
// strand an open order that needs cancelling.
func (auth brokerWriteAuthorization) forCancel() brokerWriteAuthorization {
	kept := make([]rpc.TradingBlocker, 0, len(auth.Blockers))
	for _, blocker := range auth.Blockers {
		if blocker.Code != tradingFrozenBlockerCode {
			kept = append(kept, blocker)
		}
	}
	auth.Blockers = kept
	auth.Allowed = len(kept) == 0
	return auth
}

func (s *Server) brokerWriteAuthorization(status rpc.TradingStatus) brokerWriteAuthorization {
	return s.brokerWriteAuthorizationWithControls(status, true)
}

func (s *Server) brokerCancelAuthorization(status rpc.TradingStatus) brokerWriteAuthorization {
	return s.brokerWriteAuthorizationWithControls(status, false)
}

// brokerStageAuthorization is the write authorization of the staging gate:
// every blocker of a placing write except the placing build itself, which
// the stage-only sender does not need.
func (s *Server) brokerStageAuthorization(status rpc.TradingStatus) brokerWriteAuthorization {
	return s.brokerAuthorization(status, true, false)
}

func (s *Server) brokerWriteAuthorizationWithControls(status rpc.TradingStatus, includeControls bool) brokerWriteAuthorization {
	return s.brokerAuthorization(status, includeControls, true)
}

func (s *Server) brokerAuthorization(status rpc.TradingStatus, includeControls, needPlacingBuild bool) brokerWriteAuthorization {
	auth := brokerWriteAuthorization{Status: status, Route: status.Mode}
	var blockers []rpc.TradingBlocker
	add := func(code, message, action string) {
		blockers = appendTradingBlockerOnce(blockers, rpc.TradingBlocker{
			Code:    code,
			Message: message,
			Action:  action,
		})
	}
	if status.Mode == config.TradingModeDisabled {
		add("trading_disabled", "trading is disabled", `Set [trading].mode to "paper" or "live" before broker writes.`)
	}
	for _, blocker := range status.Blockers {
		blockers = appendTradingBlockerOnce(blockers, blocker)
	}
	// Status is a request-time snapshot. Authoritative SQLite health can latch
	// fail-closed after a durable pre-transmit stage, so every later/final gate
	// must sample it again instead of trusting the copied blocker list.
	if blocker, blocked := s.authorityTradingBlocker(); blocked {
		blockers = appendTradingBlockerOnce(blockers, blocker)
	}
	if status.Blocked && len(status.Blockers) == 0 {
		add("trading_blocked", "trading status is blocked", "Refresh trading status and resolve the active blocker before broker writes.")
	}
	switch status.Mode {
	case config.TradingModeDisabled, config.TradingModePaper, config.TradingModeLive:
	default:
		add("invalid_mode", fmt.Sprintf("trading mode %q is invalid", status.Mode), "Set [trading].mode to disabled, paper, or live.")
	}
	if s != nil && s.opendBroker.opend != nil {
		add(brokerWritesNotServedCode, "Canary does not send orders through OpenD", "Place and manage orders in your Futu or moomoo app.")
	}
	if needPlacingBuild && !s.orderBrokerWritesEnabled() {
		add("order_writes_unavailable", "order writes are unavailable in this build", "Rebuild the daemon with the trading write capability.")
	}
	if s == nil || s.orders.orderJournal == nil {
		add("order_journal_unavailable", "order writes require a writable local order journal", "Fix the daemon state directory before enabling trading.")
	}
	if includeControls && s.tradingFrozen() {
		add(tradingFrozenBlockerCode, tradingFrozenBlockerMessage, "Run `canary settings set trading.freeze=false` to resume broker writes; new orders, modifies, and reduce sweeps are all blocked while frozen — only cancels remain allowed.")
	}
	auth.Blockers = blockers
	auth.Allowed = len(blockers) == 0
	return auth
}

// normalizedWriteOrigin maps any request origin onto the journaled audit
// value: the known human origins and the daemon's own pre-authorised and
// queued executors and protective stop guard pass through, everything else
// is "agent".
// Origin remains audit/policy metadata; live broker writes are authorized by
// the same trading gates, preview tokens, freeze state, and broker checks for
// every origin.
func normalizedWriteOrigin(origin string) string {
	if originIsHuman(origin) || origin == rpc.OrderOriginDaemonPreAuthorised || origin == rpc.OrderOriginDaemonOwnerQueued ||
		origin == rpc.OrderOriginDaemonProtectiveGuard || origin == rpc.OrderOriginDeskAutomatic {
		return origin
	}
	return rpc.OrderOriginAgent
}

// originIsHuman reports whether a request origin represents a human in the
// loop. Unknown or empty origins classify as agent so new adapters must opt
// in to a human origin.
func originIsHuman(origin string) bool {
	switch origin {
	case rpc.OrderOriginHumanTTY, rpc.OrderOriginPairedDevice:
		return true
	}
	return false
}

// liveOriginBlockers is retained as the shared hook point for origin-specific
// policy. Live and paper broker writes currently use the same daemon gates for
// all origins; normalizedWriteOrigin still journals non-human callers as agent.
func liveOriginBlockers(_ rpc.TradingStatus, _ string) []rpc.TradingBlocker {
	return nil
}

func appendTradingBlockerOnce(blockers []rpc.TradingBlocker, next rpc.TradingBlocker) []rpc.TradingBlocker {
	for _, blocker := range blockers {
		if blocker.Code == next.Code {
			return blockers
		}
	}
	return append(blockers, next)
}

func (s *Server) connectedGatewayAccount() string {
	if s == nil {
		return ""
	}
	if s.testSeams.gatewayAccountForTrading != nil {
		return s.testSeams.gatewayAccountForTrading()
	}
	health, held := s.sessionHealth()
	// IBKR names the account before the session can serve; OpenD's account
	// is the one its login bound, known while the session is down too.
	if !held || health.Kind == broker.KindIBKR && !health.Ready {
		return ""
	}
	return strings.TrimSpace(health.Account)
}

func accountMismatchesConnected(configured, connected string) bool {
	configured = strings.TrimSpace(configured)
	connected = strings.TrimSpace(connected)
	if configured == "" || connected == "" {
		return false
	}
	if strings.EqualFold(connected, "All") {
		return false
	}
	if !stateio.BrokerScopeAccountConcrete(configured) {
		return true
	}
	if !strings.Contains(connected, ",") {
		return !strings.EqualFold(configured, connected)
	}

	matched := false
	for account := range strings.SplitSeq(connected, ",") {
		account = strings.TrimSpace(account)
		// IBKR terminates the managedAccounts list with a trailing comma, so its
		// final entry is empty. That is the wire format's own syntax rather than
		// an ambiguous member — parseManagedAccounts already drops it — and
		// reading it as malformed refused every broker write on exactly the
		// multi-account logins this check exists to scope.
		if account == "" {
			continue
		}
		// managedAccounts is broker authority only while every member is one
		// concrete account. A matching member cannot rehabilitate a malformed
		// aggregate because that would turn ambiguous session state into write
		// readiness.
		if !stateio.BrokerScopeAccountConcrete(account) {
			return true
		}
		if strings.EqualFold(configured, account) {
			matched = true
		}
	}
	return !matched
}

func endpointString(host string, port int) string {
	if host == "" {
		return ""
	}
	if port == 0 {
		return host
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func originPinnedOrAuto(pinned bool) string {
	if pinned {
		return string(discover.OriginPinned)
	}
	return "auto"
}

func originPinnedOrDefault(pinned bool) string {
	if pinned {
		return string(discover.OriginPinned)
	}
	return string(discover.OriginDefault)
}

// A concrete broker account determines mode; port conventions are only a
// display fallback before identity arrives, never trading authorization.
// brokerAccountMode is the mode of the daemon's account under its broker: IBKR's
// from the account's own prefix, any other broker's as the session reported it.
func (s *Server) brokerAccountMode(account string) string {
	if s != nil && s.opendBroker.opend != nil {
		return s.opendBroker.opend.Scope().Mode
	}
	return accountModeForStatus(0, account)
}

func accountModeForStatus(port int, account string) string {
	account = strings.TrimSpace(account)
	if stateio.BrokerScopeAccountConcrete(account) {
		if strings.HasPrefix(strings.ToUpper(account), "DU") {
			return rpc.AccountModePaper
		}
		return rpc.AccountModeLive
	}
	switch port {
	case 4002, 7497:
		return rpc.AccountModePaper
	case 4001, 7496:
		return rpc.AccountModeLive
	default:
		return rpc.AccountModeUnknown
	}
}

func (s *Server) orderJournalSummary() (orderbook.OrderJournalSummary, error) {
	if s == nil || s.orders.orderJournal == nil {
		return orderbook.OrderJournalSummary{}, fmt.Errorf("order journal is not configured")
	}
	views, lastEvent, err := s.orderHealthSnapshot()
	if err != nil {
		return orderbook.OrderJournalSummary{}, err
	}
	scope := s.currentBrokerStateScope()
	summary := orderbook.OrderJournalSummary{LastEvent: lastEvent}
	for _, view := range views {
		if view.Open && orderViewMatchesBrokerScope(view, scope) {
			summary.OpenOrders++
		}
	}
	return summary, nil
}
