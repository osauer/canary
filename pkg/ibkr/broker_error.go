// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"fmt"
	"strings"
	"time"
)

// BrokerError is the unified error view for IBKR broker-code rejections across
// historical, contract-details, bond, and WSH requests. Callers can inspect
// any broker-code error with errors.As(err, &be) without switching on every
// per-subsystem error struct.
type BrokerError struct {
	Code       int
	Message    string
	Category   string
	RetryAfter time.Duration
	Err        error
}

// Error returns a concise description of the broker rejection.
func (e *BrokerError) Error() string {
	if e == nil {
		return "ibkr broker error"
	}
	if e.Message != "" {
		if e.Code != 0 {
			return fmt.Sprintf("IBKR %d: %s", e.Code, e.Message)
		}
		return e.Message
	}
	if e.Category != "" && e.Code != 0 {
		return fmt.Sprintf("IBKR %d (%s)", e.Code, e.Category)
	}
	if e.Code != 0 {
		return fmt.Sprintf("IBKR error %d", e.Code)
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "ibkr broker error"
}

// Unwrap returns the underlying sentinel or transport cause, if any.
func (e *BrokerError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Is maps well-known IBKR codes onto exported package sentinels.
func (e *BrokerError) Is(target error) bool {
	if e == nil {
		return false
	}
	switch target {
	case ErrClientIDInUse:
		return e.Code == 326
	case ErrContractNoDefinition:
		return e.Code == 200 || (e.Code == 162 && strings.Contains(strings.ToUpper(e.Message), "UNKNOWN CONTRACT"))
	default:
		return false
	}
}
