// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package datahealth

import (
	"context"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Statement health uses the reporting handler's full read budget. A short
// inventory timeout must not turn a valid full-year projection into a storage
// warning; actual failed reads still publish the handler's unavailable verdict.
func ReportingRow(read func(context.Context) (*rpc.ReportingStatusResult, error), now time.Time) *rpc.DataSourceHealth {
	timing, _ := rpc.LookupMethodTiming(rpc.MethodReportingStatus)
	ctx, cancel := context.WithTimeout(context.Background(), timing.DaemonTimeout)
	defer cancel()
	report, err := read(ctx)
	if err != nil || report == nil {
		return nil
	}
	row := rpc.UnknownDataSource("reporting", "Broker statements", "IBKR Flex", "reporting", "Reconciliation", "Performance review")
	row.CheckedAt, row.ReceivedAt, row.SourceAt = report.Broker.LastAttempt, report.Broker.LastSuccess, report.Evidence.CoverageTo
	row.SourceTimeKind, row.NextAttempt, row.Action, row.Detail = "coverage_end", report.Broker.NextAttempt, report.Action, report.Reason
	switch report.State {
	case rpc.ReportingStateCurrent:
		row.State, row.Receiving = "current", "Current"
	case rpc.ReportingStateUnavailable, rpc.ReportingStateActionRequired:
		row.State, row.Receiving = "unavailable", reportingActionReceivingLabel(report.Reason)
	default:
		row.State, row.Receiving = "limited", "Coverage incomplete"
	}
	if row.State == "limited" && statementWaitIsScheduled(report, now) {
		row.State, row.Receiving = "not_due", "As scheduled"
	}
	if row.State == "limited" && report.Reason == rpc.ReportingReasonBrokerMaintenance {
		row.Receiving = "IBKR scheduled maintenance"
		// Maintenance explains the statement it delays, not a gap that was
		// already there: an older missing statement stays a concern.
		if statementMaintenanceCoversGap(report.Evidence.CoverageTo, now) {
			row.Cause = rpc.DataHealthCauseUpstreamMaintenance
		}
	}
	if row.State != "current" && row.State != "not_due" {
		row.ProblemIDs = []string{row.ID}
	}
	return &row
}

func reportingActionReceivingLabel(reason string) string {
	switch reason {
	case rpc.ReconReportReasonFlexDisabled:
		return "Not set up · run canary setup reporting"
	case rpc.ReconReportReasonQueryMissing, rpc.ReconReportReasonTokenMissing:
		return "Setup incomplete · run canary setup reporting"
	case rpc.ReconReportReasonTokenExpired:
		return "Token expired · run canary setup reporting"
	default:
		return "Action required"
	}
}

// statementWaitIsScheduled reports the wait before Canary's own first Flex
// check of the day when nothing is overdue. After New York midnight a new
// statement is due that no check has had a turn at, so coverage through the
// session before it is on schedule. The broker check reports the same wait
// from local midnight, hours earlier; then the newest due statement is the
// one yesterday morning's check already tried for, and it must be in. An
// older gap is never on schedule.
func statementWaitIsScheduled(report *rpc.ReportingStatusResult, now time.Time) bool {
	if report.Broker.State != rpc.ReconReportStateWaiting || report.Broker.Reason != rpc.ReconReportReasonBeforeDailyWindow ||
		report.Reason != rpc.ReconReportReasonBeforeDailyWindow {
		return false
	}
	return statementCoverageOnSchedule(report.Evidence.CoverageTo, now)
}

// statementMaintenanceCoversGap reports whether the only statement missing
// is the one the maintenance window delays: coverage reaches the session
// before the newest due statement.
func statementMaintenanceCoversGap(coverage, now time.Time) bool {
	if coverage.IsZero() {
		return false
	}
	target := flexstatements.LatestCompletedDate(now)
	previous := flexstatements.LatestCompletedDate(time.Date(target.Year(), target.Month(), target.Day(), 12, 0, 0, 0, flexstatements.ReportingLocation()))
	return !coverage.Before(previous)
}

// statementCoverageOnSchedule reports whether coverage reaches every
// statement a daily check has already had its turn at.
func statementCoverageOnSchedule(coverage, now time.Time) bool {
	if coverage.IsZero() {
		return false
	}
	target, first := flexstatements.DailyWindow(now)
	if first.After(now) {
		first = first.AddDate(0, 0, -1)
	}
	if flexstatements.LatestCompletedDate(first).Equal(target) {
		// The last check ran after target was due and should have it.
		return !coverage.Before(target)
	}
	previous := flexstatements.LatestCompletedDate(time.Date(target.Year(), target.Month(), target.Day(), 12, 0, 0, 0, flexstatements.ReportingLocation()))
	return !coverage.Before(previous)
}
