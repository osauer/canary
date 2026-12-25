// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package wording

import (
	"errors"
	"testing"
)

func TestNumbersAreGroupedByThousands(t *testing.T) {
	for _, tc := range []struct {
		value    float64
		decimals int
		want     string
	}{
		{0, 0, "0"}, {999.5, 0, "1,000"}, {1000, 2, "1,000.00"}, {-1234567.891, 2, "-1,234,567.89"}, {-12, 0, "-12"},
	} {
		if got := Thousands(tc.value, tc.decimals); got != tc.want {
			t.Errorf("Thousands(%v, %d) = %q, want %q", tc.value, tc.decimals, got, tc.want)
		}
	}
}

func TestWordsFollowTheirCount(t *testing.T) {
	for count, want := range map[int]string{0: "0 legs need", 1: "1 leg needs", 2: "2 legs need"} {
		if got := string(rune('0'+count)) + " " + PluralNoun(count, "leg") + " " + Plural(count, "needs", "need"); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
	if ErrorText(nil) != "unavailable" || ErrorText(errors.New("no route")) != "no route" {
		t.Error("a failed read is not told in its own words")
	}
}

func TestACodeIsComparedInOneForm(t *testing.T) {
	for _, raw := range []string{"eur", " EUR ", "Eur\n"} {
		if got := Code(raw); got != "EUR" {
			t.Errorf("Code(%q) = %q", raw, got)
		}
	}
}
