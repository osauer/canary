// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
)

func shortDuration(d time.Duration) string {
	s := d.String()
	s = strings.TrimSuffix(s, "0s")
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	if s == "" {
		return "0s"
	}
	return s
}

// sentenceOpeners are the words after a dropped "is"/"are" that start an
// English phrase rather than a value vocabulary.
var sentenceOpeners = map[string]bool{"the": true, "a": true, "an": true, "one": true, "how": true, "rule": true,
	"rule's": true, "retired": true, "unsupported": true, "legacy": true, "time-bounded": true, "a,": true}

// sentence capitalises a help fragment ("watches at or above…") so it reads
// as a sentence under its key.
func sentence(s string) string {
	s = strings.TrimSpace(s)
	// "PolicyID is the required identity…" loses its subject to the help
	// table; under the key the verb alone reads better dropped.
	for _, verb := range []string{"is ", "are "} {
		rest, ok := strings.CutPrefix(s, verb)
		if !ok || rest == "" {
			continue
		}
		// A value vocabulary ("etf or none: …") keeps its lower case; an
		// English opening is capitalised as usual.
		word, _, _ := strings.Cut(rest, " ")
		if !sentenceOpeners[word] {
			return rest
		}
		s = rest
		break
	}
	r, size := utf8.DecodeRuneInString(s)
	if size == 0 {
		return s
	}
	return string(unicode.ToUpper(r)) + s[size:]
}

// cashPolicyMoney is a whole amount with thousands separators and its
// currency.
func cashPolicyMoney(v float64, ccy string) string {
	return strings.TrimSpace(riskcapital.FormatNumber(math.Round(v)) + " " + ccy)
}

// cashPolicyList joins names: "USD", "USD and GBP", "USD, GBP and CAD".
func cashPolicyList(names []string) string {
	return cashPolicyJoin(names, "and")
}

// cashPolicyJoin joins names with a conjunction: "EUR, GBP or CAD".
func cashPolicyJoin(names []string, conjunction string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " " + conjunction + " " + names[len(names)-1]
}

// cashSweepSignedMoney is an amount with thousands separators and a true
// minus sign, for example "−20,000 USD".
func cashSweepSignedMoney(v float64, ccy string) string {
	text := briefview.Thousands(v, 0)
	if rest, ok := strings.CutPrefix(text, "-"); ok {
		text = "−" + rest
	}
	return strings.TrimSpace(text + " " + ccy)
}
