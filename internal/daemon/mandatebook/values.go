// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mandatebook

import "strings"

func normSym(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

func normCcy(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

func nonEmptyString(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}
