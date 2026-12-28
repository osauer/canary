// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionexit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"runtime/debug"
)

// EvidenceHash is the fingerprint of a piece of evidence, empty when it cannot
// be written down.
func EvidenceHash(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ReadFailure is the code of an evidence read whose answer cannot be used: a
// currency's rate, an option's model or a stock's quote.
func ReadFailure(currency, secType string) string {
	switch {
	case currency != "":
		return "currency_data_unavailable"
	case secType == "OPT":
		return "exact_model_unavailable"
	default:
		return "portfolio_price_unavailable"
	}
}

// RecoverRead, deferred by one evidence read, turns a panic in it into that
// read's failure. The reads run beside each other on goroutines of their own,
// where no request handler catches a panic and one would end the daemon. warnf
// hears the panic with its stack.
func RecoverRead(failure *string, unusable string, warnf func(string, ...any)) {
	if rec := recover(); rec != nil {
		*failure = unusable
		warnf("panic in option exit evidence read (%s): %v\n%s", unusable, rec, debug.Stack())
	}
}
