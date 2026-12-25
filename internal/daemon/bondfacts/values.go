// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bondfacts

import "strings"

func nonEmptyString(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}
