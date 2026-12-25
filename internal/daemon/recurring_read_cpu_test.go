// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"strings"
	"testing"
)

func TestAcceptedStatementWarmReadsBoundAllocatedBytes(t *testing.T) {
	s, scope, now := flexCashSourceTestServer(t)
	raw := syntheticFlexCashSourceXML(scope.Account, "20260930", "20260930", "20261001;003000", "11000")
	raw = []byte(strings.Replace(string(raw), "</FlexStatement>", "<!--"+strings.Repeat("x", 2<<20)+"--></FlexStatement>", 1))
	acceptSyntheticFlexCash(t, s, raw)
	for _, name := range []string{"FX", "cash"} {
		t.Run(name, func(t *testing.T) {
			read := func() {
				if name == "FX" {
					rows, err := s.fxStatements(t.Context())
					if err != nil || len(rows) != 1 {
						t.Fatalf("FX evidence: rows=%d err=%v", len(rows), err)
					}
				} else {
					result, err := s.flexSettledCashBaseline(scope, now)
					if err != nil || result.Currencies["EUR"].EndingSettledCash == nil || *result.Currencies["EUR"].EndingSettledCash != 11000 {
						t.Fatalf("cash evidence: %v", err)
					}
				}
			}
			read()
			result := testing.Benchmark(func(b *testing.B) {
				for b.Loop() {
					read()
				}
			})
			t.Logf("warm %s: %d bytes/op for %d source bytes", name, result.AllocedBytesPerOp(), len(raw))
			if result.AllocedBytesPerOp() >= int64(len(raw)/4) {
				t.Fatal("warm accepted read allocates full statement XML")
			}
		})
	}
}
