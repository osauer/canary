// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Connect without a context behaves as Connect with a background one: a
// Gateway that ends the session before nextValidId fails the attempt through
// the startAPI backoff, which waits on the context. A nil context used to
// panic in the dial, and the backoff would have panicked after it.
func TestConnectWithoutAContextRetriesStartAPI(t *testing.T) {
	t.Parallel()
	conn := startupTestConnection(serveStartup(t, func(*twsGatewaySession) {}), 1)
	conn.config.AutoReconnect = false
	conn.startupReadBudget = 100 * time.Millisecond
	var none context.Context
	done := make(chan error, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				done <- errors.New("Connect panicked")
			}
		}()
		done <- conn.Connect(none)
	}()
	select {
	case err := <-done:
		_ = conn.Disconnect()
		conn.startAPIMu.Lock()
		failures := conn.startAPIFailures
		conn.startAPIMu.Unlock()
		if err == nil || err.Error() == "Connect panicked" || failures != 1 {
			t.Fatalf("Connect(nil) = %v after %d startAPI failures, want one failure and its backoff", err, failures)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Connect(nil) did not return")
	}
}
