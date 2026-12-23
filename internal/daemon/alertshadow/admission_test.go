// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

func alertShadowTestBrokerScope(t *testing.T) BrokerScope {
	t.Helper()
	scope, err := NewBrokerScope(stateio.BrokerScope{Account: "DU-SHADOW", Mode: rpc.AccountModePaper})
	if err != nil {
		t.Fatal(err)
	}
	return scope
}

func TestAlertProducerWaitingForWriterHonorsCancellation(t *testing.T) {
	c := NewComposer(&EpisodeRegistry{})
	input := DataHealthInput{AsOf: time.Now().UTC(), Scope: alertShadowTestBrokerScope(t)}
	c.mu.Lock()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := c.ObserveDataHealth(ctx, input)
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		c.mu.Unlock()
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "wait for alert producer") {
			t.Fatalf("cancelled admission did not identify lock contention: %v", err)
		}
	case <-time.After(250 * time.Millisecond):
		c.mu.Unlock()
		<-done
		t.Fatal("cancelled producer remained blocked behind another writer")
	}
	if len(c.scopes) != 0 {
		t.Fatal("cancelled admission mutated producer state")
	}
}
