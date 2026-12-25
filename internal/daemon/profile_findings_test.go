// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
)

func TestProjectionRefreshReusesVerifiedStatementBytes(t *testing.T) {
	s, scope, _ := flexCashSourceTestServer(t)
	raw := syntheticFlexCashSourceXML(scope.Account, "20260930", "20260930", "20261001;003000", "11000")
	raw = []byte(strings.Replace(string(raw), "</FlexStatement>", "<!--"+strings.Repeat("x", 2<<20)+"--></FlexStatement>", 1))
	acceptSyntheticFlexCash(t, s, raw)
	// Simulate startup with accepted SQLite evidence and an empty parse cache.
	// One refresh must warm itself; no FX/cash read should be required first.
	s.flex.retainedFlex = flexstatements.Cache{}
	if err := s.refreshStatementProjection(t.Context()); err != nil {
		t.Fatal(err)
	}
	result := testing.Benchmark(func(b *testing.B) {
		for b.Loop() {
			if err := s.refreshStatementProjection(t.Context()); err != nil {
				b.Fatal(err)
			}
		}
	})
	t.Logf("unchanged projection refresh: %d bytes/op", result.AllocedBytesPerOp())
	if result.AllocedBytesPerOp() >= int64(len(raw)/4) {
		t.Fatal("refresh copies unchanged XML")
	}
}
