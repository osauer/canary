// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// A socket this side closes on purpose (Disconnect, the connect retry)
// unblocks the reader with net.ErrClosed. That is the reader being told to
// stop, and it must not be logged as a read error on every reconnect.
func TestReaderStopsQuietlyWhenItsSocketIsClosed(t *testing.T) {
	buf := captureConnectorLogs(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			accepted <- c
		}
	}()
	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	server := <-accepted
	defer server.Close()

	conn := NewConnection(nil)
	t.Cleanup(func() { conn.rateLimiter.Stop() })
	conn.config.AutoReconnect = false
	conn.conn = client
	conn.reader = bufio.NewReader(client)
	conn.status = StatusConnected
	conn.wg.Add(1)
	go conn.readMessages()

	// Disconnect's order: the status changes first, then the socket closes.
	conn.setStatus(StatusDisconnected)
	_ = client.Close()
	done := make(chan struct{})
	go func() {
		conn.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("reader did not exit after its socket closed")
	}
	if lines := logLines(buf, "level=ERROR"); len(lines) != 0 {
		t.Fatalf("a deliberate close was logged as an error: %q", lines)
	}
	if lines := logLines(buf, "Failed to read length"); len(lines) != 0 {
		t.Fatalf("a deliberate close was logged as a failed read: %q", lines)
	}
}

// A market-data request that names symbol, security type, exchange and
// currency is resolved by the broker; its conID=0 is the normal state before
// contract details arrive, not a misaligned frame. A frame the broker cannot
// resolve still warns, and the summary reads the tick fields at their real
// positions.
func TestReqMktDataByContractDescriptionIsNotAMisalignment(t *testing.T) {
	conn, _ := newReadyWireTestConnection(t)
	frame := func(contract Contract, reqID int, ticks string) []string {
		return conn.decodeOutboundMessage(conn.encodeMsg(conn.buildReqMktDataFields(contract, reqID, ticks, false, false)...))
	}
	pending := frame(Contract{Symbol: "SPY", SecType: "STK", Exchange: "SMART", PrimaryExch: "ARCA", Currency: "USD"}, 7, "100,101")
	w, ok := summarizeReqMktDataFields(pending)
	if !ok || !w.Expected || !strings.Contains(w.Summary, "ticks=100,101 snap=0 regSnap=0") || !strings.Contains(w.Summary, "(contract details pending)") {
		t.Fatalf("described contract summary = %+v ok=%t", w, ok)
	}
	if _, ok := summarizeReqMktDataFields(frame(Contract{ConID: 756733, Symbol: "SPY", SecType: "STK", Exchange: "SMART", Currency: "USD"}, 8, "")); ok {
		t.Fatal("a resolved contract is not suspicious")
	}
	bare := frame(Contract{Symbol: "QQQ", SecType: "STK", Currency: "USD"}, 9, "")
	if w, ok := summarizeReqMktDataFields(bare); !ok || w.Expected {
		t.Fatalf("a request without an exchange cannot be resolved by the broker: %+v ok=%t", w, ok)
	}

	buf := captureConnectorLogs(t)
	conn.logSuspiciousOutbound(reqMktData, pending)
	if lines := logLines(buf, "Protocol misalignment"); len(lines) != 0 {
		t.Fatalf("the expected pre-resolution frame was warned about: %q", lines)
	}
	conn.logSuspiciousOutbound(reqMktData, bare)
	if lines := logLines(buf, "Protocol misalignment for QQQ"); len(lines) != 1 {
		t.Fatalf("an unresolvable frame must still warn once: %q", lines)
	}
}

// A frame is decoded only for the misalignment check or for the wire tap.
func TestOutboundFramesAreDecodedOnlyForAReader(t *testing.T) {
	conn, _ := newReadyWireTestConnection(t)
	conn.wireTap = nil
	contract := Contract{ConID: 756733, Symbol: "SPY", SecType: "STK", Exchange: "SMART", Currency: "USD"}
	quote := conn.encodeMsg(conn.buildReqMktDataFields(contract, 7, "", false, false)...)
	cancel := conn.encodeMsg(cancelMktData, 2, 7)
	if fields := conn.inspectOutbound(reqMktData, quote); len(fields) == 0 {
		t.Fatal("a market-data request was not decoded for its check")
	}
	if fields := conn.inspectOutbound(cancelMktData, cancel); fields != nil {
		t.Fatalf("a cancel nothing reads was decoded: %q", fields)
	}
	conn.wireTap = &WireInterceptor{}
	if fields := conn.inspectOutbound(cancelMktData, cancel); len(fields) == 0 {
		t.Fatal("the wire tap got no fields")
	}
}

// Fields come out the same whether a frame's text is shared (a tick) or copied
// field by field (a long answer), and a tick costs its fields, their text and
// nothing per field.
func TestInboundFieldsAreTheSameAtEverySize(t *testing.T) {
	conn, _ := newReadyWireTestConnection(t)
	for _, long := range []int{0, sharedFrameBytes} {
		frame := conn.encodeMsg(msgTickPrice, "6", "7", "", "101.25", strings.Repeat("x", long))
		got := conn.decodeMessage(frame)
		want := []string{strconv.Itoa(msgTickPrice), "6", "7", "", "101.25", strings.Repeat("x", long), ""}
		if !slices.Equal(got, want) {
			t.Fatalf("frame of %d bytes: %q, want %q", len(frame), got, want)
		}
	}
	tick := conn.encodeMsg(msgTickPrice, "6", "1234", "1", "101.25", "300", "0")
	if allocs := testing.AllocsPerRun(100, func() { conn.decodeMessage(tick) }); allocs > 2 {
		t.Fatalf("a tick took %v allocations, want 2", allocs)
	}
}

// A length cut off by a closed socket is an unexpected end, not a clean one.
func TestReadMessageAcrossShortReads(t *testing.T) {
	conn := &Connection{config: &ConnectionConfig{}}
	conn.reader = bufio.NewReader(iotest.OneByteReader(bytes.NewReader([]byte{0, 0, 0, 2, 'o', 'k', 0, 0, 0, 0, 0, 0})))
	if msg, err := conn.readMessage(); err != nil || string(msg) != "ok" {
		t.Fatalf("message = %q, %v", msg, err)
	}
	if msg, err := conn.readMessage(); err != nil || len(msg) != 0 {
		t.Fatalf("empty message = %q, %v", msg, err)
	}
	if _, err := conn.readMessage(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("cut length = %v, want an unexpected end", err)
	}
}
