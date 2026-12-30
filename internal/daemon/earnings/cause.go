// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import (
	"context"
	"errors"
	"fmt"
	"net"
)

// Fixed words for why a provider request failed. The shared source-failure
// code groups several of these.
const (
	causeStreamReset = "stream_reset_by_peer"
	causeTimeout     = "timeout"
	causeOther       = "other"
)

// failureCause says why a provider request failed, for the outcome log line:
// the failure kind of a WSH request, with the broker's numeric code when one
// arrived, or a fixed word. It never repeats the error's own text, which can
// carry broker prose or the request URL.
func failureCause(err error) string {
	if wshErr, ok := errors.AsType[*wshRequestError](err); ok {
		if wshErr.brokerCode != 0 {
			return fmt.Sprintf("%s broker_code=%d", wshErr.kind, wshErr.brokerCode)
		}
		return string(wshErr.kind)
	}
	return transportCause(err)
}

// transportCause names how a request ended without an answer.
func transportCause(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return causeTimeout
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return causeTimeout
	}
	if reset, ok := errors.AsType[http2StreamError](err); ok && reset.Cause != nil && reset.Cause.Error() == "received from peer" {
		return causeStreamReset
	}
	return causeOther
}

// http2StreamError receives net/http's unexported HTTP/2 stream error, which
// converts itself in errors.As to any struct with these fields. net/http uses
// it for its own protocol complaints too; only the cause tells a reset the
// peer sent.
type http2StreamError struct {
	StreamID uint32
	Code     uint32
	Cause    error
}

func (e http2StreamError) Error() string { return "http2 stream error" }
