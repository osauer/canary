// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package web

import (
	"bytes"
	"testing"
)

func TestStylesCSSConcatenatesEmbeddedSheetsInOrder(t *testing.T) {
	t.Parallel()
	css := StylesCSS()
	if len(css) == 0 {
		t.Fatal("StylesCSS returned empty bytes")
	}
	// Verify markers from both the first (00-base-and-chrome.css) and last
	// (50-sheets-and-settings.css) ordered sheets appear in cascade order.
	first := bytes.Index(css, []byte(":root"))
	last := bytes.Index(css, []byte(".cash-sweep-panel"))
	if first < 0 || last < 0 || first >= last {
		t.Fatalf("unexpected stylesheet cascade order: :root=%d, .cash-sweep-panel=%d", first, last)
	}
}
