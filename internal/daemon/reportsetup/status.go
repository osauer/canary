// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package reportsetup

import (
	"github.com/osauer/canary/v5/internal/daemon/flexfetch"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

// OptionalSections lists the sections Canary can use but does not require,
// nil without statements.
func OptionalSections(statements []flexstmt.Statement) []rpc.ReportingOptionalSection {
	evidence := flexstmt.OptionalSectionEvidence(statements)
	if len(evidence) == 0 {
		return nil
	}
	manifest := flexstmt.OptionalQueryManifest()
	out := make([]rpc.ReportingOptionalSection, 0, len(manifest))
	for i, section := range manifest {
		out = append(out, rpc.ReportingOptionalSection{
			Key: section.Key, Label: section.Label, Purpose: section.Purpose, Status: evidence[i].Status,
		})
	}
	return out
}

// Reachability says whether IBKR's Flex service has answered.
func Reachability(status rpc.ReconFetchStatus) string {
	if status.Reason == rpc.ReconReportReasonNetworkUnavailable {
		return rpc.ReportingReachabilityUnreachable
	}
	if status.BrokerCode != "" || !status.LastSuccess.IsZero() {
		return rpc.ReportingReachabilityReachable
	}
	switch status.Reason {
	case rpc.ReconReportReasonReportNotReady, rpc.ReconReportReasonServiceBusy,
		rpc.ReconReportReasonRateLimited, rpc.ReconReportReasonTokenInvalid,
		rpc.ReconReportReasonTokenExpired, rpc.ReconReportReasonQueryInvalid,
		rpc.ReconReportReasonIPRestricted, rpc.ReconReportReasonServiceInactive,
		rpc.ReconReportReasonResponseInvalid:
		return rpc.ReportingReachabilityReachable
	default:
		return rpc.ReportingReachabilityUnknown
	}
}

// SetOverall writes the state, reason and next step the gathered evidence
// calls for on result.
func SetOverall(result *rpc.ReportingStatusResult, evidenceLoadFailed bool) {
	hasAbsent := hasRequirementStatus(result.Requirements, flexstmt.QueryRequirementAbsent)
	switch {
	case !result.Local.Enabled:
		result.State, result.Reason = rpc.ReportingStateActionRequired, rpc.ReconReportReasonFlexDisabled
		result.Action = "Run canary setup reporting to validate and activate your IBKR Activity Flex Query and token."
		return
	case !result.Local.QueryConfigured:
		result.State, result.Reason = rpc.ReportingStateActionRequired, rpc.ReconReportReasonQueryMissing
		result.Action = "Create the canonical Activity Flex Query and configure its Query ID."
		return
	case !result.Local.TokenFilePresent:
		result.State, result.Reason = rpc.ReportingStateActionRequired, rpc.ReconReportReasonTokenMissing
		result.Action = "Generate a Flex Web Service token and store it in the configured private token file."
		return
	case !result.Local.TokenFilePrivate:
		result.State, result.Reason = rpc.ReportingStateActionRequired, rpc.ReportingReasonTokenPermissions
		result.Action = "Change the Flex token file permissions to 0600."
		return
	case evidenceLoadFailed:
		result.State, result.Reason = rpc.ReportingStateUnavailable, rpc.ReconReportReasonAuthorityUnavailable
		result.Action = "Canary could not inspect retained broker evidence; check local reporting storage."
		return
	case result.Broker.BrokerCode == "1025" && flexfetch.SaturdayMaintenance(result.Broker.LastAttempt):
		result.State, result.Reason = rpc.ReportingStateBackfilling, rpc.ReportingReasonBrokerMaintenance
		result.Action = "IBKR's Flex service is in its Saturday maintenance; Canary retries automatically."
		return
	case result.Broker.BrokerCode == "1025":
		result.State, result.Reason = rpc.ReportingStateActionRequired, rpc.ReportingReasonBrokerResponseUndocumented
		result.Action = "IBKR has paused Flex requests after too many failed attempts (code 1025). Canary asks again by itself; do not repeat the setup meanwhile."
		return
	case len(result.MissingRequirements) > 0:
		result.State, result.Reason = rpc.ReportingStateActionRequired, rpc.ReportingReasonFlexQueryIncomplete
		result.Action = "Open the saved Activity Flex Query. For each missing section shown above, keep the named detail level and choose Select All fields, then save. Canary validates the next report automatically; run canary setup reporting only to check immediately."
		return
	case result.Evidence.State == rpc.ReportingEvidenceNotReceived:
		result.State, result.Reason = rpc.ReportingStateBackfilling, rpc.ReportingReasonReportNotReceived
		result.Action = "Wait for the first usable report or inspect the broker status below."
		return
	case result.Broker.State == rpc.ReconReportStateActionRequired:
		result.State, result.Reason = rpc.ReportingStateActionRequired, result.Broker.Reason
		result.Action = "Review the Flex Web Service and Activity Flex Query configuration."
		return
	case result.Broker.State == rpc.ReconReportStateUnavailable:
		result.State, result.Reason = rpc.ReportingStateUnavailable, result.Broker.Reason
		result.Action = "Restore reporting authority, then run reporting status again."
		return
	case result.Broker.State != rpc.ReconReportStateCurrent:
		result.State, result.Reason = rpc.ReportingStateBackfilling, result.Broker.Reason
		if hasAbsent {
			result.Action = "Canary will retry automatically, but a retry cannot prove an absent section. If matching activity should exist, edit the saved query, choose the named detail level and Select All, then save."
		} else {
			result.Action = "Canary will retry automatically; use reporting status to follow the next broker check."
		}
		return
	case hasAbsent:
		result.State = rpc.ReportingStateConfigured
		result.Reason = rpc.ReportingReasonAbsentSectionsUnproved
		result.Action = "Open the saved Activity Flex Query. For each absent section shown above, choose the named detail level and Select All fields, then save. Canary validates the next report automatically. If no matching activity exists, IBKR may omit an enabled empty section."
	default:
		result.State = rpc.ReportingStateCurrent
	}
}

func hasRequirementStatus(requirements []rpc.ReportingSectionRequirement, status string) bool {
	for _, requirement := range requirements {
		if requirement.Status == status {
			return true
		}
	}
	return false
}
