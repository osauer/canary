// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"fmt"
)

// GetNextOrderID reserves the next broker order ID after TWS has supplied a
// nextValidId for the current socket. Request and order IDs share one local
// monotonic namespace because msgErrMsg/msg-204 multiplex both kinds through
// one integer field. Zero means nextValidId has not arrived or the signed
// 32-bit broker namespace is exhausted; callers must not send an order then.
func (c *Connection) GetNextOrderID() int {
	id, _, err := c.reserveNextOrderID()
	if err != nil {
		return 0
	}
	return id
}

// reserveNextOrderID returns both the reserved ID and the exact socket epoch
// that owned the reservation. The pair is read atomically with readiness so a
// caller can bind any later claim and write to the same socket generation.
func (c *Connection) reserveNextOrderID() (int, uint64, error) {
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	return c.reserveNextOrderIDLocked()
}

func (c *Connection) reserveNextOrderIDForEpoch(expectedEpoch uint64) (int, uint64, error) {
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	if epoch := c.brokerSessionEpoch.Load(); epoch != expectedEpoch {
		return 0, epoch, fmt.Errorf("%w: broker socket generation changed before order ID reservation", ErrBrokerIDNamespaceConflict)
	}
	return c.reserveNextOrderIDLocked()
}

func (c *Connection) reserveNextOrderIDLocked() (int, uint64, error) {
	epoch := c.brokerSessionEpoch.Load()
	if !c.haveNextValidID || c.brokerIDExhausted {
		return 0, epoch, fmt.Errorf("broker order ID unavailable before nextValidId or after namespace exhaustion")
	}
	id := max(c.nextOrderID, c.reqIDSeq, c.orderIDFloor+1)
	if id <= 0 {
		id = 1
	}
	if id > maxProtoInt32 {
		c.brokerIDExhausted = true
		return 0, epoch, fmt.Errorf("broker order ID unavailable before nextValidId or after namespace exhaustion")
	}
	if id == maxProtoInt32 {
		c.brokerIDExhausted = true
	} else {
		c.nextOrderID = id + 1
	}
	c.reservedOrderIDs[id] = struct{}{}
	return id, epoch, nil
}

// raiseOrderIDFloor keeps every later order ID above floor. An order sent
// untransmitted may still sit in TWS under its ID, and a second placeOrder
// on that ID would change or transmit it; whether TWS counts such an order
// in nextValidId is unproven, so the client does not rely on it.
func (c *Connection) raiseOrderIDFloor(floor int) {
	if c == nil || floor <= 0 || floor >= maxProtoInt32 {
		return
	}
	c.reqIDMu.Lock()
	c.orderIDFloor = max(c.orderIDFloor, floor)
	c.reqIDMu.Unlock()
}

func (c *Connection) observeNextValidOrderID(id int) {
	if id <= 0 || id > maxProtoInt32 {
		return
	}
	c.reqIDMu.Lock()
	c.observeNextValidOrderIDLocked(id)
	c.reqIDMu.Unlock()
}

func (c *Connection) observeNextValidOrderIDAtEpoch(id int, epoch uint64) {
	if id <= 0 || id > maxProtoInt32 {
		return
	}
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	if c.brokerSessionEpoch.Load() != epoch {
		return
	}
	c.observeNextValidOrderIDLocked(id)
}

func (c *Connection) observeNextValidOrderIDLocked(id int) {
	c.haveNextValidID = true
	if id > c.nextOrderID {
		c.nextOrderID = id
	}
	if c.reqIDSeq > c.nextOrderID {
		c.nextOrderID = c.reqIDSeq
	}
}

func (c *Connection) resetOrderIDReadiness() {
	c.inboundEpochMu.Lock()
	defer c.inboundEpochMu.Unlock()
	// The canonical order is inbound generation then evidence. msgErr handling
	// holds the inbound read side while its side effects may take evidence read
	// locks; reversing these here creates a writer-preference deadlock when an
	// evidence writer is already queued.
	unlockEvidence := c.lockEvidenceChange()
	defer unlockEvidence()
	c.reqIDMu.Lock()
	// Epoch, readiness, and reservation provenance are one state transition.
	// Claims holding reqIDMu see either the complete old epoch or the complete
	// reset epoch, never a mixed combination.
	c.brokerSessionEpoch.Add(1)
	c.haveNextValidID = false
	clear(c.reservedOrderIDs)
	clear(c.reservedRequestIDs)
	clear(c.reportedOwnOrderIDs)
	clear(c.reportedOrderPermIDs)
	clear(c.modifyPreviewIDs)
	clear(c.modifyStatusUncertain)
	clear(c.modifyLocalIdentity)
	c.reqIDMu.Unlock()
	c.invalidateUnstampedObservationAuthority()
	c.mktDataTypeMu.Lock()
	clear(c.mktDataType)
	c.mktDataTypeMu.Unlock()
	c.lastHeartbeatNano.Store(0)
}

// GetNextRequestID reserves and returns the next connection-local request ID.
// Request and order IDs deliberately share one monotonic frontier so a delayed
// broker error can never be reinterpreted as a later order event. Zero means
// the signed 32-bit broker namespace is exhausted.
func (c *Connection) GetNextRequestID() int {
	reqID, _, err := c.reserveNextRequestID()
	if err != nil {
		return 0
	}
	return reqID
}

func (c *Connection) reserveNextRequestID() (int, uint64, error) {
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	return c.reserveNextRequestIDLocked()
}

func (c *Connection) reserveNextRequestIDForEpoch(expectedEpoch uint64) (int, uint64, error) {
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	if epoch := c.brokerSessionEpoch.Load(); epoch != expectedEpoch {
		return 0, epoch, fmt.Errorf("%w: broker socket generation changed before request ID reservation", ErrBrokerIDNamespaceConflict)
	}
	return c.reserveNextRequestIDLocked()
}

func (c *Connection) reserveNextRequestIDLocked() (int, uint64, error) {
	epoch := c.brokerSessionEpoch.Load()
	if !c.haveNextValidID || c.brokerIDExhausted {
		return 0, epoch, fmt.Errorf("broker request/order id namespace unavailable")
	}
	reqID := max(c.reqIDSeq, c.nextOrderID)
	if reqID <= 0 {
		reqID = 1
	}
	if reqID > maxProtoInt32 {
		c.brokerIDExhausted = true
		return 0, epoch, fmt.Errorf("broker request/order id namespace unavailable")
	}
	if reqID == maxProtoInt32 {
		c.brokerIDExhausted = true
	} else {
		c.reqIDSeq = reqID + 1
	}
	c.reservedRequestIDs[reqID] = struct{}{}
	return reqID, epoch, nil
}

func (c *Connection) nextRequestID() (int, error) {
	id, epoch, err := c.reserveNextRequestID()
	if err != nil {
		return 0, err
	}
	if _, err := c.claimRequestIDForEpoch(id, epoch); err != nil {
		return 0, err
	}
	return id, nil
}

func (c *Connection) nextRequestIDForForwarding() (int, error) {
	id, _, err := c.nextRequestIDForForwardingWithEpoch()
	return id, err
}

func (c *Connection) nextRequestIDForForwardingWithEpoch() (int, uint64, error) {
	return c.reserveNextRequestID()
}

// discardRequestIDReservation drops retry provenance without moving the
// frontier backward. It is used when an internally generated request ID never
// reaches the Connection claim/send boundary.
func (c *Connection) discardRequestIDReservation(id int) {
	if c == nil || id <= 0 {
		return
	}
	c.reqIDMu.Lock()
	delete(c.reservedRequestIDs, id)
	c.reqIDMu.Unlock()
}

func (c *Connection) discardOrderIDReservation(id int) {
	if c == nil || id <= 0 {
		return
	}
	c.reqIDMu.Lock()
	delete(c.reservedOrderIDs, id)
	c.reqIDMu.Unlock()
}

func (c *Connection) claimRequestID(id int) error {
	_, err := c.claimRequestIDCurrentEpoch(id)
	return err
}

func (c *Connection) claimRequestIDCurrentEpoch(id int) (uint64, error) {
	if id <= 0 || id > maxProtoInt32 {
		return 0, fmt.Errorf("%w: request ID is outside the signed 32-bit broker namespace", ErrBrokerIDNamespaceConflict)
	}
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	return c.claimRequestIDLocked(id, nil)
}

func (c *Connection) claimRequestIDForEpoch(id int, expectedEpoch uint64) (uint64, error) {
	if id <= 0 || id > maxProtoInt32 {
		return 0, fmt.Errorf("%w: request ID is outside the signed 32-bit broker namespace", ErrBrokerIDNamespaceConflict)
	}
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	return c.claimRequestIDLocked(id, &expectedEpoch)
}

func (c *Connection) claimRequestIDLocked(id int, expectedEpoch *uint64) (uint64, error) {
	epoch := c.brokerSessionEpoch.Load()
	if expectedEpoch != nil && epoch != *expectedEpoch {
		return epoch, fmt.Errorf("%w: broker socket generation changed before request ID claim", ErrBrokerIDNamespaceConflict)
	}
	if !c.haveNextValidID {
		return epoch, fmt.Errorf("%w: nextValidId has not established the current socket request namespace", ErrBrokerIDNamespaceConflict)
	}
	_, reserved := c.reservedRequestIDs[id]
	if !reserved {
		frontier := max(c.reqIDSeq, c.nextOrderID)
		if c.brokerIDExhausted || id < frontier {
			return epoch, fmt.Errorf("%w: explicit request ID is behind the consumed request/order frontier", ErrBrokerIDNamespaceConflict)
		}
	}
	delete(c.reservedRequestIDs, id)
	if id >= maxProtoInt32 {
		c.brokerIDExhausted = true
		return epoch, nil
	}
	next := id + 1
	if c.reqIDSeq < next {
		c.reqIDSeq = next
	}
	if c.nextOrderID < next {
		c.nextOrderID = next
	}
	return epoch, nil
}

func (c *Connection) orderIDOwned(id int) bool {
	if id <= 0 {
		return false
	}
	c.ordersMu.RLock()
	_, open := c.openOrders[id]
	c.ordersMu.RUnlock()
	return open || c.IsWhatIfOrderID(id)
}

func (c *Connection) claimOrderIDCurrentEpoch(id int, alreadyOwned bool) (uint64, error) {
	if id <= 0 || id > maxProtoInt32 {
		return 0, fmt.Errorf("%w: order ID is outside the signed 32-bit broker namespace", ErrBrokerIDNamespaceConflict)
	}
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	return c.claimOrderIDLocked(id, alreadyOwned, nil, nil, nil)
}

func (c *Connection) claimOrderIDForEpoch(id int, alreadyOwned bool, expectedEpoch uint64) (uint64, error) {
	if id <= 0 || id > maxProtoInt32 {
		return 0, fmt.Errorf("%w: order ID is outside the signed 32-bit broker namespace", ErrBrokerIDNamespaceConflict)
	}
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	return c.claimOrderIDLocked(id, alreadyOwned, &expectedEpoch, nil, nil)
}

// claimOrderIDLocked claims an explicit order ID on the current socket
// generation. Below the frontier it accepts an ID reserved for this send, one
// this process placed (alreadyOwned), or one the broker reported on this
// generation as an open order of this client whose report names change, the
// order the caller means to change (#120); without change a report never
// suffices, and a send that names change claims only through ownership or
// the report, never because the ID lies at or above the frontier. fresh, when
// not nil, reports whether the ID was claimed as a new order's (no change
// named; reserved for it, or at or above the frontier) rather than as an
// order this process placed or the broker reported.
func (c *Connection) claimOrderIDLocked(id int, alreadyOwned bool, expectedEpoch *uint64, change *OrderChangeIdentity, fresh *bool) (uint64, error) {
	epoch := c.brokerSessionEpoch.Load()
	if expectedEpoch != nil && epoch != *expectedEpoch {
		return epoch, fmt.Errorf("%w: broker socket generation changed before order ID claim", ErrBrokerIDNamespaceConflict)
	}
	if !c.haveNextValidID {
		return epoch, fmt.Errorf("%w: nextValidId has not established the current socket order namespace", ErrBrokerIDNamespaceConflict)
	}
	if _, requestReserved := c.reservedRequestIDs[id]; requestReserved {
		return epoch, fmt.Errorf("%w: order ID is owned by a reserved read-only request", ErrBrokerIDNamespaceConflict)
	}
	_, reserved := c.reservedOrderIDs[id]
	report, reported := c.reportedOwnOrderIDs[id]
	reported = reported && report.matches(change)
	ahead := !c.brokerIDExhausted && id >= max(c.reqIDSeq, c.nextOrderID)
	switch {
	case change != nil && !alreadyOwned && !reported:
		return epoch, fmt.Errorf("%w: the order to change is neither this process's nor reported by the broker for this client on the current connection", ErrBrokerIDNamespaceConflict)
	case !reserved && !alreadyOwned && !reported && !ahead:
		return epoch, fmt.Errorf("%w: explicit order ID is behind the consumed request/order frontier", ErrBrokerIDNamespaceConflict)
	}
	if fresh != nil {
		*fresh = change == nil && (reserved || ahead)
	}
	delete(c.reservedOrderIDs, id)
	if id >= maxProtoInt32 {
		c.brokerIDExhausted = true
		return epoch, nil
	}
	next := id + 1
	if c.reqIDSeq < next {
		c.reqIDSeq = next
	}
	if c.nextOrderID < next {
		c.nextOrderID = next
	}
	return epoch, nil
}

// claimOrderIDForForwardingAtEpoch validates a Connector-level explicit ID
// and leaves one exact reservation for the subsequent Connection place/WhatIf
// encoder.
func (c *Connection) claimOrderIDForForwardingAtEpoch(id int, alreadyOwned bool, expectedEpoch *uint64, change *OrderChangeIdentity) (uint64, error) {
	epoch, _, err := c.claimOrderIDForForwardingAtEpochFresh(id, alreadyOwned, expectedEpoch, change)
	return epoch, err
}

// claimOrderIDForForwardingAtEpochFresh is claimOrderIDForForwardingAtEpoch
// that also reports whether the ID was claimed as a new order's.
func (c *Connection) claimOrderIDForForwardingAtEpochFresh(id int, alreadyOwned bool, expectedEpoch *uint64, change *OrderChangeIdentity) (uint64, bool, error) {
	if id <= 0 || id > maxProtoInt32 {
		return 0, false, fmt.Errorf("%w: order ID is outside the signed 32-bit broker namespace", ErrBrokerIDNamespaceConflict)
	}
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	var fresh bool
	epoch, err := c.claimOrderIDLocked(id, alreadyOwned, expectedEpoch, change, &fresh)
	if err != nil {
		return 0, false, err
	}
	c.reservedOrderIDs[id] = struct{}{}
	return epoch, fresh, nil
}

func (c *Connection) reserveRequestID(allowed func(int) bool) (int, error) {
	id, _, err := c.reserveRequestIDWithEpoch(allowed)
	return id, err
}

func (c *Connection) reserveRequestIDWithEpoch(allowed func(int) bool) (int, uint64, error) {
	const maxRequestIDReservations = 1024
	for range maxRequestIDReservations {
		candidate, epoch, err := c.reserveNextRequestID()
		if err != nil {
			return 0, epoch, err
		}
		if allowed != nil && !allowed(candidate) {
			c.reqIDMu.Lock()
			delete(c.reservedRequestIDs, candidate)
			c.reqIDMu.Unlock()
			continue
		}
		if _, err := c.claimRequestIDForEpoch(candidate, epoch); err != nil {
			return 0, epoch, err
		}
		return candidate, epoch, nil
	}
	return 0, 0, fmt.Errorf("broker request id namespace unavailable")
}
