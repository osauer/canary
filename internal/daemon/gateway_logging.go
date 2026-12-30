// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"time"

	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Bounded connection diagnostics: an outage logs one warning, a reminder
// every fifteen minutes and a recovery line, not a warning per symptom.
// These rules change log severity only; retries, trading gates, data health
// and typed status are unaffected.
//
//   - The daemon owns one in-memory connection incident. The first
//     observation warns, later details log at debug, and a completed
//     connection closes it with a warning. A lost session leaves one line
//     outside the logging schedule too (logGatewaySessionLost).
//   - A dependent symptom (a history, proposal, opportunity, gamma or breadth
//     refresh failing only because the gateway is unavailable) may join an
//     open incident and can never open one. Independent defects keep their
//     warnings. A session the daemon drops on purpose opens no incident.
//   - P&L silence has its own incident. Only a frame for the current account
//     subscription closes it; a reconnect or rebuild attempt cannot claim
//     recovery. P&L recovery carries its originating connection and epoch,
//     so a retired session's recovery cannot rebuild a successor's
//     subscriptions.
//   - The authority store's fail-closed latch is announced once at WARN
//     through corestore.Options.HealthObserver, saying whether it can recover
//     or needs a restart; dependent write failures join at debug until the
//     recovery line (core_store_logging.go, Logger.Warnf).
//   - Each incident is fixed timestamps, a counter and a mutex
//     (logepisode.State). The log path makes no database, network or
//     calendar call and keeps no per-symbol state.
//   - Stderr goes to the crash log beside the log (dial.CrashLogPath), so a
//     panic or goroutine dump cannot bury the log stream; the log monitor
//     reports new content there as one ERROR signal.
//   - The [daemon] log_* keys in the startup TOML own diagnostic scheduling
//     (config.Daemon); they are not runtime settings. Unknown scope and a
//     missing calendar view always warn.

// logGatewayUnavailable is the single warning owner for failed connection
// attempts and their unavailable-dependent reads. Detailed current evidence
// remains in status; retries remain visible with debug logging.
func (s *Server) logGatewayUnavailable(detail string) {
	s.logGatewayFailure(detail)
}

// logGatewaySessionNotStarted reports, through the same incident, a Gateway
// that accepted the API connection and answered while the session did not
// start. It warns whatever the logging schedule declares: the Gateway is up
// and talking, so no quiet window explains the failure. The incident keeps
// that attention until it recovers, so a failover candidate that fails
// otherwise in the same cycle does not flip it back and re-emit. Without it
// the attempt's own error stayed in the debug log while the Gateway answered
// every attempt.
func (s *Server) logGatewaySessionNotStarted(detail string) {
	s.gateway.gatewaySessionNotStarted.Store(true)
	s.logGatewayFailure(detail)
}

// logGatewaySessionLost reports a set-up session that ended, once per loss.
// Inside the logging schedule it is the incident's first warning. Whenever
// that warning is not written, the loss gets a line of its own that shows at
// every log level (internal/loglevel): "Connected to IB Gateway" always shows,
// and a reader must not see reconnections with no loss before them.
func (s *Server) logGatewaySessionLost(cause error) {
	detail, reason := "IBKR API session lost", "no cause reported"
	if cause != nil {
		reason = cause.Error()
		detail += ": " + reason
	}
	s.reportGatewayFailure(detail, "Lost the IB Gateway session: "+reason+"; reconnecting")
}

func (s *Server) logGatewayFailure(detail string) { s.reportGatewayFailure(detail, "") }

// reportGatewayFailure counts one observation of the connection incident and
// logs it. lossLine, when set, is written exactly when the incident warning is
// not, in place of the incident's quieter forms.
func (s *Server) reportGatewayFailure(detail, lossLine string) {
	now := s.gatewayLogClock()
	required := s.gateway.gatewaySessionNotStarted.Load() || s.gatewayLogRequired(now, now)
	warn, count, age := s.gateway.gatewayLog.ObserveAttention(now, required)
	if s.logger == nil {
		return
	}
	if lossLine != "" && !(warn && required) {
		s.logger.Infof("%s", lossLine)
		return
	}
	if warn {
		log := s.logger.Warnf
		if !required {
			log = s.logger.Infof
		}
		log("Gateway unavailable: %s (observations=%d, duration=%s; repeated attempts remain in debug logs)", detail, count, age.Round(time.Second))
	} else if s.logger.debugEnabled() {
		s.logger.Debugf("Gateway unavailable: %s", detail)
	}
}

func (s *Server) logGatewayRecovered() {
	now := s.gatewayLogClock()
	count, age, attention := s.gateway.gatewayLog.RecoverAttention(now)
	s.gateway.gatewaySessionNotStarted.Store(false)
	if count > 0 && s.logger != nil {
		log := s.logger.Warnf
		if !attention && !s.gatewayLogRequired(now.Add(-age), now) {
			log = s.logger.Infof
		}
		log("Gateway connection recovered after %s (%d unavailable observations); dependent data recovery is reported separately", age.Round(time.Second), count)
	}
}

func (s *Server) gatewayLogClock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// logGatewayDependency suppresses duplicate symptoms only during an outage
// another owner reports: the daemon's own transport incident, a dial whose
// outcome is still pending, a set-up session that has ended and whose
// reconnect opens that incident (reconnectFlow), or the connector's
// TWS-to-IBKR backend-link loss, which the connector announces once (1100)
// and whose restore it reports itself (1101/1102). A pending dial reports its
// own failure through logGatewayUnavailable; without it, the chart reads of
// each daemon start warned "IBKR connection unavailable" in the instant
// before the first connect (24 lines over seven restarts in one day). The
// ended session covers the reads cut by the loss before anything redials,
// such as two history warnings 51 ms after a TWS restart. The backend
// link counts for ibkrlib.BackendRestoreSettle after its restore, the flush
// in which TWS answers the requests the loss cut. It never infers an outage
// from arbitrary text. Dependents of an owned outage log through the owner.
func (s *Server) logGatewayDependency(detail string) bool {
	switch {
	case s.gateway.gatewayLog.Join():
		if s.logger != nil && s.logger.debugEnabled() {
			s.logger.Debugf("Gateway dependency unavailable: %s", detail)
		}
	case s.gatewayDialPending():
		if s.logger != nil && s.logger.debugEnabled() {
			s.logger.Debugf("Gateway dependency awaiting dial: %s", detail)
		}
	case s.gatewaySessionEnded():
		if s.logger != nil && s.logger.debugEnabled() {
			s.logger.Debugf("Gateway dependency awaiting redial: %s", detail)
		}
	case s.backendLinkUnsettled():
		if s.logger != nil && s.logger.debugEnabled() {
			s.logger.Debugf("Backend link dependency unavailable: %s", detail)
		}
	default:
		return false
	}
	return true
}

// gatewayDialPending reports a connect or reconnect attempt in flight.
func (s *Server) gatewayDialPending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gateway.connectInFlight
}

// gatewaySessionEnded reports a published connector whose set-up session has
// ended and not yet been replaced: the state reconnectFlow turns into the
// incident. It reads the connector without gatewayConnector's reconnect side
// effect.
func (s *Server) gatewaySessionEnded() bool {
	health, held := s.sessionHealth()
	return held && s.gateway.postConnectSetupDone.Load() && !health.Ready
}

// gatewaySessionReady reports a published connector with a live API session,
// read without gatewayConnector's reconnect side effect.
func (s *Server) gatewaySessionReady() bool {
	s.mu.Lock()
	c := s.connector
	s.mu.Unlock()
	return c != nil && c.IsReady()
}

// historicalBarFarmOutage reads the current connector's announced bar-farm
// outage without the reconnect side effect of gatewayConnector.
func (s *Server) historicalBarFarmOutage() bool {
	if s.testSeams.historicalFarmOutage != nil {
		return s.testSeams.historicalFarmOutage()
	}
	health, _ := s.sessionHealth()
	return health.HistoryOutage
}

// backendLinkUnsettled reads the current connector's backend-link latch
// without the reconnect side effect of gatewayConnector: down, or restored
// less than ibkrlib.BackendRestoreSettle ago.
func (s *Server) backendLinkUnsettled() bool {
	down, changedAt := false, time.Time{}
	if s.testSeams.backendLink != nil {
		link := s.testSeams.backendLink()
		down, changedAt = link.Down, link.ChangedAt
	} else {
		health, _ := s.sessionHealth()
		down, changedAt = health.BackendDown, health.BackendChangedAt
	}
	if down {
		return true
	}
	return !changedAt.IsZero() && s.gatewayLogClock().Sub(changedAt) < ibkrlib.BackendRestoreSettle
}
