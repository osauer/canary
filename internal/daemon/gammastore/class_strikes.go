// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package gammastore

import (
	"slices"
	"strings"

	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// NormalisedClassStrikes returns one expiry's listing with trading classes
// upper-cased, fallbackClass where the class is missing, clean strikes, and
// classes in alphabetical order. A class without a usable strike is dropped.
func NormalisedClassStrikes(entries []ibkrlib.ExpiryClassedStrikes, fallbackClass string) []ibkrlib.ExpiryClassedStrikes {
	out := make([]ibkrlib.ExpiryClassedStrikes, 0, len(entries))
	for _, entry := range entries {
		class := strings.ToUpper(strings.TrimSpace(entry.TradingClass))
		if class == "" {
			class = fallbackClass
		}
		strikes := SortedStrikes(entry.Strikes)
		if len(strikes) == 0 {
			continue
		}
		out = append(out, ibkrlib.ExpiryClassedStrikes{
			TradingClass: class,
			Strikes:      strikes,
		})
	}
	slices.SortFunc(out, func(a, b ibkrlib.ExpiryClassedStrikes) int {
		return strings.Compare(a.TradingClass, b.TradingClass)
	})
	return out
}

// ClassStrikes returns the entry of class.
func ClassStrikes(entries []ibkrlib.ExpiryClassedStrikes, class string) (ibkrlib.ExpiryClassedStrikes, bool) {
	for _, entry := range entries {
		if entry.TradingClass == class {
			return entry, true
		}
	}
	return ibkrlib.ExpiryClassedStrikes{}, false
}

// DefaultClassStrikes picks the class a read without an explicit class uses:
// class when listed, then symbol's own class, then the first entry. auto
// reports a pick among several other classes. entries must not be empty.
func DefaultClassStrikes(entries []ibkrlib.ExpiryClassedStrikes, class, symbol string) (entry ibkrlib.ExpiryClassedStrikes, auto bool) {
	if entry, ok := ClassStrikes(entries, class); ok {
		return entry, false
	}
	if entry, ok := ClassStrikes(entries, symbol); ok {
		return entry, false
	}
	return entries[0], len(entries) > 1
}

// SortedStrikes returns the positive strikes, ascending and without
// duplicates.
func SortedStrikes(in []float64) []float64 {
	out := make([]float64, 0, len(in))
	for _, v := range in {
		if v > 0 {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	dst := out[:0]
	for _, v := range out {
		if len(dst) == 0 || dst[len(dst)-1] != v {
			dst = append(dst, v)
		}
	}
	return dst
}
