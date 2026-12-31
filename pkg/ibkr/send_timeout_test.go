// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// stalledPeerConn shortens the send deadline so a peer that reads nothing
// times a write out in milliseconds instead of socketWriteTimeout.
type stalledPeerConn struct{ net.Conn }

func (s stalledPeerConn) SetWriteDeadline(t time.Time) error {
	if short := time.Now().Add(50 * time.Millisecond); !t.IsZero() && t.After(short) {
		t = short
	}
	return s.Conn.SetWriteDeadline(t)
}

// A Gateway that stops reading leaves a send to run into its deadline. The
// buffered writer keeps that error, so no later send can succeed, while the
// ticks still arriving keep the heartbeat fresh: the session has to end there
// and then, with its socket closed, so the reconnect runs.
func TestSendTimeoutEndsTheSession(t *testing.T) {
	t.Parallel()
	sends := map[string]func(*Connection, []byte) error{
		"general send":   func(c *Connection, msg []byte) error { return c.sendMessage(msg) },
		"typed send":     func(c *Connection, msg []byte) error { return c.sendMessageWithType(msg, RequestTypeMarketData) },
		"heartbeat send": func(c *Connection, _ []byte) error { return c.RequestCurrentTime() },
	}
	for name, send := range sends {
		t.Run(name, func(t *testing.T) {
			conn := NewConnection(&ConnectionConfig{ClientID: 7, HeartbeatInterval: time.Hour}) // no auto-reconnect: nothing dials
			t.Cleanup(func() { conn.rateLimiter.Stop() })
			conn.lastHeartbeatNano.Store(time.Now().UnixNano()) // ticks still arrive: the heartbeat is fresh
			conn.wg.Add(1)
			go conn.heartbeatMonitor()
			t.Cleanup(func() { conn.stopOnce.Do(func() { close(conn.stopChan) }) })
			client, server := net.Pipe()                         // the server side never reads
			t.Cleanup(func() { client.Close(); server.Close() }) // runs first: frees a stuck send
			var lost atomic.Int32
			conn.SetOnDisconnect(func(error) { lost.Add(1) })
			conn.attachSocket(stalledPeerConn{client})
			conn.status = StatusConnected
			setServerVersionReady(conn, maxClientVersion)

			sent := make(chan error, 1)
			go func() { sent <- send(conn, conn.encodeMsg(reqCurrentTime, "1")) }()
			select {
			case err := <-sent:
				if err == nil {
					t.Fatal("a send to a peer that reads nothing succeeded")
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the send never returned within 30s")
			}

			deadline := time.Now().Add(2 * time.Second)
			for conn.Status() == StatusConnected && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			if got := conn.Status(); got != StatusDisconnected {
				t.Fatalf("status after a timed-out send = %v, want the session ended", got)
			}
			_ = server.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, err := io.Copy(io.Discard, server); err != nil {
				t.Fatalf("the socket was left open after the timed-out send: %v", err)
			}
			if err := send(conn, conn.encodeMsg(reqCurrentTime, "1")); err == nil {
				t.Fatal("a send after the session ended succeeded")
			}
			if got := lost.Load(); got != 1 {
				t.Fatalf("disconnect reported %d times, want once", got)
			}
		})
	}
}
