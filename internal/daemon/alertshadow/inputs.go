// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import (
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

func brokerScopeConcrete(scope stateio.BrokerScope) bool {
	return scope.Concrete()
}

// AutomaticNotice names one waiting pre-authorised submission record for the
// alert producer. It carries no symbol, quantity, or order data.
//
// Deferred and Hold say what a waiting record waits for: trading.freeze, or the
// settling rule (AutomaticNoticeHoldHandOrder, AutomaticNoticeHoldUnverified).
// Either keeps the notice open under the same episode; neither is a recovery.
type AutomaticNotice struct {
	Key           string
	Revision      string
	Episode       string
	ClockStart    time.Time
	ClockQuantity int
	Bucket        string
	SubmitAt      time.Time
	Latched       bool
	Deferred      bool
	Hold          string
}

const (
	AutomaticNoticeHoldHandOrder  = "hand_order"
	AutomaticNoticeHoldUnverified = "unverified"
	AutomaticNoticeHoldMandate    = "mandate_verdict"
)

// OrderIntegrityInput is the pure value slice of an order-integrity evaluation
// passed from the daemon into the alert composer.
type OrderIntegrityInput struct {
	AsOf         time.Time
	Status       string
	StatusArm    string
	EvidenceAsOf time.Time
	Scope        stateio.BrokerScope
	Orders       []rpc.OrderView
}

const (
	OrderIntegrityHealthCurrent     = "current"
	OrderIntegrityHealthStale       = "stale"
	OrderIntegrityHealthUnavailable = "unavailable"
)

func orderViewKey(view rpc.OrderView) string {
	scope := strings.TrimSpace(view.Endpoint) + "\x1f" +
		strconv.Itoa(view.ClientID) + "\x1f" +
		strings.ToUpper(strings.TrimSpace(view.Account)) + "\x1f" +
		strings.ToLower(strings.TrimSpace(view.Mode))
	if view.OrderRef != "" {
		return scope + "|ref:" + view.OrderRef
	}
	if view.ReservedOrderID != 0 {
		return scope + "|order:" + strconv.Itoa(view.ReservedOrderID)
	}
	if view.PermID != 0 {
		return scope + "|perm:" + strconv.Itoa(view.PermID)
	}
	return ""
}

// SetWarnLog installs the warning logger. Call it before the first evaluation.
func (c *Composer) SetWarnLog(warnf func(format string, args ...any)) {
	c.warnf = warnf
}

// Authority returns the opaque identity of the scope, safe to publish.
func (s BrokerScope) Authority() string {
	return s.authority
}
