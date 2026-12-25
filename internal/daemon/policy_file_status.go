// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// policyFileStatuses reports every policy file for `canary policy show`:
// each manager's status, the unreviewed-template marker, what the file lacks
// or still carries, recommendations Canary reports but never applies (a dry
// run of the ensure step), and the features that stay off until the owner
// writes a number or a decision.
func (s *Server) policyFileStatuses(mgr riskPolicySnapshot) []rpc.PolicyFileStatus {
	if s == nil {
		return nil
	}
	set := policyfiles.FileSetFor(s.cfg)
	done, all := s.mandateDefaultsDone(set.Constitution)
	set.WriteMandateDefaults, set.MandateDefaultsDone = !all, done
	dry := map[string]policyfiles.FileAction{}
	for _, a := range policyfiles.EnsureFiles(set, policyfiles.EnsureOptions{DryRun: true, Release: s.version, LegacyDirDecided: true}) {
		dry[a.Policy] = a
	}
	// A file kept beside a different one from before v3.35.0 says so on its row.
	for path, note := range s.policyDirNotes(context.Background()) {
		for name, d := range dry {
			if d.Path == path {
				d.Notes = append(d.Notes, note)
				dry[name] = d
			}
		}
	}
	withDry := func(row rpc.PolicyFileStatus) rpc.PolicyFileStatus {
		a, ok := dry[row.Policy]
		if !ok {
			return row
		}
		switch a.Action {
		case policyfiles.ActionWouldCreate:
			row.Notes = append(row.Notes, "no file yet: the next daemon start writes Canary's defaults (or run `canary policy ensure`)")
		case policyfiles.ActionWouldMigrate:
			row.Notes = append(row.Notes, "reviewable migration available (not applied on startup): "+strings.Join(a.Changes, "; "))
		case policyfiles.ActionUnreadable, policyfiles.ActionFailed:
			row.Notes = append(row.Notes, "cannot be read: "+a.Error+"; the policy in force stays")
		}
		row.Notes = append(row.Notes, a.Notes...)
		return row
	}
	var out []rpc.PolicyFileStatus

	rb, rbStatus := s.activeRulebookPolicy()
	row := rpc.PolicyFileStatus{Policy: policyfiles.FileRulebook, Path: nonEmptyString(rbStatus.Path, set.Rulebook), Status: rbStatus.Status,
		Review: rbStatus.Review, PolicyID: rb.ID, PolicyVersion: strconv.Itoa(rb.Version)}
	if rbStatus.Message != "" {
		row.Notes = append(row.Notes, rbStatus.Message)
	}
	if len(rbStatus.Missing) > 0 {
		row.Notes = append(row.Notes, fmt.Sprintf("%d key(s) are not in the file and follow Canary's defaults: %s", len(rbStatus.Missing), strings.Join(rbStatus.Missing, ", ")))
	}
	if len(rb.IssuerGroups) == 0 {
		row.Notes = append(row.Notes, "no issuer groups declared: every symbol is its own issuer")
	}
	if len(rb.Clusters) == 0 {
		row.Notes = append(row.Notes, "no clusters declared: rule 17 is not evaluated")
	}
	out = append(out, withDry(row))

	if s.policies.protectionPolicies != nil {
		p, st := s.policies.protectionPolicies.Active()
		row := rpc.PolicyFileStatus{Policy: policyfiles.FileProtection, Path: nonEmptyString(st.Path, set.Protection), Status: st.Status,
			Review: st.Review, PolicyID: p.PolicyID, PolicyVersion: strconv.Itoa(p.PolicyVersion)}
		if st.Message != "" {
			row.Notes = append(row.Notes, st.Message)
		}
		if st.AutomationPaused {
			row.Notes = append(row.Notes, "pre-authorised submission is paused until the file reads cleanly; reduce-only proposals continue")
		}
		if len(p.Authority.PreAuthorised) == 0 && len(p.Cash.PreAuthorised) == 0 {
			row.NeedsYourNumber = append(row.NeedsYourNumber, "automatic submission: off until you list reduce-only buckets under [authority].pre_authorised or the cash sweep under [cash].pre_authorised")
		}
		switch budget := p.Buckets.BudgetReduction; {
		case budget == nil:
			row.NeedsYourNumber = append(row.NeedsYourNumber, "premium budget governor: off until you write [buckets.budget_reduction] with your caps")
		case len(budget.MissingNumbers()) > 0:
			row.NeedsYourNumber = append(row.NeedsYourNumber, "premium budget governor: off until you write "+strings.Join(budget.MissingNumbers(), ", ")+" in [buckets.budget_reduction]")
		case budget.On() && budget.EffectiveBasis() == rpc.BudgetBasisDeclaredRiskCapital && (mgr.policy == nil || mgr.policy.Capital.DeclaredRiskCapital == nil):
			row.NeedsYourNumber = append(row.NeedsYourNumber, "premium budget governor: needs capital.declared_risk_capital in risk-policy.toml")
		}
		row.NeedsYourNumber = append(row.NeedsYourNumber, cashSweepNeedsYourNumber(p.Cash.Sweep)...)
		row.NeedsYourNumber = append(row.NeedsYourNumber, currencyLevelingNeedsYourNumber(p.Cash.Leveling)...)
		out = append(out, withDry(row))
	}

	if s.policies.opportunityPolicies != nil {
		p, st := s.policies.opportunityPolicies.Active()
		row := rpc.PolicyFileStatus{Policy: policyfiles.FileOpportunity, Path: nonEmptyString(st.Path, set.Opportunity), Status: st.Status,
			Review: st.Review, PolicyID: p.PolicyID, PolicyVersion: strconv.Itoa(p.PolicyVersion)}
		if st.Message != "" {
			row.Notes = append(row.Notes, st.Message)
		}
		out = append(out, withDry(row))
	}

	row = rpc.PolicyFileStatus{Policy: policyfiles.FileConstitution, Path: nonEmptyString(mgr.path, set.Constitution), Status: mgr.status, Review: mgr.review}
	if mgr.message != "" {
		row.Notes = append(row.Notes, mgr.message)
	}
	if c := mgr.policy; c != nil {
		row.PolicyID, row.PolicyVersion = c.PolicyID, strconv.Itoa(c.PolicyVersion)
		if keys := c.UnapprovedKeys(); len(keys) > 0 {
			row.NeedsYourNumber = append(row.NeedsYourNumber, "capital controls and the rule 18 loss budget: "+strings.Join(keys, ", "))
		}
		if keys := c.OrderLimits.MissingKeysForEveryOrder(); len(keys) > 0 {
			row.NeedsYourNumber = append(row.NeedsYourNumber, "order limits (every order preview is refused until written): "+strings.Join(keys, ", "))
		}
		if c.OrderLimits == nil || c.OrderLimits.MaxBondMaturityYears == nil {
			row.NeedsYourNumber = append(row.NeedsYourNumber, "order limits (bond buys are refused until written): "+risk.OrderLimitsTable+"."+risk.OrderLimitMaxBondMaturityYears)
		}
		if strings.TrimSpace(c.Drawdown.Release) == "" {
			row.NeedsYourNumber = append(row.NeedsYourNumber, `automatic brake release: off (a latched brake waits for your reset) until you choose drawdown.release`)
		}
	} else {
		row.NeedsYourNumber = append(row.NeedsYourNumber, "capital controls and the rule 18 loss budget: no constitution is loaded",
			"order limits: no constitution is loaded, so every order preview is refused")
	}
	out = append(out, withDry(row))
	return out
}

// currencyLevelingNeedsYourNumber lists, for canary policy status, what an
// enabled table still needs from the owner. An absent or disabled table asks
// for nothing.
func currencyLevelingNeedsYourNumber(p *policyfiles.CurrencyLeveling) []string {
	if missing := p.MissingNumbers(); len(missing) > 0 {
		return []string{"currency leveling: holds until you write " + strings.Join(missing, ", ") + " in [cash.leveling]"}
	}
	return nil
}
