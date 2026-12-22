// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package risk

import (
	"math"
	"testing"
)

// The owner reads one error for a broken policy file. With several mistakes
// it is always the first in the order the file is checked, listed here.
func TestConstitutionReportsTheFirstBrokenKey(t *testing.T) {
	type defect struct {
		name  string
		spoil func(*Constitution)
		want  string
	}
	defects := []defect{
		{"kind", func(c *Constitution) { c.Kind = "other" }, `risk policy kind "other" is invalid (want canary.risk_policy)`},
		{"schema", func(c *Constitution) { c.SchemaVersion = 3 }, "risk policy schema_version 3 is unsupported"},
		{"id", func(c *Constitution) { c.PolicyID = " " }, "risk policy policy_id is required"},
		{"version", func(c *Constitution) { c.PolicyVersion = 0 }, "risk policy policy_version must be positive"},
		{"currency", func(c *Constitution) { c.Capital.BaseCurrency = "EURO" }, `capital.base_currency "EURO" must be a 3-letter currency code`},
		{"floor", func(c *Constitution) { c.Capital.ProtectedFloor = new(-1.0) }, "capital.protected_floor must not be negative"},
		{"risk capital", func(c *Constitution) { c.Capital.DeclaredRiskCapital = new(0.0) }, "capital.declared_risk_capital must be positive"},
		{"equity age", func(c *Constitution) { c.Capital.MaxEquityAgeMinutes = new(0) }, "capital.max_equity_age_minutes must be positive"},
		{"unreconciled", func(c *Constitution) { c.Capital.MaxUnreconciledDays = new(0) }, "capital.max_unreconciled_days must be positive"},
		{"warn", func(c *Constitution) { c.Drawdown.WarnConsumedPct = new(math.NaN()) }, "drawdown.warn_consumed_pct must be in (0, 100]"},
		{"block", func(c *Constitution) { c.Drawdown.BlockConsumedPct = new(101.0) }, "drawdown.block_consumed_pct must be in (0, 100]"},
		{"enforcement", func(c *Constitution) { c.Drawdown.BlockEnforcement = "soft" }, `drawdown.block_enforcement "soft" is invalid; the only class is hard`},
		{"release", func(c *Constitution) { c.Drawdown.Release = "soon" }, ""},
		{"override", func(c *Constitution) { c.Override.MaxDurationHours = new(0) }, "override.max_duration_hours must be positive"},
		{"tolerance percent", func(c *Constitution) { c.Recon.AmountTolerancePct = new(101.0) }, "recon.amount_tolerance_pct must be in [0, 100]"},
		{"tolerance minimum", func(c *Constitution) { c.Recon.AmountToleranceMin = new(-1.0) }, "recon.amount_tolerance_min must not be negative"},
		{"date window", func(c *Constitution) { c.Recon.DateWindowBusinessDays = new(0) }, "recon.date_window_business_days must be positive"},
		{"report age", func(c *Constitution) { c.Recon.MaxReportAgeDays = new(0) }, "recon.max_report_age_days must be positive"},
		{"divergence", func(c *Constitution) { c.Recon.MaxEquityDivergencePct = new(0.0) }, "recon.max_equity_divergence_pct must be positive and finite"},
		{"morning", func(c *Constitution) { c.Cadence.Morning.Class = "hard" }, `cadence.morning.class "hard" is invalid; only advisory is accepted in v1`},
		{"weekly", func(c *Constitution) { c.Cadence.Weekly.Class = "hard" }, `cadence.weekly.class "hard" is invalid; only advisory is accepted in v1`},
		{"timezone", func(c *Constitution) { c.Cadence.Nudges.Timezone = new("Local") }, `cadence.nudges.timezone "Local" is invalid: local is process-dependent`},
		{"warning days", func(c *Constitution) { c.Cadence.Nudges.ReconcileWarningDays = new(0) }, "cadence.nudges.reconcile_warning_days must be positive"},
		{"monthly class", func(c *Constitution) { c.Cadence.Monthly.Class = new("hard") }, `cadence.monthly.class "hard" is invalid; only advisory is accepted`},
		{"monthly day", func(c *Constitution) { c.Cadence.Monthly.DayOfMonth = new(21) }, "cadence.monthly.day_of_month is the Nth working day of the month and must be in [1, 20]"},
		{"monthly time", func(c *Constitution) { c.Cadence.Monthly.NudgeAtLocal = new("9:00") }, `cadence.monthly.nudge_at_local "9:00" must use HH:MM`},
		{"pin", func(c *Constitution) { c.Inventory.Rulebook.Version = "" }, "inventory.rulebook pin needs both id and version"},
		{"position add", func(c *Constitution) { c.PositionAdd = &StockAddPolicy{AdmissionContract: "other"} }, ""},
	}
	validate := func(spoil ...func(*Constitution)) string {
		c := approvedV4Constitution()
		for _, f := range spoil {
			f(&c)
		}
		if err := c.Validate(); err != nil {
			return err.Error()
		}
		return ""
	}
	if got := validate(); got != "" {
		t.Fatalf("approved policy rejected: %s", got)
	}
	for i, first := range defects {
		want := first.want
		if want == "" {
			// Owned by a section with tests of its own; only its place matters.
			if want = validate(first.spoil); want == "" {
				t.Errorf("%s: accepted", first.name)
			}
		} else if got := validate(first.spoil); got != want {
			t.Errorf("%s: %q, want %q", first.name, got, want)
		}
		for _, second := range defects[i+1:] {
			if got := validate(first.spoil, second.spoil); got != want {
				t.Errorf("%s with %s: %q, want %q", first.name, second.name, got, want)
			}
		}
	}
	for want, c := range map[string]Constitution{
		"drawdown.warn_consumed_pct must be below block_consumed_pct": func() Constitution {
			c := approvedConstitution()
			c.Drawdown.WarnConsumedPct = new(30.0)
			return c
		}(),
		"drawdown.block_enforcement \"shadow\" is retired: the brake is a block; write \"hard\" or remove the key": func() Constitution {
			c := approvedConstitution()
			c.Drawdown.BlockEnforcement = EnforcementShadow
			return c
		}(),
		"recon.max_equity_divergence_pct requires statement reconciliation (schema 2 or legacy policy_version >= 3)": func() Constitution {
			c := approvedConstitution()
			c.Recon.MaxEquityDivergencePct = new(0.0)
			return c
		}(),
		"cadence reminders require schema 2 or legacy policy_version >= 4": func() Constitution {
			c := approvedV3Constitution()
			c.Cadence.Monthly = &ConstitutionMonthlyCadence{DayOfMonth: new(0)}
			return c
		}(),
		"inventory.require_signoff requires schema 2 or legacy policy_version >= 4": func() Constitution {
			c := approvedV3Constitution()
			c.Inventory.RequireSignoff = new(true)
			return c
		}(),
	} {
		if err := c.Validate(); err == nil || err.Error() != want {
			t.Errorf("error = %v, want %q", err, want)
		}
	}
}
