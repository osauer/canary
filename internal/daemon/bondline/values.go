// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bondline

import "strings"

func nonEmptyString(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

func cloneFloat64Ptr(in *float64) *float64 {
	if in == nil {
		return nil
	}
	return new(*in)
}
