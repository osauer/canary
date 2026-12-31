// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"strings"
	"testing"
	"time"
)

const syntheticHMDSPacing = "Historical Market Data Service error message:Historical data request pacing violation"

// A burst of historical pacing answers (error 162) pauses historical
// requests only. Orders, previews, account reads, subscriptions and the
// heartbeat stay admitted however many arrive.
func TestHistoricalPacingErrorsPauseOnlyHistoricalRequests(t *testing.T) {
	t.Parallel()
	c, _ := newReadyWireTestConnection(t)
	epoch := c.BrokerSessionEpoch()
	for range 3 * c.rateLimiter.circuitThreshold {
		c.processErrorMessageAtEpoch([]string{"4", "2", "9101", "162", syntheticHMDSPacing}, epoch)
	}
	for name, rt := range map[string]RequestType{
		"order":              RequestTypeOrder,
		"general":            RequestTypeGeneral,
		"market data":        RequestTypeMarketData,
		"market data cancel": RequestTypeMarketDataCancel,
		"heartbeat":          RequestTypeHeartbeat,
	} {
		if err := c.rateLimiter.checkCircuit(rt); err != nil {
			t.Errorf("historical pacing refused a %s request: %v", name, err)
		}
	}
	if err := c.rateLimiter.Submit(RequestTypeOrder, func() error { return nil }); err != nil {
		t.Errorf("historical pacing refused an order submit: %v", err)
	}
	if got := c.rateLimiter.GetMetrics().ConsecutiveErrors; got != 0 {
		t.Errorf("historical pacing counted as %d socket rate-limit errors", got)
	}
	err := c.rateLimiter.checkCircuit(RequestTypeHistorical)
	if err == nil || !strings.Contains(err.Error(), "historical pacing") {
		t.Fatalf("historical request after repeated pacing errors: %v", err)
	}
	if err := c.rateLimiter.Submit(RequestTypeHistorical, func() error { t.Error("sent"); return nil }); err == nil {
		t.Error("historical submit admitted during the pacing pause")
	}

	// The pause is bounded by the cooldown and ends by itself.
	c.rateLimiter.circuitMu.Lock()
	until := c.rateLimiter.historicalOpenUntil
	c.rateLimiter.historicalOpenUntil = time.Now().Add(-time.Second)
	c.rateLimiter.circuitMu.Unlock()
	if wait := time.Until(until); wait > c.rateLimiter.circuitCooldown {
		t.Errorf("historical pause of %s exceeds the cooldown", wait)
	}
	if err := c.rateLimiter.checkCircuit(RequestTypeHistorical); err != nil {
		t.Errorf("expired historical pause still refuses: %v", err)
	}
}

// Fewer pacing errors than the threshold, a quiet interval, or a receipt
// from an earlier session do not pause historical requests.
func TestHistoricalPacingPauseNeedsARecentBurst(t *testing.T) {
	t.Parallel()
	c, _ := newReadyWireTestConnection(t)
	rl := c.rateLimiter
	epoch := c.BrokerSessionEpoch()
	pacing := []string{"4", "2", "9102", "162", syntheticHMDSPacing}
	for range rl.circuitThreshold - 1 {
		c.processErrorMessageAtEpoch(pacing, epoch)
	}
	c.processErrorMessageAtEpoch(pacing, epoch+1)
	c.processErrorMessageAtEpoch([]string{"4", "2", "9102", "162", "Historical Market Data Service error message:HMDS query returned no data"}, epoch)
	if err := rl.checkCircuit(RequestTypeHistorical); err != nil {
		t.Fatalf("paused below the threshold: %v", err)
	}
	rl.circuitMu.Lock()
	rl.lastHistoricalPacingError = time.Now().Add(-2 * rl.circuitCooldown)
	rl.circuitMu.Unlock()
	c.processErrorMessageAtEpoch(pacing, epoch)
	if err := rl.checkCircuit(RequestTypeHistorical); err != nil {
		t.Fatalf("a quiet interval did not restart the count: %v", err)
	}
}

// Error 100 is the socket-wide message-rate limit: five of them still stop
// every request type except the heartbeat and a subscription cancel.
func TestSocketRateLimitErrorsStillBlockOrders(t *testing.T) {
	t.Parallel()
	c, _ := newReadyWireTestConnection(t)
	epoch := c.BrokerSessionEpoch()
	for range c.rateLimiter.circuitThreshold {
		c.processErrorMessageAtEpoch([]string{"4", "2", "-1", "100", "Max rate of messages per second has been exceeded"}, epoch)
	}
	for name, rt := range map[string]RequestType{
		"order":       RequestTypeOrder,
		"general":     RequestTypeGeneral,
		"market data": RequestTypeMarketData,
		"historical":  RequestTypeHistorical,
	} {
		if err := c.rateLimiter.checkCircuit(rt); err == nil || !strings.Contains(err.Error(), "circuit breaker") {
			t.Errorf("five error-100s admitted a %s request: %v", name, err)
		}
	}
	for _, rt := range []RequestType{RequestTypeHeartbeat, RequestTypeMarketDataCancel} {
		if err := c.rateLimiter.checkCircuit(rt); err != nil {
			t.Errorf("type %d refused by the circuit: %v", rt, err)
		}
	}
}
