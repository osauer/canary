// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstatements

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/flexfetch"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Outcome is a retained report: its file, the range it proves for every
// account in it and when IBKR generated it.
type Outcome struct {
	Path          string
	CoverageFrom  time.Time
	CoverageTo    time.Time
	WhenGenerated time.Time
}

// Retain judges raw against the statements already
// retained for selection, which retained returns, and keeps it. The retained
// set is read once: parsing it from XML twice for every historical report
// cost a minute of CPU and tens of gigabytes of allocation on the live store
// for each day the FX backfill asked for after a restart. The
// daemon passes its content-verified cache (loadCachedRetainedFlexStatements).
func Retain(ctx context.Context, raw []byte, selection Selection, historical bool, retained func(context.Context) ([]flexstmt.Statement, []string, error)) (Outcome, error) {
	statements, err := flexstmt.ParseContext(ctx, raw)
	if err != nil {
		return Outcome{}, &flexfetch.Failure{Reason: rpc.ReconReportReasonReportInvalid, Retryable: true, Detail: "Flex report did not match the expected format"}
	}
	var coverageFrom, coverageTo, generated time.Time
	for _, statement := range statements {
		// Use the intersection across returned account statements. It is the
		// range the response proves for every included account, rather than a
		// min/max envelope that could hide a gap.
		if coverageFrom.IsZero() || statement.FromDate.After(coverageFrom) {
			coverageFrom = statement.FromDate
		}
		if coverageTo.IsZero() || statement.ToDate.Before(coverageTo) {
			coverageTo = statement.ToDate
		}
		if statement.WhenGenerated.After(generated) {
			generated = statement.WhenGenerated
		}
	}
	if coverageFrom.IsZero() || coverageTo.IsZero() || coverageFrom.After(coverageTo) || generated.IsZero() {
		return Outcome{}, &flexfetch.Failure{Reason: rpc.ReconReportReasonReportInvalid, Retryable: true, Detail: "Flex report did not carry a coverage date"}
	}
	// A report Canary already holds is accepted before any generation check:
	// IBKR re-serves the report it generated last when asked again soon
	// after, and that copy is not stale evidence (otherwise a manual refresh
	// is refused as older than reports of other ranges fetched since, and
	// reports the statement as not yet published).
	dir, err := Dir()
	if err != nil {
		return Outcome{}, &flexfetch.Failure{Reason: rpc.ReconReportReasonStorageFailed, Retryable: true, Detail: "Flex report storage is unavailable"}
	}
	if retainedPath, duplicate, err := findReport(dir, raw, selection); err != nil {
		return Outcome{}, &flexfetch.Failure{Reason: rpc.ReconReportReasonStorageFailed, Retryable: true, Detail: "retained Flex reports could not be verified"}
	} else if duplicate {
		return Outcome{Path: retainedPath, CoverageFrom: coverageFrom, CoverageTo: coverageTo, WhenGenerated: generated}, nil
	}
	held, problems, heldErr := retained(ctx)
	_, latestGenerated, evidenceOK := Latest(held, problems, heldErr)
	if historical {
		if heldErr != nil {
			return Outcome{}, &flexfetch.Failure{Reason: rpc.ReconReportReasonStorageFailed, Retryable: true, Detail: "historical daily generations could not be verified"}
		}
		for _, incoming := range statements {
			for _, old := range held {
				if old.AccountID == incoming.AccountID && old.FromDate.Equal(incoming.FromDate) && old.ToDate.Equal(incoming.ToDate) && incoming.WhenGenerated.Before(old.WhenGenerated) {
					return Outcome{}, &flexfetch.Failure{Reason: rpc.ReconReportReasonReportNotReady, Retryable: true, Detail: "IBKR returned an older daily report generation"}
				}
			}
		}
		evidenceOK = false
	}
	if evidenceOK && generated.Before(latestGenerated) {
		return Outcome{}, &flexfetch.Failure{Reason: rpc.ReconReportReasonReportNotReady, Retryable: true, Detail: "IBKR returned an older report generation"}
	}
	digest := sha256.Sum256(raw)
	prefix := "flex-"
	if ValidQueryFingerprint(selection.ActiveQueryFingerprint) {
		prefix += selection.ActiveQueryFingerprint + "-"
	}
	path := filepath.Join(dir, fmt.Sprintf("%s%s-%x.xml", prefix, time.Now().UTC().Format("20060102-150405.000000000"), digest[:6]))
	if err := stateio.WritePrivateStateAtomic(path, raw); err != nil {
		return Outcome{}, &flexfetch.Failure{Reason: rpc.ReconReportReasonStorageFailed, Retryable: true, Detail: "Flex report could not be retained"}
	}
	return Outcome{Path: path, CoverageFrom: coverageFrom, CoverageTo: coverageTo, WhenGenerated: generated}, nil
}
