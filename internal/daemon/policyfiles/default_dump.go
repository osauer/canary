// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package policyfiles

import (
	"fmt"
)

// DefaultTOML renders Canary's default file for a policy name
// ("rulebook", "protection", "opportunity" or "constitution"): the same
// commented template Canary writes when the file is missing. It backs the
// command below, so the printed file cannot drift from the code the daemon
// runs:
//
//	canary policy default <name>
//
// The constitution template carries placeholders only. release names the
// Canary version in its header.
func DefaultTOML(name, release string) ([]byte, error) {
	switch name {
	case "protection":
		return ProtectionTemplate(release), nil
	case "opportunity":
		return OpportunityTemplate(release), nil
	case "rulebook":
		return RulebookTemplate(release), nil
	case "constitution", "risk":
		return ConstitutionTemplate(release), nil
	default:
		return nil, fmt.Errorf("unknown policy %q (expected rulebook, protection, opportunity or constitution)", name)
	}
}
