// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstatements

import (
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// Failure is why a request brought no usable report. Its text is Detail.
type Failure struct {
	Reason     string
	BrokerCode string // exact four ASCII digits from a verified service envelope
	Retryable  bool
	Detail     string // local log only; must already be redacted
}

func (e *Failure) Error() string {
	if e == nil || e.Detail == "" {
		return "Flex report check failed"
	}
	return e.Detail
}

func envelopeFailure(code string) error {
	brokerCode := normalizeBrokerCode(code)
	failure := func(reason string, retryable bool, detail string) error {
		return &Failure{Reason: reason, BrokerCode: brokerCode, Retryable: retryable, Detail: detail}
	}
	switch brokerCode {
	case "1001", "1003", "1004", "1005", "1006", "1007", "1008":
		return failure(rpc.ReconReportReasonReportNotReady, true, "IBKR has not published the complete report yet")
	case "1009", "1019":
		return failure(rpc.ReconReportReasonServiceBusy, true, "IBKR is still preparing the report")
	case "1018":
		return failure(rpc.ReconReportReasonRateLimited, true, "IBKR Flex request limit was reached")
	case "1010":
		return failure(rpc.ReconReportReasonQueryInvalid, false, "IBKR Flex query type is no longer supported")
	case "1011":
		return failure(rpc.ReconReportReasonServiceInactive, false, "IBKR Flex Web Service is inactive")
	case "1012":
		return failure(rpc.ReconReportReasonTokenExpired, false, "IBKR Flex token has expired")
	case "1013":
		return failure(rpc.ReconReportReasonIPRestricted, false, "IBKR Flex token does not allow this network")
	case "1014", "1016":
		return failure(rpc.ReconReportReasonQueryInvalid, false, "IBKR Flex query is not valid for this account")
	case "1015":
		return failure(rpc.ReconReportReasonTokenInvalid, false, "IBKR Flex token is invalid")
	case "1017":
		return failure(rpc.ReconReportReasonResponseInvalid, true, "IBKR rejected the Flex reference code")
	case "1020":
		return failure(rpc.ReconReportReasonResponseInvalid, true, "IBKR could not validate the Flex request")
	case "1021":
		return failure(rpc.ReconReportReasonReportNotReady, true, "IBKR could not retrieve the Flex report yet")
	case CodeTooManyFailures:
		return failure(rpc.ReconReportReasonResponseInvalid, true, "IBKR refused the Flex request after too many failed attempts")
	default:
		return failure(rpc.ReconReportReasonResponseInvalid, true, "IBKR returned an unrecognized Flex status")
	}
}

// CodeTooManyFailures is IBKR's "Too many failed attempts": a temporary
// lockout that a new token does not lift. The service also answers it during
// its Saturday maintenance (saturdayMaintenance).
const CodeTooManyFailures = "1025"

// LockoutWait is the wait after IBKR answers 1025, too many failed
// attempts: asking again soon can only add to the count.
const LockoutWait = 6 * time.Hour

func normalizeBrokerCode(code string) string {
	code = strings.TrimSpace(code)
	if len(code) != 4 {
		return ""
	}
	for i := range len(code) {
		if code[i] < '0' || code[i] > '9' {
			return ""
		}
	}
	return code
}

// FailureStatus is the reason served for err and whether a retry can help.
func FailureStatus(err error) (string, bool) {
	if failure, ok := err.(*Failure); ok && failure != nil {
		return failure.Reason, failure.Retryable
	}
	return rpc.ReconReportReasonResponseInvalid, true
}

// FailureBrokerCode is IBKR's code behind err, empty when it gave none.
func FailureBrokerCode(err error) string {
	if failure, ok := err.(*Failure); ok && failure != nil {
		return normalizeBrokerCode(failure.BrokerCode)
	}
	return ""
}

// ReasonMessage says a served reason in words.
func ReasonMessage(reason string) string {
	switch reason {
	case rpc.ReconReportReasonReportNotReady, rpc.ReconReportReasonCoveragePending:
		return "IBKR has not published the complete daily report yet"
	case rpc.ReconReportReasonServiceBusy, rpc.ReconReportReasonRateLimited:
		return "IBKR is temporarily busy"
	case rpc.ReconReportReasonNetworkUnavailable:
		return "IBKR Flex service could not be reached"
	case rpc.ReconReportReasonFlexDisabled:
		return "daily Flex report checks are disabled"
	case rpc.ReconReportReasonQueryMissing, rpc.ReconReportReasonQueryInvalid:
		return "the Flex report query needs attention"
	case rpc.ReconReportReasonTokenMissing, rpc.ReconReportReasonTokenInvalid, rpc.ReconReportReasonTokenExpired:
		return "the Flex token needs attention"
	case rpc.ReconReportReasonIPRestricted:
		return "the Flex token does not allow this network"
	case rpc.ReconReportReasonServiceInactive:
		return "IBKR Flex Web Service is inactive"
	case rpc.ReconReportReasonReportInvalid, rpc.ReconReportReasonResponseInvalid:
		return "the IBKR report response could not be verified"
	case rpc.ReconReportReasonStorageFailed, rpc.ReconReportReasonProjectionFailed, rpc.ReconReportReasonAuthorityUnavailable:
		return "the report could not be processed locally"
	default:
		return ""
	}
}
