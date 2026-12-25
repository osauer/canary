// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ruleresult

import (
	"maps"
	"slices"
	"strings"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Clone copies a result with all its rows, so that a reader cannot change the
// one held.
func Clone(in *rpc.RulesResult) *rpc.RulesResult {
	if in == nil {
		return nil
	}
	out := *in
	out.Rules = append([]risk.RuleRow(nil), in.Rules...)
	for i := range out.Rules {
		out.Rules[i].Offenders = append([]risk.RuleOffender(nil), in.Rules[i].Offenders...)
		out.Rules[i].Exempt = append([]risk.RuleOffender(nil), in.Rules[i].Exempt...)
		out.Rules[i].Notes = append([]string(nil), in.Rules[i].Notes...)
		if in.Rules[i].Observed != nil {
			value := *in.Rules[i].Observed
			out.Rules[i].Observed = &value
		}
		if in.Rules[i].Threshold != nil {
			value := *in.Rules[i].Threshold
			out.Rules[i].Threshold = &value
		}
		if in.Rules[i].WatchThreshold != nil {
			value := *in.Rules[i].WatchThreshold
			out.Rules[i].WatchThreshold = &value
		}
		if in.Rules[i].ActThreshold != nil {
			value := *in.Rules[i].ActThreshold
			out.Rules[i].ActThreshold = &value
		}
	}
	out.Ranked = append([]int(nil), in.Ranked...)
	out.SellOnly.Rules = append([]string(nil), in.SellOnly.Rules...)
	if in.BreachCounts != nil {
		out.BreachCounts = make(map[string]int, len(in.BreachCounts))
		maps.Copy(out.BreachCounts, in.BreachCounts)
	}
	out.InputHealth = append([]rpc.SourceHealth(nil), in.InputHealth...)
	for i := range out.InputHealth {
		out.InputHealth[i].Notes = append([]string(nil), in.InputHealth[i].Notes...)
		if in.InputHealth[i].Fingerprint != nil {
			value := *in.InputHealth[i].Fingerprint
			out.InputHealth[i].Fingerprint = &value
		}
		if in.InputHealth[i].NextAttempt != nil {
			value := *in.InputHealth[i].NextAttempt
			out.InputHealth[i].NextAttempt = &value
		}
		if in.InputHealth[i].LastFailure != nil {
			value := *in.InputHealth[i].LastFailure
			out.InputHealth[i].LastFailure = &value
		}
	}
	out.Earnings = append([]rpc.EarningsInfo(nil), in.Earnings...)
	for i := range out.Earnings {
		out.Earnings[i].Providers = append([]rpc.EarningsProviderInfo(nil), in.Earnings[i].Providers...)
		for j := range out.Earnings[i].Providers {
			provider := &out.Earnings[i].Providers[j]
			if in.Earnings[i].Providers[j].NextAttempt != nil {
				value := *in.Earnings[i].Providers[j].NextAttempt
				provider.NextAttempt = &value
			}
			if in.Earnings[i].Providers[j].LastFailure != nil {
				value := *in.Earnings[i].Providers[j].LastFailure
				provider.LastFailure = &value
			}
		}
		if in.Earnings[i].Expected != nil {
			out.Earnings[i].Expected = new(*in.Earnings[i].Expected)
		}
		if in.Earnings[i].SessionsUntil != nil {
			out.Earnings[i].SessionsUntil = new(*in.Earnings[i].SessionsUntil)
		}
		if in.Earnings[i].Terminal != nil {
			terminal := *in.Earnings[i].Terminal
			terminal.Evidence = append([]rpc.EarningsEvidenceReference(nil), in.Earnings[i].Terminal.Evidence...)
			out.Earnings[i].Terminal = &terminal
		}
		if in.Earnings[i].Identity != nil {
			identity := *in.Earnings[i].Identity
			if in.Earnings[i].Identity.NextAttempt != nil {
				value := *in.Earnings[i].Identity.NextAttempt
				identity.NextAttempt = &value
			}
			if in.Earnings[i].Identity.LastFailure != nil {
				value := *in.Earnings[i].Identity.LastFailure
				identity.LastFailure = &value
			}
			out.Earnings[i].Identity = &identity
		}
	}
	if in.PolicyFingerprint != nil {
		value := *in.PolicyFingerprint
		out.PolicyFingerprint = &value
	}
	if in.PolicyStatus != nil {
		value := *in.PolicyStatus
		value.Overrides = append([]string(nil), in.PolicyStatus.Overrides...)
		out.PolicyStatus = &value
	}
	if in.Policy != nil {
		value := *in.Policy
		value.Modes = maps.Clone(in.Policy.Modes)
		value.HedgeSymbols = append([]string(nil), in.Policy.HedgeSymbols...)
		out.Policy = &value
	}
	if in.TerminalEvidence != nil {
		value := *in.TerminalEvidence
		out.TerminalEvidence = &value
	}
	return &out
}

// OnlySymbol narrows offender/exempt lists to one symbol without
// changing verdicts — scoping is presentation, not policy.
func OnlySymbol(res *rpc.RulesResult, sym string) {
	for i := range res.Rules {
		res.Rules[i].Offenders = filterOffenders(res.Rules[i].Offenders, sym)
		res.Rules[i].Exempt = filterOffenders(res.Rules[i].Exempt, sym)
	}
}

func filterOffenders(list []risk.RuleOffender, sym string) []risk.RuleOffender {
	if len(list) == 0 {
		return list
	}
	out := list[:0:0]
	for _, o := range list {
		// An issuer group's offender stays when the symbol is one of its
		// lines: rule 1 and its watches name the issuer, not the line.
		if strings.EqualFold(o.Symbol, sym) || (o.Issuer != nil && slices.ContainsFunc(o.Issuer.Lines, func(line string) bool { return strings.EqualFold(line, sym) })) {
			out = append(out, o)
		}
	}
	return out
}
