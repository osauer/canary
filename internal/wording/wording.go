// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package wording spells words, numbers and codes the way Canary writes them.
package wording

import (
	"strconv"
	"strings"
)

// PluralNoun returns noun, with an s unless count is one.
func PluralNoun(count int, noun string) string {
	if count == 1 {
		return noun
	}
	return noun + "s"
}

// Plural returns one for a count of one and many for any other: "cluster" or
// "clusters", "needs" or "need".
func Plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// Thousands formats a float with grouped thousands. Go has no locale
// formatter and Canary is deliberately locale-free: one grouping, one
// decimal point, everywhere.
func Thousands(value float64, decimals int) string {
	text := strconv.FormatFloat(value, 'f', decimals, 64)
	sign := ""
	if strings.HasPrefix(text, "-") {
		sign, text = "-", text[1:]
	}
	whole, fraction, hasFraction := strings.Cut(text, ".")
	var grouped strings.Builder
	for i, digit := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			grouped.WriteByte(',')
		}
		grouped.WriteRune(digit)
	}
	out := sign + grouped.String()
	if hasFraction {
		out += "." + fraction
	}
	return out
}

// ErrorText is what a reader is told about a read that failed; without an
// error the value is simply unavailable.
func ErrorText(err error) string {
	if err == nil {
		return "unavailable"
	}
	return err.Error()
}

// Code is a ticker or a currency code as Canary writes and compares it:
// upper case, without spaces around it.
func Code(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }
