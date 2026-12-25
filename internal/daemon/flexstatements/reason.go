// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstatements

import "github.com/osauer/canary/v5/internal/rpc"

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
