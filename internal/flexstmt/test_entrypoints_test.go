// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstmt

import "slices"

// Short forms of production entry points that only tests call. They live
// here so the shipped package holds nothing production cannot reach.

// SettlementQueryManifest returns the optional section independently of the
// canonical Recon/Edge manifest. Selecting it cannot change reporting readiness.
func SettlementQueryManifest() []ManifestSection {
	copy := settlementManifest
	copy.RequiredFields = slices.Clone(copy.RequiredFields)
	return []ManifestSection{copy}
}

// SettlementRequirementEvidence reports only observed optional query columns.
// Observed means selected columns, not valid scope, balances or continuity.
func SettlementRequirementEvidence(statements []Statement) []QuerySectionEvidence {
	evidence := QuerySectionEvidence{Key: settlementManifest.Key, Status: QueryRequirementNotReceived}
	fields := map[string]bool{}
	present, rows := false, 0
	for _, st := range statements {
		present = present || st.SettlementCoverage.Present
		rows += st.SettlementCoverage.RowCount
		for _, field := range st.SettlementCoverage.ObservedFields {
			fields[field] = true
		}
	}
	switch {
	case len(statements) == 0:
	case !present:
		evidence.Status = QueryRequirementAbsent
	case rows == 0:
		evidence.Status = QueryRequirementEmpty
	default:
		for _, field := range settlementManifest.RequiredFields {
			if !fields[field] {
				evidence.MissingFields = append(evidence.MissingFields, field)
			}
		}
		evidence.Status = QueryRequirementObserved
		if len(evidence.MissingFields) > 0 {
			evidence.Status = QueryRequirementMissing
		}
	}
	return []QuerySectionEvidence{evidence}
}
