// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"bytes"
	"encoding/binary"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/pkg/ibkr/internal/logging"
)

// TestHandleTickSizeIgnoresStaleReqID verifies that a late size tick carrying a
// retired reqID cannot overwrite a freshly resubscribed line's BidSize/Volume.
func TestHandleTickSizeIgnoresStaleReqID(t *testing.T) {
	t.Parallel()
	c := NewConnector(&ConnectorConfig{})
	defer func() { _ = c.Stop() }()

	c.subMu.Lock()
	c.subscriptions["SYNX"] = &Subscription{
		Symbol:  "SYNX",
		ReqID:   200,
		BidSize: 50,
		Volume:  1000,
	}
	c.reqIDMap[100] = "SYNX"
	c.reqIDMap[200] = "SYNX"
	c.subMu.Unlock()

	// Stale reqID 100 sends BidSize=999 and Volume=9999; must be ignored.
	c.handleTickSize([]string{"2", "6", "100", "0", "999"})
	c.handleTickSize([]string{"2", "6", "100", "8", "9999"})

	c.subMu.RLock()
	sub := c.subscriptions["SYNX"]
	bidSize, vol := sub.BidSize, sub.Volume
	c.subMu.RUnlock()
	if bidSize != 50 || vol != 1000 {
		t.Fatalf("stale reqID 100 overwrote active reqID 200 subscription: bidSize=%d vol=%d, want 50/1000", bidSize, vol)
	}

	// Current reqID 200 still updates normally.
	c.handleTickSize([]string{"2", "6", "200", "0", "75"})
	c.subMu.RLock()
	bidSize = c.subscriptions["SYNX"].BidSize
	c.subMu.RUnlock()
	if bidSize != 75 {
		t.Fatalf("active reqID 200 did not update BidSize: got %d, want 75", bidSize)
	}
}

func encodeTestSystemNotice(tickerID int64, tsMillis int64, code int, msg string) []byte {
	var b []byte
	appendVarint := func(field uint64, v uint64) {
		b = binary.AppendUvarint(b, field<<3)
		b = binary.AppendUvarint(b, v)
	}
	appendString := func(field uint64, s string) {
		b = binary.AppendUvarint(b, (field<<3)|2)
		b = binary.AppendUvarint(b, uint64(len(s)))
		b = append(b, s...)
	}
	if tickerID < 0 {
		appendVarint(1, ^uint64(0))
	} else {
		appendVarint(1, uint64(tickerID))
	}
	if tsMillis > 0 {
		appendVarint(2, uint64(tsMillis))
	}
	appendVarint(3, uint64(code))
	appendString(4, msg)
	return b
}

// TestHandleSystemNotificationIndicativeDisclaimerTimestampedUsesDebug verifies
// that timestamped code-2129 indicative-disclaimer notices stay at DEBUG level,
// matching non-timestamped code-2129 notices.
func TestHandleSystemNotificationIndicativeDisclaimerTimestampedUsesDebug(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	logging.SetLogger(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	logging.Configure("debug")
	t.Cleanup(func() {
		logging.SetLogger(nil)
		logging.Configure("info")
	})

	conn := NewConnection(&ConnectionConfig{ClientID: 42})
	ts := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC).UnixMilli()
	payload := encodeTestSystemNotice(77, ts, 2129, "The product XYZ is provided on an indicative and informational basis only.")
	conn.handleSystemNotificationAtEpoch([]string{"204", string(payload)}, 1)

	out := buf.String()
	if !strings.Contains(out, "level=DEBUG") || strings.Contains(out, "level=INFO") {
		t.Fatalf("timestamped code-2129 indicative disclaimer logged at wrong level:\n%s", out)
	}
}

// TestHandleIBKRErrorFromUsesOriginConnection verifies that handleIBKRErrorFrom
// resolves request aliases from origin.connection rather than an unlocked c.conn
// read, and that lookupReqAlias is nil-safe.
func TestHandleIBKRErrorFromUsesOriginConnection(t *testing.T) {
	t.Parallel()
	if _, ok := (*Connection)(nil).lookupReqAlias(9999); ok {
		t.Fatal("nil connection lookupReqAlias returned ok=true")
	}

	c := NewConnector(&ConnectorConfig{})
	defer func() { _ = c.Stop() }()

	conn := NewConnection(&ConnectionConfig{ClientID: 42})
	conn.statusMu.Lock()
	conn.status = StatusConnected
	conn.statusMu.Unlock()
	conn.aliasMu.Lock()
	conn.reqAlias[9999] = reqAliasEntry{symbol: "SYNX"}
	conn.aliasMu.Unlock()

	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()

	origin := ConnectorSessionBinding{
		connector:  c,
		connection: conn,
		epoch:      conn.BrokerSessionEpoch(),
	}

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				c.mu.Lock()
				c.conn = conn
				c.mu.Unlock()
			}
		}
	}()
	for range inactiveConfirmations {
		_ = c.handleIBKRErrorFrom(origin, []string{"4", "2", "9999", "200", "No security definition has been found for the request"})
	}
	close(stop)
	<-done

	if reason, inactive := c.inactiveReason("SYNX"); !inactive || !strings.Contains(reason, "No security definition") {
		t.Fatalf("expected SYNX to be marked inactive via origin alias lookup; got inactive=%v reason=%q", inactive, reason)
	}
}
