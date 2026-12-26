// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/decisioncloses"
	"github.com/osauer/canary/v5/internal/daemon/flexfetch"
	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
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
		State: fetch.State, Reason: fetch.Reason, Reachability: flexstatements.ServiceReachability(fetch),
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
	result.OptionalSections = flexstatements.OptionalSections(currentStatements)
	result.Evidence.SchemaFingerprint = flexstmt.QuerySchemaFingerprint(currentStatements)
	for _, statement := range allStatements {
		if statement.ToDate.After(result.Evidence.CoverageTo) {
			result.Evidence.CoverageTo = statement.ToDate.UTC()
		}
	}
	switch {
	case loadErr != nil:
		result.Evidence.State = rpc.ReportingEvidenceDegraded
	case s != nil && len(s.flex.retainedFlex.SetAside()) > 0:
		// A saved report cannot be read: the evidence may miss what it stated.
		result.Evidence.State = rpc.ReportingEvidenceDegraded
	case len(allStatements) == 0:
		result.Evidence.State = rpc.ReportingEvidenceNotReceived
	default:
		result.Evidence.State = rpc.ReportingEvidenceObserved
	}

	flexstatements.JudgeSetup(result, loadErr != nil)
	if err := rpc.ValidateReportingStatusResult(*result); err != nil {
		return nil, err
	}
	return result, nil
}

func (s *Server) loadReportingStatements(ctx context.Context) ([]flexstmt.Statement, error) {
	if s == nil || s.coreStore == nil {
		return nil, fmt.Errorf("reporting projection authority unavailable")
	}
	records, err := s.coreStore.LoadStatementRecords(ctx, s.activeStatementProjectionScope(), []string{corestore.StatementRecordMetadata}, flexstatements.MaxRows)
	if err != nil {
		return nil, err
	}
	if len(records) == flexstatements.MaxRows {
		return nil, fmt.Errorf("reporting metadata projection exceeds supported size")
	}
	return flexstatements.Headers(records)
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
		if statement.ToDate.Equal(latestTo) && reportingStatementWindowDays(statement) <= decisioncloses.DailyLookbackDays {
			preferDaily = true
			break
		}
	}
	var latestGeneration time.Time
	for _, statement := range statements {
		if !statement.ToDate.Equal(latestTo) || preferDaily && reportingStatementWindowDays(statement) > decisioncloses.DailyLookbackDays {
			continue
		}
		if statement.WhenGenerated.After(latestGeneration) {
			latestGeneration = statement.WhenGenerated
		}
	}
	latest := make([]flexstmt.Statement, 0, len(statements))
	for _, statement := range statements {
		if statement.ToDate.Equal(latestTo) && statement.WhenGenerated.Equal(latestGeneration) &&
			(!preferDaily || reportingStatementWindowDays(statement) <= decisioncloses.DailyLookbackDays) {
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
	to := flexstatements.LatestCompletedDate(now)
	from := to.AddDate(0, 0, -(decisioncloses.DailyLookbackDays - 1))
	result := flexstatements.NewCandidate()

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
		result.Action = flexstatements.CandidateFailureAction(reason, result.BrokerCode, now)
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
	flexstatements.JudgeCandidate(result, statements)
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
			if stateio.AccountMode(0, account) != scope.Mode {
				return rpc.ReportingReasonAccountScopeMismatch
			}
		}
	}
	return ""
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
