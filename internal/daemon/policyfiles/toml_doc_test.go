// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package policyfiles

import (
	"testing"
)

func TestCashPolicyTOMLDocAddsTablesAfterTheirFamily(t *testing.T) {
	doc := ParseTOMLDoc([]byte("a = 1\n\n[cash]\npre_authorised = []\n\n# Leveling\n[cash.leveling]\nenabled = false\n# a trailing comment\n\n[other]\nx = 1\n"))
	doc.AddTable("cash.sweep")
	doc.insert("cash.sweep", []string{"enabled = true"})
	want := "a = 1\n\n[cash]\npre_authorised = []\n\n# Leveling\n[cash.leveling]\nenabled = false\n\n[cash.sweep]\nenabled = true\n\n# a trailing comment\n\n[other]\nx = 1\n"
	if string(doc.Bytes()) != want {
		t.Fatalf("got\n%s\nwant\n%s", doc.Bytes(), want)
	}
	if !canaryWrote("# written by Canary v3; read from this file only") || !canaryWrote("# set in Desk 2026-10-06 14:05 CEST") || canaryWrote("# my own note") {
		t.Fatal("canaryWrote")
	}
}
