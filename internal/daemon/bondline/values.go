// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bondline

import "strings"

func normCcy(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

func nonEmptyString(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

func ptrIfPos(v float64) *float64 {
	if v > 0 {
		return &v
	}
	return nil
}

func cloneFloat64Ptr(in *float64) *float64 {
	if in == nil {
		return nil
	}
	return new(*in)
}
