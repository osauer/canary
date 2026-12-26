// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"crypto/rand"
	"fmt"
	"sync"

	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// A preview token is good on the broker session it was reviewed on and on no
// other. The portfolio generation it carries counts within one connection, so
// two connections can stand at the same number; the session name below cannot
// repeat, across a reconnect or a restart of the daemon.

// tokenProcess names this run of the daemon. The connection counters start
// again with every run, and the token key outlives it.
var tokenProcess = sync.OnceValue(rand.Text)

func tokenSession(connectorEpoch uint64, session ibkrlib.ConnectorSessionBinding) string {
	return fmt.Sprintf("%s/%d/%d", tokenProcess(), connectorEpoch, session.Epoch())
}

// tokenSession is the name of the session a review is pinned to, empty under
// a test seam that has none.
func (a *orderPreviewBrokerAuthority) tokenSession() string {
	if a == nil {
		return ""
	}
	return tokenSession(a.connectorEpoch, a.session)
}

// tokenSessionRefusal refuses a token reviewed on another session than the
// one the write is bound to, a token that names none included.
func tokenSessionRefusal(payload orderPreviewTokenPayload, binding *brokerWriteTransactionBinding) error {
	if binding.testOnly || payload.BrokerSession == tokenSession(binding.connectorEpoch, binding.session) {
		return nil
	}
	return brokerSessionChangedError("since the preview; preview again")
}
