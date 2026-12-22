// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

// brokerWriteTransactionBinding is process-local authority for one daemon
// broker-write transaction. It binds the request-time trading gate to the
// exact daemon Connector publication, broker socket generation, and concrete
// account/mode scope that passed authorization. It is never durable order
// authority and must be revalidated immediately before broker I/O.
type brokerWriteTransactionBinding struct {
	indexHedge               *indexHedgeAuthority
	reduceFillEvidence       *protectionOrderSnapshotBinding
	deskAuthority            *deskAuthorityFence
	standingAuthority        bool
	stockAddReview           *rpc.AddReview
	stockAddQueueAdmission   *ownerQueueAdmission
	stockAddOrdersGeneration uint64
	stockAddAccount          stockAddAccountMark
	connector                *ibkrlib.Connector
	connectorEpoch           uint64
	session                  ibkrlib.ConnectorSessionBinding
	scope                    stateio.BrokerScope
	endpoint                 string
	clientID                 int
	origin                   string
	// stage marks a transaction that can only stage an order untransmitted
	// in TWS: it is authorised on the staging gate, in every build.
	stage bool
	//lint:ignore U1000 Used by the trading-tagged order submission path.
	orderID int
	//lint:ignore U1000 Used by the trading-tagged order submission path.
	orderEventSeq int64
	// orderEndpoint is the route of the order a modify changes, the socket it
	// was placed through, which keys its journal row; empty for a place.
	//lint:ignore U1000 Used by the trading-tagged order submission path.
	orderEndpoint                 string
	tradingControlGeneration      uint64
	riskBound                     bool
	optionExitExpiresAt           time.Time
	optionExitTerminalFingerprint string
	riskDraft                     rpc.OrderDraft
	riskPosition                  rpc.OrderPositionImpact
	riskPortfolioGeneration       uint64
	riskPortfolioAccount          string
	riskBaseCurrency              string
	riskBaseCurrencyProvenance    ibkrlib.AccountBaseCurrencyProvenance
	riskNotional                  orderNotionalAuthority
	// riskProtectiveExit is the open-order evidence the protective stock
	// exit exemption read at admission; the first-byte guard reuses it with
	// the re-read position instead of issuing a broker request.
	riskProtectiveExit protectiveExitInventory
	// riskDeltaReduction is the underlying's delta measurement the
	// delta-reducing exit exemption read at admission; the first-byte guard
	// reuses it the same way.
	riskDeltaReduction deltaReductionEvidence
	exerciseBound      bool
	exerciseDraft      rpc.OrderDraft
	testOnly           bool
}

func (s *Server) currentTradingStatus() rpc.TradingStatus {
	s.mu.Lock()
	ep := s.endpoint
	s.mu.Unlock()
	return s.tradingStatus(ep)
}

func (s *Server) currentBrokerWriteAuthorization() brokerWriteAuthorization {
	if s == nil {
		auth := brokerWriteAuthorization{}
		auth.Blockers = appendTradingBlockerOnce(auth.Blockers, rpc.TradingBlocker{
			Code:    "trading_disabled",
			Message: "trading daemon is unavailable",
			Action:  "Start the canary daemon before broker writes.",
		})
		return auth
	}
	return s.brokerWriteAuthorization(s.currentTradingStatus())
}

// brokerWriteAuthorizationForRequest is the request-time write gate. It starts
// from the origin-agnostic authorization that also feeds trading-status
// CanWrite; origin remains available for policy hooks and audit journaling.
//
//lint:ignore U1000 Used by trading-tagged proposal and order submission.
func (s *Server) brokerWriteAuthorizationForRequest(origin string) brokerWriteAuthorization {
	auth := s.currentBrokerWriteAuthorization()
	if s == nil {
		return auth
	}
	for _, blocker := range s.brokerWriteOriginBlockers(auth.Status, origin) {
		auth.Blockers = appendTradingBlockerOnce(auth.Blockers, blocker)
		auth.Allowed = false
	}
	return auth
}

func brokerWriteTransactionDriftError() error {
	return fmt.Errorf("%w: broker connection authority changed before transmit; refresh and retry", ErrTradingDisabled)
}

func (s *Server) brokerWriteOriginBlockers(status rpc.TradingStatus, origin string) []rpc.TradingBlocker {
	if s != nil && s.testSeams.orderWriteOriginBlockersForTest != nil {
		return s.testSeams.orderWriteOriginBlockersForTest(status, origin)
	}
	blockers := liveOriginBlockers(status, origin)
	var originBlockers []rpc.TradingBlocker
	switch origin {
	case rpc.OrderOriginDaemonPreAuthorised:
		originBlockers = s.daemonPreAuthorisedOriginBlockers(status)
	case rpc.OrderOriginDaemonOwnerQueued:
		originBlockers = s.daemonOwnerQueuedOriginBlockers()
	case rpc.OrderOriginDaemonProtectiveGuard:
		originBlockers = s.protectiveStopGuardOriginBlockers()
	case rpc.OrderOriginDeskAutomatic:
		originBlockers = s.deskAutomaticOriginBlockers()
	}
	for _, blocker := range originBlockers {
		blockers = appendTradingBlockerOnce(blockers, blocker)
	}
	return blockers
}

// daemonPreAuthorisedOriginBlockers is the origin-specific policy for the
// daemon's own submissions: the write is accepted only while the scheduler
// holds a grant for one exact proposal (it holds brokerWriteMu for the
// duration, so nothing else can ride on it) and the protection policy active
// at this instant still pre-authorises that proposal's bucket. Every other
// gate — build, mode, gateway, pins, freeze, limits, journal, preview token —
// is evaluated by the same authorization as a human write.
func (s *Server) daemonPreAuthorisedOriginBlockers(status rpc.TradingStatus) []rpc.TradingBlocker {
	if s == nil {
		return []rpc.TradingBlocker{{Code: "daemon_origin_unauthorised", Message: "daemon-preauthorised writes require the daemon's own scheduler", Action: "Submit through `canary proposals submit` from a human terminal instead."}}
	}
	grant := s.brokerWrites.automaticGrant.Load()
	if grant == nil {
		return []rpc.TradingBlocker{{Code: "daemon_origin_unauthorised", Message: "daemon-preauthorised writes are issued only by the daemon's pre-authorised protection scheduler; no submission is in progress", Action: "Submit through `canary proposals submit` from a human terminal instead."}}
	}
	// The config pause covers every write of this origin, a placement and a
	// step of a placed order alike; the proposal-side check alone let a
	// working cut be stepped through it (v3.39.0).
	if paused := s.configAutomationPausedBlocker(); paused != nil {
		return []rpc.TradingBlocker{*paused}
	}
	if s.policies.protectionPolicies == nil {
		return []rpc.TradingBlocker{{Code: "bucket_not_pre_authorised", Message: "no protection policy is loaded, so no bucket is pre-authorised", Action: "List the bucket under [authority].pre_authorised and bump policy_version."}}
	}
	policy, active := s.policies.protectionPolicies.Active()
	if active.Status != rpc.ProtectionPolicyStatusActive && active.Status != rpc.ProtectionPolicyStatusDefault {
		return []rpc.TradingBlocker{{Code: "policy_" + active.Status, Message: nonEmptyString(active.Message, "protection policy is not active"), Action: "Fix the protection policy file and bump policy_version."}}
	}
	if !policy.preAuthorised(grant.Bucket) {
		return []rpc.TradingBlocker{{Code: "bucket_not_pre_authorised", Message: fmt.Sprintf("bucket %q is not listed under [authority].pre_authorised in the active protection policy", grant.Bucket), Action: "List the bucket under [authority].pre_authorised and bump policy_version, or submit by hand."}}
	}
	if disarmed := s.automaticGrantBlocker(context.Background(), status.Account, status.Mode); disarmed != nil {
		return []rpc.TradingBlocker{*disarmed}
	}
	return nil
}

// authorizeBrokerWriteTransaction evaluates the trading gate against one
// daemon connector snapshot and captures its exact socket session before the
// gate runs. A later connector/session/scope change invalidates the binding;
// callers must never fall through to a freshly looked-up connector.
//
//lint:ignore U1000 Used by trading-tag broker writes.
func (s *Server) authorizeBrokerWriteTransaction(origin string, cancel bool) (brokerWriteAuthorization, brokerWriteTransactionBinding, error) {
	return s.authorizeBrokerTransaction(origin, cancel, false)
}

// authorizeBrokerStageTransaction is authorizeBrokerWriteTransaction on the
// staging gate: the same pins, limits, freeze and session binding, without
// the placing build.
func (s *Server) authorizeBrokerStageTransaction(origin string) (brokerWriteAuthorization, brokerWriteTransactionBinding, error) {
	return s.authorizeBrokerTransaction(origin, false, true)
}

func (s *Server) authorizeBrokerTransaction(origin string, cancel, stage bool) (brokerWriteAuthorization, brokerWriteTransactionBinding, error) {
	if s == nil {
		auth := s.currentBrokerWriteAuthorization()
		return auth, brokerWriteTransactionBinding{}, nil
	}

	s.mu.Lock()
	ep, connector, connectorEpoch := s.endpoint, s.connector, s.connectorEpoch
	s.mu.Unlock()

	var session ibkrlib.ConnectorSessionBinding
	sessionCaptured := false
	if connector != nil {
		session, sessionCaptured = connector.CaptureSession()
	}

	controlGenerationBefore := uint64(0)
	var status rpc.TradingStatus
	var auth brokerWriteAuthorization
	switch {
	case cancel:
		status = s.tradingStatusForCancel(ep)
		auth = s.brokerCancelAuthorization(status)
	case stage:
		_, controlGenerationBefore = s.effectiveTradingControlSnapshot()
		status = s.stagingTradingStatus(ep)
		auth = s.brokerStageAuthorization(status)
	default:
		_, controlGenerationBefore = s.effectiveTradingControlSnapshot()
		status = s.tradingStatus(ep)
		auth = s.brokerWriteAuthorization(status)
	}
	for _, blocker := range s.brokerWriteOriginBlockers(status, origin) {
		auth.Blockers = appendTradingBlockerOnce(auth.Blockers, blocker)
		auth.Allowed = false
	}
	controlGenerationAfter := uint64(0)
	if !cancel {
		_, controlGenerationAfter = s.effectiveTradingControlSnapshot()
	}
	if !cancel && controlGenerationBefore != controlGenerationAfter {
		auth.Allowed = false
		auth.Blockers = appendTradingBlockerOnce(auth.Blockers, rpc.TradingBlocker{
			Code: tradingControlsChangedBlockerCode, Message: "trading controls changed during broker-write admission",
			Action: "Refresh the operation from current trading controls before retrying.",
		})
	}
	if !auth.Allowed {
		return auth, brokerWriteTransactionBinding{}, nil
	}

	configuredAccount := ""
	port := ep.Port
	if s.cfg != nil {
		configuredAccount = s.cfg.Gateway.Account
		if port == 0 && s.cfg.Gateway.Port != nil {
			port = *s.cfg.Gateway.Port
		}
	}
	connectedAccount := ""
	if connector != nil {
		connectedAccount = connector.AccountID()
	}
	binding := brokerWriteTransactionBinding{
		stage:                    stage,
		connector:                connector,
		connectorEpoch:           connectorEpoch,
		session:                  session,
		scope:                    brokerStateScopeFromSnapshot(configuredAccount, ep.Account, port, connectedAccount),
		endpoint:                 status.Endpoint,
		clientID:                 status.ClientID,
		origin:                   origin,
		tradingControlGeneration: controlGenerationAfter,
	}
	// Desk's controller writes carry the mandate's fence to the wire guard,
	// which re-reads the mandate under the wire lock before the first byte.
	if origin == rpc.OrderOriginDeskAutomatic {
		grant := s.brokerWrites.deskExecutionGrant.Load()
		if grant == nil {
			return auth, brokerWriteTransactionBinding{}, brokerWriteTransactionDriftError()
		}
		fence := grant.Fence
		binding.deskAuthority = &fence
	}
	binding.standingAuthority = origin == rpc.OrderOriginDaemonPreAuthorised

	// Tests use explicit broker-call hooks instead of a live socket. The
	// optional binding seam still exercises exact daemon pointer/epoch/scope
	// refusal at the real final boundary.
	if s.testSeams.orderWriteBindingForTest != nil {
		binding.connector, binding.connectorEpoch, binding.session, binding.scope = s.testSeams.orderWriteBindingForTest(status)
		binding.testOnly = true
	} else if s.testSeams.orderReserveBrokerID != nil || s.testSeams.orderPlaceBroker != nil || s.testSeams.orderCancelBroker != nil || s.testSeams.optionExerciseBroker != nil || s.testSeams.orderStageBroker != nil {
		binding.testOnly = true
	} else if connector == nil || !sessionCaptured {
		return auth, brokerWriteTransactionBinding{}, brokerWriteTransactionDriftError()
	}

	if !brokerScopeConcrete(binding.scope) ||
		!strings.EqualFold(strings.TrimSpace(status.Account), strings.TrimSpace(binding.scope.Account)) ||
		!strings.EqualFold(strings.TrimSpace(status.Mode), strings.TrimSpace(binding.scope.Mode)) {
		return auth, brokerWriteTransactionBinding{}, brokerWriteTransactionDriftError()
	}
	if !s.brokerWriteTransactionCurrent(binding) {
		return auth, brokerWriteTransactionBinding{}, brokerWriteTransactionDriftError()
	}
	return auth, binding, nil
}

func (s *Server) brokerWriteTransactionCurrent(binding brokerWriteTransactionBinding) bool {
	if s == nil || !brokerScopeConcrete(binding.scope) {
		return false
	}
	s.mu.Lock()
	connector, connectorEpoch, ep := s.connector, s.connectorEpoch, s.endpoint
	s.mu.Unlock()
	if connector != binding.connector || connectorEpoch != binding.connectorEpoch {
		return false
	}

	configuredAccount := ""
	host := ep.Host
	port := ep.Port
	clientID := ep.ClientID
	if s.cfg != nil {
		configuredAccount = s.cfg.Gateway.Account
		if host == "" {
			host = s.cfg.Gateway.HostOrDefault()
		}
		if port == 0 && s.cfg.Gateway.Port != nil {
			port = *s.cfg.Gateway.Port
		}
		if clientID == 0 {
			clientID = s.cfg.Gateway.ClientIDOrDefault()
		}
	}
	connectedAccount := ""
	if connector != nil {
		connectedAccount = connector.AccountID()
	}
	currentScope := brokerStateScopeFromSnapshot(configuredAccount, ep.Account, port, connectedAccount)
	if !sameBrokerScope(binding.scope, currentScope) || binding.endpoint != endpointString(host, port) || binding.clientID != clientID {
		return false
	}

	// Close the AccountID/endpoint-read gap before accepting the snapshot.
	s.mu.Lock()
	currentEndpoint := s.endpoint
	stillPublished := s.connector == binding.connector && s.connectorEpoch == binding.connectorEpoch &&
		currentEndpoint.Host == ep.Host && currentEndpoint.Port == ep.Port &&
		currentEndpoint.ClientID == ep.ClientID && currentEndpoint.Account == ep.Account
	s.mu.Unlock()
	if !stillPublished {
		return false
	}
	if binding.testOnly {
		return true
	}
	return connector != nil && connector.SessionCurrent(binding.session)
}

func (s *Server) requireBrokerWriteTransactionCurrent(binding brokerWriteTransactionBinding) error {
	if !s.brokerWriteTransactionCurrent(binding) {
		return brokerWriteTransactionDriftError()
	}
	return nil
}

// brokerWireGuard is the last daemon authority read at the physical transport
// boundary. Connector invokes it under the exact Connection transport lock
// after pacing, handshake, and socket-generation checks and immediately before
// the first frame byte. The captured status supplies immutable route/account
// pins; mutable storage health and freeze state are sampled afresh here.
//
//lint:ignore U1000 Used by the trading-tagged physical write path.
func (s *Server) brokerWireGuard(binding brokerWriteTransactionBinding, status rpc.TradingStatus, cancel bool) (func() error, func()) {
	var leaseMu sync.Mutex
	var released bool
	var releaseLease func()
	var releaseAuthority func()
	release := func() {
		leaseMu.Lock()
		released = true
		if releaseLease != nil {
			releaseLease()
			releaseLease = nil
		}
		if releaseAuthority != nil {
			releaseAuthority()
			releaseAuthority = nil
		}
		leaseMu.Unlock()
	}
	guard := func() error {
		if blockers := s.automaticWireLockBlockers(context.Background(), binding, cancel); len(blockers) > 0 {
			return tradingBlockersError(blockers)
		}
		if binding.deskAuthority != nil || binding.standingAuthority {
			leaseMu.Lock()
			if released {
				leaseMu.Unlock()
				return fmt.Errorf("%w: broker wire guard released before transmission", ErrTradingDisabled)
			}
			if releaseAuthority != nil {
				leaseMu.Unlock()
				return fmt.Errorf("%w: repeated automatic wire guard", ErrTradingDisabled)
			}
			leaseMu.Unlock()
			lock := func() (func(), error) {
				return s.lockDeskAuthorityForWire(context.Background(), binding.deskAuthority, status)
			}
			if binding.standingAuthority {
				lock = func() (func(), error) { return s.lockStandingAuthorityForWire(context.Background(), status) }
			}
			unlockAuthority, err := lock()
			if err != nil {
				return err
			}
			leaseMu.Lock()
			if released || releaseAuthority != nil {
				leaseMu.Unlock()
				unlockAuthority()
				return fmt.Errorf("%w: broker wire guard released before transmission", ErrTradingDisabled)
			}
			releaseAuthority = unlockAuthority
			leaseMu.Unlock()
		}
		if err := s.requireBrokerWriteTransactionCurrent(binding); err != nil {
			return err
		}
		var auth brokerWriteAuthorization
		switch {
		case cancel:
			auth = s.brokerCancelAuthorization(status)
		case binding.stage:
			auth = s.brokerStageAuthorization(status)
		default:
			auth = s.brokerWriteAuthorization(status)
		}
		for _, blocker := range s.brokerWriteOriginBlockers(status, binding.origin) {
			auth.Blockers = appendTradingBlockerOnce(auth.Blockers, blocker)
			auth.Allowed = false
		}
		if !auth.Allowed {
			return tradingBlockersError(auth.Blockers)
		}
		if cancel {
			return nil
		}
		// Futures are allowed only during the owner's US regular session,
		// for both opening hedges and buybacks. Admission may precede the
		// close while journal staging or transport pacing crosses it.
		if binding.riskBound && strings.EqualFold(binding.riskDraft.Contract.SecType, "FUT") {
			if err := s.indexFutureSessionRefusal(s.orderNow()); err != nil {
				return fmt.Errorf("%w: %v", ErrTradingDisabled, err)
			}
		}
		if binding.reduceFillEvidence != nil && !s.reduceFillBindingCurrent(*binding.reduceFillEvidence) {
			return fmt.Errorf("%w: broker fills or session changed before reduction transmission; preview again", ErrTradingDisabled)
		}
		// The order limits are read before the control lease: they come from
		// the risk constitution and the account reading, not the settings
		// store the lease guards.
		var limits risk.OrderLimitsInForce
		if binding.riskBound {
			limits = s.orderLimitsInForce(binding.riskBaseCurrency)
		}
		// Policy managers and account evidence are read before the control lease,
		// following the same lock order as ordinary order-limit validation.
		if binding.stockAddReview != nil {
			if a := binding.stockAddQueueAdmission; a != nil && (!s.ownerQueueAdmissionCurrent(binding.scope, a) || binding.riskDraft.Contract.ConID != a.ConID || binding.riskDraft.Quantity != a.Quantity || binding.riskDraft.LimitPrice > a.Cap) {
				return fmt.Errorf("%w: queued buy admission changed before transmission", ErrTradingDisabled)
			}
			broker := &orderPreviewBrokerAuthority{connector: binding.connector}
			if s.stockAddQueuedInstruction(binding.scope, binding.stockAddQueueAdmission) || !s.stockAddPolicyCurrent(*binding.stockAddReview) || s.currentProtectionOrderSnapshotBinding().generation != binding.stockAddOrdersGeneration || !stockAddAccountMarkCurrent(broker, binding.stockAddAccount) {
				return fmt.Errorf("%w: Add policy, cash or working orders changed after admission; preview again", ErrTradingDisabled)
			}
		}
		_, currentControlGeneration, frozen, unlock := s.lockEffectiveTradingControlSnapshot()
		leaseMu.Lock()
		if released || releaseLease != nil {
			leaseMu.Unlock()
			unlock()
			if released {
				return fmt.Errorf("%w: broker wire guard released before transmission", ErrTradingDisabled)
			}
			return fmt.Errorf("%w: broker wire guard was invoked more than once", ErrTradingDisabled)
		}
		releaseLease = unlock
		leaseMu.Unlock()
		if frozen {
			return fmt.Errorf("%w: %w", ErrTradingDisabled, errTradingFrozen)
		}
		if currentControlGeneration != binding.tradingControlGeneration {
			return fmt.Errorf("%w: trading controls changed after admission; refresh and retry", ErrTradingDisabled)
		}
		if binding.riskBound {
			if !binding.optionExitExpiresAt.IsZero() && !s.orderNow().Before(binding.optionExitExpiresAt) {
				return fmt.Errorf("%w: option economic-role evidence expired before broker send", ErrTradingDisabled)
			}
			if binding.optionExitTerminalFingerprint != "" {
				terminal, ok := s.optionExitBoundTerminalEvidence(&binding, s.orderNow())
				if !ok || optionExitEvidenceHash(terminal) != binding.optionExitTerminalFingerprint {
					return fmt.Errorf("%w: terminal exposure authority changed before broker send", ErrTradingDisabled)
				}
			}
			current, err := s.captureWireOrderPositionAuthority(binding, status, binding.riskDraft)
			if err != nil {
				return err
			}
			if current.Generation != binding.riskPortfolioGeneration ||
				!strings.EqualFold(strings.TrimSpace(current.Health.Account), strings.TrimSpace(binding.riskPortfolioAccount)) ||
				!sameOrderPositionImpact(current.Impact, binding.riskPosition) ||
				!strings.EqualFold(strings.TrimSpace(current.BaseCurrency), strings.TrimSpace(binding.riskBaseCurrency)) ||
				current.BaseCurrencyProvenance != binding.riskBaseCurrencyProvenance {
				return fmt.Errorf("%w: portfolio risk authority changed after admission; preview again", ErrTradingDisabled)
			}
			if err := validateOrderRiskAuthority(limits, binding.riskDraft, current.Impact, binding.riskNotional, current.BaseCurrency, binding.riskProtectiveExit, binding.riskDeltaReduction); err != nil {
				return fmt.Errorf("%w: current trading controls reject the order: %v", ErrTradingDisabled, err)
			}
			if binding.indexHedge != nil {
				if err := s.validateIndexHedgeAuthority(binding.indexHedge, binding.riskDraft, limits); err != nil {
					return err
				}
			}
			if err := s.riskPolicyBrakeErrorFor(binding.riskDraft, current.Impact, binding.stage); err != nil {
				return err
			}
			if err := s.mandateBudgetGateError(binding.riskDraft, current.Impact); err != nil {
				return err
			}
			// A class denial can arrive after the reviewed preview or admission.
			// Keep the existing reduction/close exception at the last send check.
			if !isRiskReducing(current.Impact.Effect) {
				if blocker := s.brokerPermissionBlocker(binding.riskDraft.Contract); blocker != nil {
					return refusePreview(tradingBlockersError([]rpc.TradingBlocker{*blocker}), *blocker)
				}
			}
		}
		if binding.exerciseBound {
			current, err := s.captureWireOrderPositionAuthority(binding, status, binding.exerciseDraft)
			if err != nil {
				return err
			}
			if current.Generation != binding.riskPortfolioGeneration ||
				!strings.EqualFold(strings.TrimSpace(current.Health.Account), strings.TrimSpace(binding.riskPortfolioAccount)) ||
				!sameOrderPositionImpact(current.Impact, binding.riskPosition) {
				return fmt.Errorf("%w: portfolio position authority changed after exercise admission; preview again", ErrTradingDisabled)
			}
		}
		if binding.orderID > 0 && binding.orderEventSeq > 0 {
			latest, err := s.orders.orderJournal.LatestOrderEventSeq(orderJournalEvent{
				Endpoint: cmp.Or(binding.orderEndpoint, binding.endpoint), ClientID: binding.clientID,
				Account: binding.scope.Account, Mode: binding.scope.Mode,
				ReservedOrderID: binding.orderID,
			})
			if err != nil {
				return fmt.Errorf("%w: read current order authority: %v", ErrTradingDisabled, err)
			}
			if latest != binding.orderEventSeq {
				return fmt.Errorf("%w: order changed after modify staging; refresh and retry", ErrTradingDisabled)
			}
		}
		if binding.deskAuthority != nil && !s.orderNow().Before(binding.deskAuthority.ValidUntil) {
			return fmt.Errorf("%w: automatic signal expired before broker send", ErrTradingDisabled)
		}
		return nil
	}
	return guard, release
}

// withBoundBrokerWriteTransaction performs the daemon publication/scope check
// immediately before an exact-session Connector operation. The Connector API
// carries binding.session through allocator claim and the epoch-checked frame
// write. No publication lock is held while pacing or transport can block; the
// protected transport takes its short publication lease at the final write.
//
//lint:ignore U1000 Used by trading-tag broker writes.
func (s *Server) withBoundBrokerWriteTransaction(binding brokerWriteTransactionBinding, operation func() error) error {
	if operation == nil {
		return brokerWriteTransactionDriftError()
	}
	if binding.testOnly {
		if err := s.requireBrokerWriteTransactionCurrent(binding); err != nil {
			return err
		}
		return operation()
	}
	if binding.connector == nil {
		return brokerWriteTransactionDriftError()
	}
	ran, err := binding.connector.WithBoundBrokerSession(binding.session, func() error {
		if err := s.requireBrokerWriteTransactionCurrent(binding); err != nil {
			return err
		}
		return operation()
	})
	if !ran {
		return brokerWriteTransactionDriftError()
	}
	return err
}
