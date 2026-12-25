// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package reportsetup

import (
	"time"

	"github.com/osauer/canary/v5/internal/daemon/flexfetch"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

// NewValidation is the result of a candidate that has sent no report yet.
func NewValidation() *rpc.ReportingValidationResult {
	result := &rpc.ReportingValidationResult{
		SchemaVersion: rpc.ReportingSchemaVersion, ManifestVersion: flexstmt.ManifestVersion,
		Outcome: rpc.ReportingValidationActionRequired,
	}
	manifest := flexstmt.CanonicalQueryManifest()
	result.Requirements = make([]rpc.ReportingSectionRequirement, 0, len(manifest))
	for _, section := range manifest {
		result.Requirements = append(result.Requirements, rpc.ReportingSectionRequirement{
			Key: section.Key, Label: section.Label, Status: flexstmt.QueryRequirementNotReceived,
			LevelOfDetail: section.LevelOfDetail, Fields: append([]string(nil), section.RequiredFields...),
		})
	}
	return result
}

// JudgeEvidence writes on result which required sections the candidate's
// report proved and whether it can replace the query in use.
func JudgeEvidence(result *rpc.ReportingValidationResult, statements []flexstmt.Statement) {
	manifest := flexstmt.CanonicalQueryManifest()
	evidence := flexstmt.QueryRequirementEvidence(statements)
	result.Requirements = result.Requirements[:0]
	hasAbsent := false
	for i, section := range manifest {
		observed := evidence[i]
		result.Requirements = append(result.Requirements, rpc.ReportingSectionRequirement{
			Key: section.Key, Label: section.Label, Status: observed.Status,
			LevelOfDetail: section.LevelOfDetail, Fields: append([]string(nil), section.RequiredFields...),
			MissingFields: append([]string(nil), observed.MissingFields...),
		})
		switch observed.Status {
		case flexstmt.QueryRequirementMissing:
			for _, field := range observed.MissingFields {
				result.MissingRequirements = append(result.MissingRequirements, section.Key+"."+field)
			}
		case flexstmt.QueryRequirementAbsent:
			hasAbsent = true
			result.UnprovedSections = append(result.UnprovedSections, section.Key)
		}
	}
	result.SchemaFingerprint = flexstmt.QuerySchemaFingerprint(statements)
	result.OptionalSections = OptionalSections(statements)
	switch {
	case len(result.MissingRequirements) > 0:
		result.Outcome = rpc.ReportingValidationActionRequired
		result.Reason = rpc.ReportingReasonFlexQueryIncomplete
		result.Action = "Keep the active query. In the saved candidate query, open each missing section, keep the named detail level, choose Select All, save, and validate again."
	case hasAbsent:
		result.Outcome = rpc.ReportingValidationUnproved
		result.Reason = rpc.ReportingReasonAbsentSectionsUnproved
		result.ReadyForRotation = true
		result.Action = "Some required sections were not returned. Open each absent section in the saved query, choose its named detail level and Select All, save, then validate again. If there was truly no matching activity, IBKR may omit an enabled empty section."
	default:
		result.Outcome = rpc.ReportingValidationReady
		result.ReadyForRotation = true
	}
}

// FailureAction says what to do about a candidate IBKR answered with a failure.
func FailureAction(reason, brokerCode string, now time.Time) string {
	if brokerCode == "1003" {
		return "IBKR reports that no statement is available for the latest completed reporting date; retry after the next statement publication, or review the query/account selection if it persists."
	}
	if brokerCode == "1025" && flexfetch.SaturdayMaintenance(now) {
		return "IBKR's Flex Web Service is in its scheduled Saturday maintenance window (code 1025). Keep the active query and run canary setup reporting again after maintenance."
	}
	if brokerCode == "1025" {
		return "IBKR has paused Flex requests after too many failed attempts (code 1025). Your token and Query ID may be fine: wait a few hours without retrying, then test once more. IBKR does not say how long the pause lasts, and further attempts can prolong it."
	}
	switch reason {
	case rpc.ReconReportReasonServiceInactive:
		return "Flex Web Service is turned off in IBKR Client Portal (code 1011). Open Flex Queries -> Flex Web Service Configuration, enable Flex Web Service Status, set expiry to 1 Year, generate a token, and validate again."
	case rpc.ReconReportReasonTokenInvalid:
		return "IBKR rejected the Flex token (code 1015). Copy the Current Token from Flex Web Service Configuration (not the Query ID) and paste it cleanly without extra spaces."
	case rpc.ReconReportReasonTokenExpired:
		return "The Flex token has expired (code 1012). Open Flex Web Service Configuration in IBKR Client Portal, set expiry to 1 Year, generate a new token, and validate again."
	case rpc.ReconReportReasonIPRestricted:
		return "The Flex token's IP restriction blocked this machine (code 1013). Update or clear Valid IP Addresses in Flex Web Service Configuration, save, and validate again."
	case rpc.ReconReportReasonQueryInvalid:
		return "IBKR rejected the Query ID. Click the info (i) icon next to your saved Activity Flex Query in Client Portal and copy its numeric Query ID under the same account."
	case rpc.ReconReportReasonReportNotReady, rpc.ReconReportReasonServiceBusy,
		rpc.ReconReportReasonRateLimited, rpc.ReconReportReasonNetworkUnavailable:
		return "Keep the active query and retry candidate validation after the broker service recovers."
	default:
		return "Keep the active query; IBKR did not return a candidate report Canary could validate."
	}
}
