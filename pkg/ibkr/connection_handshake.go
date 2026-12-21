// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// handshake performs the initial IBKR protocol handshake
func (c *Connection) handshake() error {
	attemptPayloads := []string{
		fmt.Sprintf("v%d..%d", minClientVersion, maxClientVersion),
		fmt.Sprintf("v%d", maxClientVersion),
	}

	var sawNoData bool
	// peerEnded keeps the first no-data verdict in which the peer ended the
	// connection (EOF or reset in place of the reply) rather than staying
	// silent, so the final error still says which one it was.
	var peerEnded error

	for idx, payload := range attemptPayloads {
		if err := c.sendHandshakePayload(payload); err != nil {
			return fmt.Errorf("failed to send handshake payload %q: %w", payload, rejectedBeforeHandshake(err))
		}

		err := c.readHandshakeResponse()
		if err == nil {
			return nil
		}
		if errors.Is(err, errHandshakeNoData) {
			sawNoData = true
			// Both a hang-up and a silence retry the same way — the TLS
			// fallback's cue — but only the hang-up is a rejection.
			if peerEnded == nil && errors.Is(err, ErrRejectedBeforeHandshake) {
				peerEnded = err
			}
			c.logConnectAttempt("Client %d: no response to payload %q (attempt %d/%d)", c.config.ClientID, payload, idx+1, len(attemptPayloads))
			continue
		}
		return err
	}

	if sawNoData {
		if peerEnded != nil {
			return fmt.Errorf("no response from IBKR gateway after %d attempts: %w", len(attemptPayloads), peerEnded)
		}
		return fmt.Errorf("%w: no response from IBKR gateway after %d attempts", errHandshakeNoData, len(attemptPayloads))
	}

	return fmt.Errorf("handshake failed: no valid response format detected")
}

func (c *Connection) sendHandshakePayload(versionDescriptor string) error {
	descriptorBytes := append([]byte(versionDescriptor), '\x00')
	var lengthBuf [4]byte
	binary.BigEndian.PutUint32(lengthBuf[:], uint32(len(descriptorBytes)))

	var frame bytes.Buffer
	frame.Grow(4 + len(lengthBuf) + len(descriptorBytes))
	frame.WriteString("API\x00")
	frame.Write(lengthBuf[:])
	frame.Write(descriptorBytes)

	handshakeLogger.Infof("Client %d: sending descriptor %q", c.config.ClientID, versionDescriptor)
	return c.withTransport(true, func() error {
		_, err := c.conn.Write(frame.Bytes())
		return err
	})
}

func (c *Connection) readHandshakeResponse() error {
	const handshakeDeadline = 10 * time.Second
	if err := c.conn.SetReadDeadline(time.Now().Add(handshakeDeadline)); err != nil {
		return fmt.Errorf("handshake set deadline: %w", err)
	}
	defer c.conn.SetReadDeadline(time.Time{})

	head, err := c.reader.Peek(4)
	if err != nil {
		if isHandshakeNoDataErr(err) {
			return handshakeNoData(err)
		}
		return fmt.Errorf("handshake peek failed: %w", err)
	}

	first := head[0]
	if first == '-' || (first >= '0' && first <= '9') {
		return c.readAsciiHandshake()
	}
	return c.readLengthPrefixedHandshake()
}

func (c *Connection) readLengthPrefixedHandshake() error {
	var lengthBuf [4]byte
	if _, err := io.ReadFull(c.reader, lengthBuf[:]); err != nil {
		if isHandshakeNoDataErr(err) {
			return handshakeNoData(err)
		}
		return fmt.Errorf("handshake read frame length: %w", err)
	}

	frameLen := int(binary.BigEndian.Uint32(lengthBuf[:]))
	if frameLen == 0 {
		return errHandshakeNoData
	}
	if frameLen < 0 || frameLen > 4096 {
		return fmt.Errorf("handshake frame length out of bounds: %d", frameLen)
	}

	payload := make([]byte, frameLen)
	if _, err := io.ReadFull(c.reader, payload); err != nil {
		if isHandshakeNoDataErr(err) {
			return handshakeNoData(err)
		}
		return fmt.Errorf("handshake read frame payload: %w", err)
	}

	fieldsRaw := bytes.Split(payload, []byte{0})
	fields := make([]string, 0, len(fieldsRaw))
	for i, raw := range fieldsRaw {
		// Drop a trailing empty field if the payload ended with a null delimiter
		if i == len(fieldsRaw)-1 && len(raw) == 0 {
			continue
		}
		fields = append(fields, string(raw))
	}

	if len(fields) == 0 || fields[0] == "" {
		return errHandshakeNoData
	}

	serverVersion, err := strconv.Atoi(fields[0])
	if err != nil {
		return fmt.Errorf("invalid server version string %q: %w", fields[0], err)
	}

	if serverVersion == -1 {
		if len(fields) < 2 {
			return fmt.Errorf("handshake redirect requested but no target provided")
		}
		return fmt.Errorf("handshake redirect requested: %s", fields[1])
	}

	connTime := ""
	if serverVersion >= 20 {
		if len(fields) >= 2 {
			connTime = fields[1]
		} else {
			handshakeLogger.Warnf("Client %d: server version %d provided no time string", c.config.ClientID, serverVersion)
		}
	}

	if serverVersion < minServerVersionRequired {
		return fmt.Errorf("server version %d is too old (minimum: %d)", serverVersion, minServerVersionRequired)
	}

	c.serverVersion = serverVersion
	c.connTime = connTime
	handshakeLogger.Infof("Client %d: Server Version %d, Time %s (v100 frame)", c.config.ClientID, c.serverVersion, c.connTime)
	return nil
}

func (c *Connection) readAsciiHandshake() error {
	verStr, err := c.readHandshakeCString()
	if err != nil {
		if isHandshakeNoDataErr(err) {
			return handshakeNoData(err)
		}
		return fmt.Errorf("handshake read version string: %w", err)
	}
	if verStr == "" {
		return errHandshakeNoData
	}

	serverVersion, err := strconv.Atoi(verStr)
	if err != nil {
		return fmt.Errorf("invalid server version string %q: %w", verStr, err)
	}

	if serverVersion == -1 {
		redirect, err := c.readHandshakeCString()
		if err != nil {
			return fmt.Errorf("handshake read redirect target: %w", err)
		}
		return fmt.Errorf("handshake redirect requested: %s", redirect)
	}

	connTime := ""
	if serverVersion >= 20 {
		timeStr, err := c.readHandshakeCString()
		if err != nil {
			if !isHandshakeNoDataErr(err) {
				return fmt.Errorf("handshake read time: %w", err)
			}
		} else {
			connTime = timeStr
		}
	}

	if serverVersion < minServerVersionRequired {
		return fmt.Errorf("server version %d is too old (minimum: %d)", serverVersion, minServerVersionRequired)
	}

	c.serverVersion = serverVersion
	c.connTime = connTime
	handshakeLogger.Infof("Client %d: Server Version %d, Time %s (ascii)", c.config.ClientID, c.serverVersion, c.connTime)
	return nil
}

func (c *Connection) readHandshakeCString() (string, error) {
	data, err := c.reader.ReadString('\x00')
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(data, "\x00"), nil
}

// handshakeNoData is the no-data verdict for a failed read of the handshake
// reply. The peer ending the connection (EOF, reset) is a rejection before
// the handshake and says so in the chain; a timeout is a listener that has
// not answered. Both satisfy errHandshakeNoData for the retry and TLS
// fallback logic.
func handshakeNoData(err error) error {
	if wrapped := rejectedBeforeHandshake(err); wrapped != err {
		return fmt.Errorf("%w: %w", errHandshakeNoData, wrapped)
	}
	return errHandshakeNoData
}

// isHandshakeNoDataErr reports whether err means "the peer hung up or went
// silent before sending a handshake response", the trigger for the retry and
// TLS fallback logic:
//
//   - io.EOF / io.ErrUnexpectedEOF: graceful close after we sent the request.
//   - syscall.ECONNRESET: the peer reset the connection before any data.
//   - net.Error with Timeout(): the server accepted but did not reply in time.
func isHandshakeNoDataErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	if netErr, ok := errors.AsType[net.Error](err); ok {
		return netErr.Timeout()
	}
	return false
}

// startAPI sends the start API message to initialize the connection
func (c *Connection) startAPI() error {
	fields := []any{startAPI, 2, c.config.ClientID}
	if c.serverVersion >= minServerVerStartAPICapab {
		// Optional capabilities placeholder – currently unused but must be omitted
		// entirely when the server version predates the field.
		fields = append(fields, "")
	}

	msg := c.encodeMsg(fields...)
	lengthBytes := make([]byte, 4)
	binary.BigEndian.PutUint32(lengthBytes, uint32(len(msg)))

	// Debug: hex dump START_API message
	c.logOutgoingMessageHex(msg)

	sendErr := c.withTransport(true, func() error {
		if c.writer == nil {
			return fmt.Errorf("%w: buffered writer not initialized before startAPI", errStartAPIFailed)
		}
		if _, err := c.writer.Write(lengthBytes); err != nil {
			return fmt.Errorf("%w: failed to send startAPI length: %w", errStartAPIFailed, err)
		}
		if _, err := c.writer.Write(msg); err != nil {
			return fmt.Errorf("%w: failed to send startAPI payload: %w", errStartAPIFailed, err)
		}
		c.logPacketOutbound(msg)
		if err := c.writer.Flush(); err != nil {
			return fmt.Errorf("%w: failed to flush startAPI payload: %w", errStartAPIFailed, err)
		}
		return nil
	})
	if sendErr != nil {
		return sendErr
	}

	// Read the startup burst until nextValidId has set the order-ID
	// namespace and managedAccounts has named the accounts. With "Download
	// open orders on connection" on, the burst opens with an openOrder and an
	// orderStatus per open order and openOrderEnd, then managedAccounts and
	// nextValidId, so its length grows with the open orders. Every message
	// read is processed: the open orders are wanted. An earlier read
	// stopped after ten messages, and four open orders pushed nextValidId past
	// it. Only time spent waiting on the wire counts against the budget, not
	// the handlers' work on each message.
	budget := c.startupReadBudget
	if budget <= 0 {
		budget = defaultStartupReadBudget
	}
	remaining := budget
	defer c.conn.SetReadDeadline(time.Time{}) // Clear deadline

	// Track if we get error 326 (client ID already in use)
	var clientIDError error
	read := 0
	var stopped string
	epoch := c.BrokerSessionEpoch()

	graced := false
	for read < startupMessageCap && clientIDError == nil && !(c.BrokerIDNamespaceReady() && c.accountsEpoch.Load() == epoch) {
		if !graced && c.BrokerIDNamespaceReady() {
			remaining, graced = min(remaining, startupAccountsGrace), true
		}
		c.conn.SetReadDeadline(time.Now().Add(remaining))
		began := time.Now()
		msgBytes, err := c.readMessage()
		remaining -= time.Since(began)
		if err != nil {
			// Capture a client-ID-collision lastError observed mid-read so
			// the caller's retry loop branches on errClientIDInUse rather
			// than the read error itself.
			c.statusMu.RLock()
			if errors.Is(c.lastError, errClientIDInUse) {
				clientIDError = c.lastError
			}
			c.statusMu.RUnlock()

			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				stopped = fmt.Sprintf(" within %s", budget)
				break // The budget ran out before nextValidId
			}
			if errors.Is(err, io.EOF) {
				// EOF after startAPI: if the gateway told us our client ID
				// was in use, surface that specifically so Connect() stops
				// with the collision instead of retrying startAPI.
				c.statusMu.RLock()
				lastErr := c.lastError
				c.statusMu.RUnlock()
				if errors.Is(lastErr, errClientIDInUse) {
					return lastErr
				}
				if clientIDError != nil {
					return clientIDError
				}
				return fmt.Errorf("%w: connection closed by server after startAPI", errStartAPIFailed)
			}
			// Log but don't fail on read errors during initialization
			c.logReadFailure(connectLogger, true, err, "Error reading initial message: %v", err)
			stopped = fmt.Sprintf(" (read error: %v)", err)
			break
		}
		read++

		// Process the initial message
		c.processMessage(msgBytes)

		c.statusMu.RLock()
		if errors.Is(c.lastError, errClientIDInUse) {
			clientIDError = c.lastError
		}
		c.statusMu.RUnlock()
	}

	// If we detected client ID error, return it
	if clientIDError != nil {
		return clientIDError
	}
	if !c.BrokerIDNamespaceReady() {
		return c.sessionNotStarted(read, fmt.Errorf("%w: %w after %d messages%s", errStartAPIFailed, errNoNextValidID, read, stopped))
	}

	return nil
}

// sessionNotStarted records a START_API the Gateway accepted without the
// session starting, with the messages it sent first, and returns err. An
// attempt that fails before START_API clears it with a nil err, so the
// failure reported is always the latest attempt's.
func (c *Connection) sessionNotStarted(read int, err error) error {
	c.startAPIMu.Lock()
	c.sessionStartErr, c.sessionStartRead = err, read
	c.startAPIMu.Unlock()
	return err
}

// SessionStartFailure reports why the latest connect attempt's API session
// did not start after the Gateway accepted the socket and answered the
// version handshake, and how many messages the Gateway sent after START_API.
// It is readable while Connect is still retrying, and nil before such a
// failure and once a session starts.
func (c *Connection) SessionStartFailure() (messages int, err error) {
	if c == nil {
		return 0, nil
	}
	c.startAPIMu.Lock()
	defer c.startAPIMu.Unlock()
	return c.sessionStartRead, c.sessionStartErr
}

func (c *Connection) resetHandshakeReady() {
	c.handshakeMu.Lock()
	c.handshakeReady = make(chan struct{})
	c.handshakeMu.Unlock()
}

func (c *Connection) signalHandshakeReady() {
	c.handshakeMu.RLock()
	ch := c.handshakeReady
	c.handshakeMu.RUnlock()
	if ch == nil {
		return
	}
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func (c *Connection) waitForHandshakeReady() error {
	return c.waitForHandshakeReadyContext(context.Background())
}

func (c *Connection) waitForHandshakeReadyContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.handshakeMu.RLock()
	ch := c.handshakeReady
	c.handshakeMu.RUnlock()
	if ch == nil {
		return fmt.Errorf("handshake readiness channel not initialized")
	}

	select {
	case <-ch:
		return nil
	default:
	}

	timeout := c.config.ConnectTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}

	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-c.ctx.Done():
		return fmt.Errorf("connection context closed before handshake ready: %w", c.ctx.Err())
	case <-time.After(timeout):
		return fmt.Errorf("timeout waiting for handshake readiness")
	}
}
