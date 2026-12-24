// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"errors"
	"fmt"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Causes a trading refusal can carry beside ErrTradingDisabled. They are
// matched by type; their text never decides anything.
var (
	// errBrokerSessionChanged: the broker session a review or an order was
	// bound to ended.
	errBrokerSessionChanged = ibkrlib.ErrSessionChanged
	// errOrderWritesNotBuilt: this build has no order writes at all.
	errOrderWritesNotBuilt = errors.New("order writes are not in this build")
	// errPreviewTokenExpired: the reviewed order is past its time.
	errPreviewTokenExpired = errors.New("order preview token expired")
	// errOrderJournalAbsent: this daemon keeps no order journal, so it has
	// sent nothing. An unreadable journal is not this error, and neither is
	// any other refusal.
	errOrderJournalAbsent = errors.New("order journal is unavailable")
)

// tradingRefusal is a refusal with a typed cause and, where a gate named
// them, its blockers. It reads as err and matches both err and cause.
type tradingRefusal struct {
	err      error
	cause    error
	blockers []rpc.TradingBlocker
}

func (r *tradingRefusal) Error() string { return r.err.Error() }

func (r *tradingRefusal) Unwrap() []error {
	if r.cause == nil {
		return []error{r.err}
	}
	return []error{r.err, r.cause}
}

// brokerSessionChangedError refuses because the session ended at the named
// step.
func brokerSessionChangedError(when string) error {
	return &tradingRefusal{err: fmt.Errorf("%w: %w %s", ErrTradingDisabled, errBrokerSessionChanged, when)}
}

// keepSessionChange returns err, still matching errBrokerSessionChanged when
// inner, whose text err quotes, did.
func keepSessionChange(err, inner error) error {
	if errors.Is(inner, errBrokerSessionChanged) {
		return &tradingRefusal{err: err, cause: errBrokerSessionChanged}
	}
	return err
}

// Reasons rpc.Error.Reason gives for a trading_disabled refusal whose gate
// named no blocker.
const (
	refusalReasonTradingDisabled = "trading_disabled"
	refusalReasonTokenExpired    = "preview_token_expired"
	refusalReasonRefused         = "order_refused"
)

// refusalDetail is what a refusal says beyond its code: the blockers its gate
// named, and one reason a program can act on.
func refusalDetail(code string, err error) (reason string, blockers []rpc.TradingBlocker) {
	if refused, ok := errors.AsType[*previewRefusal](err); ok {
		blockers = refused.blockers
	} else if refused, ok := errors.AsType[*tradingRefusal](err); ok {
		blockers = refused.blockers
	}
	blockers = append([]rpc.TradingBlocker(nil), blockers...)
	if code == rpc.CodeTradingDisabled && errors.Is(err, errTradingFrozen) {
		// A freeze set during admission also raises the changed-controls gate.
		return tradingFrozenBlockerCode, blockers
	}
	if len(blockers) > 0 {
		return blockers[0].Code, blockers
	}
	if code != rpc.CodeTradingDisabled {
		return "", nil
	}
	switch {
	case errors.Is(err, errBrokerSessionChanged):
		return previewBrokerSessionChangedCode, nil
	case errors.Is(err, errPreviewTokenExpired):
		return refusalReasonTokenExpired, nil
	case err == ErrTradingDisabled, errors.Is(err, errOrderWritesNotBuilt):
		return refusalReasonTradingDisabled, nil
	}
	return refusalReasonRefused, nil
}
