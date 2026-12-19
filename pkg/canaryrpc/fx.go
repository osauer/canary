// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canaryrpc

import "time"

// FXResult contains completed reporting-day valuation attribution, never
// intraday P&L, realised currency lots or asset performance. Nil money means
// missing evidence; zero money is a reconciled observation.
type FXResult struct {
	SchemaVersion string     `json:"schema_version"`
	AsOf          time.Time  `json:"as_of"`
	BaseCurrency  string     `json:"base_currency,omitempty"`
	Through       string     `json:"through,omitempty"`
	State         string     `json:"state"`
	Reason        string     `json:"reason,omitempty"`
	Method        string     `json:"method"`
	Days          []FXDay    `json:"days"`
	Periods       []FXPeriod `json:"periods"`
	Backfill      FXBackfill `json:"backfill"`
}

// FXPeriod certifies a total only when all expected days reconcile.
type FXPeriod struct {
	Key          string   `json:"key"`
	From         string   `json:"from"`
	Through      string   `json:"through"`
	State        string   `json:"state"`
	Contribution *float64 `json:"contribution,omitempty"`
	ObservedDays int      `json:"observed_days"`
	ExpectedDays int      `json:"expected_days"`
	MissingDays  []string `json:"missing_days"`
}

// FXBackfill reports acquisition progress without broker credentials.
type FXBackfill struct {
	Running           bool   `json:"running"`
	SnapshotDays      int    `json:"snapshot_days"`
	ExpectedSnapshots int    `json:"expected_snapshots"`
	Reason            string `json:"reason,omitempty"`
}

// FXDay carries one reporting-day effect or its evidence failure.
type FXDay struct {
	Day          string   `json:"day"`
	PreviousDay  string   `json:"previous_day,omitempty"`
	Contribution *float64 `json:"contribution,omitempty"`
	Foreign      bool     `json:"foreign_exposure"`
	Reason       string   `json:"reason,omitempty"`
	// Residual checks FX + other movement against NAV less flows. It does
	// not independently certify conversion or external-event classification.
	ReconciliationResidual *float64 `json:"reconciliation_residual,omitempty"`
}
