// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/edgebars"
	"github.com/osauer/canary/v5/internal/daemon/flexfetch"
	"github.com/osauer/canary/v5/internal/daemon/flexstore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
)

const reportingValidationPollAttempts = 12

// serveReportingStatus and serveReportingValidate answer the RPC. A caller
// that did not ask for optional_sections gets the result without it, because
// readers built before the key existed refuse a result that carries it.
func (s *Server) serveReportingStatus(ctx context.Context, req *rpc.Request) (*rpc.ReportingStatusResult, error) {
	var params rpc.ReportingStatusParams
	if err := decodeFor(api.ReportingStatus, req.Params, &params); err != nil {
		return nil, err
	}
	result, err := s.handleReportingStatus(ctx)
	if result != nil && !params.OptionalSections {
		result.OptionalSections = nil
	}
	return result, err
}

func (s *Server) serveReportingValidate(ctx context.Context, req *rpc.Request) (*rpc.ReportingValidationResult, error) {
	result, err := s.handleReportingValidate(ctx, req)
	if result != nil {
		var params rpc.ReportingValidateParams
		if decodeFor(api.ReportingValidate, req.Params, &params) != nil || !params.OptionalSections {
			result.OptionalSections = nil
		}
	}
	return result, err
}

func (s *Server) handleReportingStatus(ctx context.Context) (*rpc.ReportingStatusResult, error) {
	now := time.Now()
	if s != nil && s.now != nil {
		now = s.now()
	}
	result := &rpc.ReportingStatusResult{
		SchemaVersion:   rpc.ReportingSchemaVersion,
		State:           rpc.ReportingStateConfigured,
		ManifestVersion: flexstmt.ManifestVersion,
	}
	if s != nil && s.cfg != nil {
		result.Local.Enabled = s.cfg.Flex.Enabled
		result.Local.QueryConfigured = strings.TrimSpace(s.cfg.Flex.QueryID) != ""
		result.Local.TokenFilePresent, result.Local.TokenFilePrivate = reportingTokenFileStatus(s.cfg.Flex.TokenPath)
	}

	fetch := s.flexFetchStatusAt(now)
	result.Broker = rpc.ReportingBrokerStatus{
		State: fetch.State, Reason: fetch.Reason, Reachability: reportingBrokerReachability(fetch),
		BrokerCode: fetch.BrokerCode, LastSuccess: fetch.LastSuccess, LastAttempt: fetch.LastAttempt,
		NextAttempt: fetch.NextAttempt, RetryAutomatic: fetch.RetryAutomatic, Busy: fetch.Busy,
	}

	var (
		allStatements []flexstmt.Statement
		loadErr       error
	)
	if s == nil || s.coreStore == nil {
		loadErr = fmt.Errorf("reporting projection authority unavailable")
	} else {
		allStatements, loadErr = s.loadReportingStatements(ctx)
	}
	currentStatements := latestReportingStatements(allStatements)
	manifest := flexstmt.CanonicalQueryManifest()
	evidence := flexstmt.QueryRequirementEvidence(currentStatements)
	result.Requirements = make([]rpc.ReportingSectionRequirement, 0, len(manifest))
	for i, required := range manifest {
		observed := evidence[i]
		result.Requirements = append(result.Requirements, rpc.ReportingSectionRequirement{
			Key: required.Key, Label: required.Label, Status: observed.Status,
			LevelOfDetail: required.LevelOfDetail,
			Fields:        append([]string(nil), required.RequiredFields...),
			MissingFields: append([]string(nil), observed.MissingFields...),
		})
		// An explicitly present empty section is valid zero activity. Its row
		// fields remain subject to validation when records actually arrive.
		if observed.Status == flexstmt.QueryRequirementAbsent {
			result.UnprovedSections = append(result.UnprovedSections, required.Key)
		}
	}
	result.MissingRequirements = flexstmt.MissingQueryRequirements(currentStatements)
	result.OptionalSections = reportingOptionalSections(currentStatements)
	result.Evidence.SchemaFingerprint = flexstmt.QuerySchemaFingerprint(currentStatements)
	for _, statement := range allStatements {
		if statement.ToDate.After(result.Evidence.CoverageTo) {
			result.Evidence.CoverageTo = statement.ToDate.UTC()
		}
	}
	switch {
	case loadErr != nil:
		result.Evidence.State = rpc.ReportingEvidenceDegraded
	case len(allStatements) == 0:
		result.Evidence.State = rpc.ReportingEvidenceNotReceived
	default:
		result.Evidence.State = rpc.ReportingEvidenceObserved
	}

	setReportingOverallStatus(result, loadErr != nil)
	if err := rpc.ValidateReportingStatusResult(*result); err != nil {
		return nil, err
	}
	return result, nil
}

func (s *Server) loadReportingStatements(ctx context.Context) ([]flexstmt.Statement, error) {
	if s == nil || s.coreStore == nil {
		return nil, fmt.Errorf("reporting projection authority unavailable")
	}
	records, err := s.coreStore.LoadStatementRecords(ctx, s.activeStatementProjectionScope(), []string{corestore.StatementRecordMetadata}, flexstore.MaxRows)
	if err != nil {
		return nil, err
	}
	if len(records) == flexstore.MaxRows {
		return nil, fmt.Errorf("reporting metadata projection exceeds supported size")
	}
	return reportingStatementsFromMetadata(records)
}

// latestReportingStatements selects the normal daily-window report for the
// latest covered date when one exists, then the newest generation of that
// shape. Longer Edge backfill chunks still prove historical coverage, but
// their wider activity sample must not masquerade as another saved-query edit.
func latestReportingStatements(statements []flexstmt.Statement) []flexstmt.Statement {
	var latestTo time.Time
	for _, statement := range statements {
		if statement.ToDate.After(latestTo) {
			latestTo = statement.ToDate
		}
	}
	preferDaily := false
	for _, statement := range statements {
		if statement.ToDate.Equal(latestTo) && reportingStatementWindowDays(statement) <= edgebars.DailyLookbackDays {
			preferDaily = true
			break
		}
	}
	var latestGeneration time.Time
	for _, statement := range statements {
		if !statement.ToDate.Equal(latestTo) || preferDaily && reportingStatementWindowDays(statement) > edgebars.DailyLookbackDays {
			continue
		}
		if statement.WhenGenerated.After(latestGeneration) {
			latestGeneration = statement.WhenGenerated
		}
	}
	latest := make([]flexstmt.Statement, 0, len(statements))
	for _, statement := range statements {
		if statement.ToDate.Equal(latestTo) && statement.WhenGenerated.Equal(latestGeneration) &&
			(!preferDaily || reportingStatementWindowDays(statement) <= edgebars.DailyLookbackDays) {
			latest = append(latest, statement)
		}
	}
	return latest
}

func reportingStatementWindowDays(statement flexstmt.Statement) int {
	if statement.FromDate.IsZero() || statement.ToDate.IsZero() || statement.FromDate.After(statement.ToDate) {
		return int(^uint(0) >> 1)
	}
	return int(statement.ToDate.Sub(statement.FromDate).Hours()/24) + 1
}

func (s *Server) latestReportingSchemaFingerprint(ctx context.Context) (string, error) {
	fingerprint, _, err := s.latestReportingSchemaEvidence(ctx)
	return fingerprint, err
}

func (s *Server) latestReportingSchemaEvidence(ctx context.Context) (string, time.Time, error) {
	statements, err := s.loadReportingStatements(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	latest := latestReportingStatements(statements)
	var generatedAt time.Time
	for _, statement := range latest {
		if statement.WhenGenerated.After(generatedAt) {
			generatedAt = statement.WhenGenerated
		}
	}
	return flexstmt.QuerySchemaFingerprint(latest), generatedAt, nil
}

func reportingStatementsFromMetadata(records []corestore.StatementRecord) ([]flexstmt.Statement, error) {
	statements := make([]flexstmt.Statement, 0, len(records))
	for _, record := range records {
		if record.Kind != corestore.StatementRecordMetadata {
			return nil, fmt.Errorf("reporting projection returned an unexpected record kind")
		}
		// Reporting health consumes schema coverage, not position or financing
		// arrays. Those retain their full typed decoding in their own readers.
		var item struct {
			Version          int                        `json:"version"`
			QueryFingerprint string                     `json:"query_fingerprint,omitempty"`
			FromDate         time.Time                  `json:"from_date"`
			ToDate           time.Time                  `json:"to_date"`
			ManifestVersion  string                     `json:"manifest_version"`
			Coverage         []flexstmt.SectionCoverage `json:"coverage"`
			OptionalCoverage []flexstmt.SectionCoverage `json:"optional_coverage,omitempty"`
		}
		if err := json.Unmarshal(record.RawJSON, &item); err != nil || item.Version != flexstore.ProjectionVersion ||
			item.FromDate.IsZero() || item.ToDate.IsZero() || item.FromDate.After(item.ToDate) ||
			item.QueryFingerprint != "" && !flexstore.ValidQueryFingerprint(item.QueryFingerprint) {
			return nil, fmt.Errorf("decode reporting statement metadata projection")
		}
		statements = append(statements, flexstmt.Statement{
			AccountID: record.AccountKey, FromDate: item.FromDate.UTC(), ToDate: item.ToDate.UTC(),
			WhenGenerated: record.GeneratedAt.UTC(), ManifestVersion: item.ManifestVersion,
			Coverage:         append([]flexstmt.SectionCoverage(nil), item.Coverage...),
			OptionalCoverage: append([]flexstmt.SectionCoverage(nil), item.OptionalCoverage...),
		})
	}
	return statements, nil
}

func (s *Server) handleReportingValidate(ctx context.Context, req *rpc.Request) (*rpc.ReportingValidationResult, error) {
	var params rpc.ReportingValidateParams
	if err := decodeFor(api.ReportingValidate, req.Params, &params); err != nil {
		return nil, err
	}
	queryID := strings.TrimSpace(params.QueryID)
	tokenPath := stateio.ExpandUserPath(strings.TrimSpace(params.TokenPath))
	if !flexstmt.ValidQueryID(queryID) || !filepath.IsAbs(tokenPath) {
		return nil, &rpc.Error{Code: rpc.CodeBadRequest, Message: "candidate reporting credentials are invalid"}
	}
	info, err := os.Lstat(tokenPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 {
		return nil, &rpc.Error{Code: rpc.CodeBadRequest, Message: "candidate reporting token file must be a private 0600 regular file"}
	}

	now := time.Now()
	if s != nil && s.now != nil {
		now = s.now()
	}
	to := flexfetch.LatestCompletedDate(now)
	from := to.AddDate(0, 0, -(edgebars.DailyLookbackDays - 1))
	result := newReportingValidationResult()

	query := flexfetch.Query{From: from, To: to, PollAttempts: reportingValidationPollAttempts, QueryID: queryID, TokenPath: tokenPath, Broker: s.testSeams.flexRawDateRangeLockedFn}
	err = s.flex.lane.Report(ctx, query, func(raw []byte) error {
		defer clear(raw)
		s.judgeReportingCandidate(result, raw)
		return nil
	})
	if err != nil {
		reason, _ := flexfetch.FailureStatus(err)
		result.Outcome = rpc.ReportingValidationActionRequired
		result.Reason = reason
		result.BrokerCode = flexfetch.FailureBrokerCode(err)
		result.Action = reportingValidationFailureAction(reason, result.BrokerCode, now)
	}
	return result, nil
}

// judgeReportingCandidate writes on result whether the candidate's report is
// one Canary can use for the selected account.
func (s *Server) judgeReportingCandidate(result *rpc.ReportingValidationResult, raw []byte) {
	statements, err := flexstmt.Parse(raw)
	if err != nil {
		result.Outcome = rpc.ReportingValidationActionRequired
		result.Reason = rpc.ReconReportReasonReportInvalid
		result.Action = flexstmt.DiagnoseInvalidCandidateReport(raw, err)
		return
	}
	if reason := validateReportingCandidateAccountScope(statements, s.currentBrokerStateScope()); reason != "" {
		result.Outcome = rpc.ReportingValidationActionRequired
		result.Reason = reason
		if reason == rpc.ReportingReasonAccountScopeMismatch {
			result.Action = "Keep the active query and select the exact IBKR account Canary uses in IB Gateway or TWS (do not mix a paper DU* account with a live session)."
		} else {
			result.Action = "Keep the active query and select exactly one concrete account (using its real Account ID, not an alias or consolidated report) in the candidate query."
		}
		return
	}
	populateReportingValidationEvidence(result, statements)
}

func newReportingValidationResult() *rpc.ReportingValidationResult {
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

func populateReportingValidationEvidence(result *rpc.ReportingValidationResult, statements []flexstmt.Statement) {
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
	result.OptionalSections = reportingOptionalSections(statements)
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

func validateReportingCandidateAccountScope(statements []flexstmt.Statement, scope stateio.BrokerScope) string {
	accounts := make(map[string]struct{})
	for _, statement := range statements {
		account := strings.ToUpper(strings.TrimSpace(statement.AccountID))
		if !stateio.BrokerScopeAccountConcrete(account) {
			return rpc.ReportingReasonAccountScopeInvalid
		}
		accounts[account] = struct{}{}
	}
	if len(accounts) != 1 {
		return rpc.ReportingReasonAccountScopeInvalid
	}
	if stateio.BrokerScopeAccountConcrete(scope.Account) {
		for account := range accounts {
			if !strings.EqualFold(account, strings.TrimSpace(scope.Account)) {
				return rpc.ReportingReasonAccountScopeMismatch
			}
		}
		return ""
	}
	if scope.Mode == rpc.AccountModePaper || scope.Mode == rpc.AccountModeLive {
		for account := range accounts {
			if accountModeForStatus(0, account) != scope.Mode {
				return rpc.ReportingReasonAccountScopeMismatch
			}
		}
	}
	return ""
}

func reportingOptionalSections(statements []flexstmt.Statement) []rpc.ReportingOptionalSection {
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

func reportingValidationFailureAction(reason, brokerCode string, now time.Time) string {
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

func reportingTokenFileStatus(path string) (present, private bool) {
	path = strings.TrimSpace(path)
	if path == "" {
		path = "~/.config/ibkr/flex-token"
	}
	info, err := os.Lstat(stateio.ExpandUserPath(path))
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return false, false
	}
	return true, info.Mode().Perm() == 0o600
}

func reportingBrokerReachability(status rpc.ReconFetchStatus) string {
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

func setReportingOverallStatus(result *rpc.ReportingStatusResult, evidenceLoadFailed bool) {
	hasAbsent := reportingHasRequirementStatus(result.Requirements, flexstmt.QueryRequirementAbsent)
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

func reportingHasRequirementStatus(requirements []rpc.ReportingSectionRequirement, status string) bool {
	for _, requirement := range requirements {
		if requirement.Status == status {
			return true
		}
	}
	return false
}
