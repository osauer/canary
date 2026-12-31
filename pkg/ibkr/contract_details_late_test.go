// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"testing"
	"time"
)

// An answer that arrives after the caller gave up is cached under the symbol
// that was asked for, as an answer in time is. The broker's own symbol for an
// FX pair is its base currency, which is also a listed ticker: cached under
// that, the pair's contract would answer a later lookup of the ticker.
func TestLateContractDetailsAreCachedUnderTheRequestedSymbol(t *testing.T) {
	t.Parallel()
	c := NewConnector(&ConnectorConfig{})
	c.conn.rateLimiter.Stop()
	detailsCh := make(chan ContractDetailsLite, 1)
	doneCh := make(chan struct{})
	stopCh := make(chan struct{})
	detailsCh <- ContractDetailsLite{Symbol: "USD", SecType: "CASH", Currency: "JPY", ConID: 15016059}
	c.deferContractDetailsCleanup("USD.JPY", 7, detailsCh, doneCh, stopCh, 0, 0)

	deadline := time.Now().Add(5 * time.Second)
	for {
		c.contractMu.RLock()
		pair, asked := c.contractCache["USD.JPY"]
		_, wire := c.contractCache["USD"]
		c.contractMu.RUnlock()
		if wire {
			t.Fatal("the late answer was cached under the broker's symbol USD")
		}
		if asked {
			if pair.ConID != 15016059 {
				t.Fatalf("cached %+v", pair)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the late answer was never cached")
		}
		time.Sleep(time.Millisecond)
	}
	close(doneCh)
	<-stopCh
}
