// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// simTranscriptEnv names a directory that receives, for every scenario, the
// orders and cancels the daemon sent the broker, as the broker's own parser
// read them. scripts/test-sim-orders.sh compares two trees with it.
const simTranscriptEnv = "CANARY_TEST_SIM_ORDERS"

// keepOrderTranscript writes a scenario's orders at its end, one JSON line
// each, in the order they were sent. Order numbers, references and group
// names differ from run to run, so each is written as its first appearance.
// A preview creates no order, so it takes no number, and one asked again
// unchanged is written once: a scenario that waits repeats it as often as the
// machine is slow.
func keepOrderTranscript(t testing.TB, rec *twssim.Recorder) {
	dir := os.Getenv(simTranscriptEnv)
	if dir == "" {
		return
	}
	t.Cleanup(func() {
		seen := map[string]string{}
		name := func(kind, v string) string {
			if v == "" || v == "0" {
				return v
			}
			k := kind + v
			if seen[k] == "" {
				n := 1
				for s := range seen {
					if strings.HasPrefix(s, kind) {
						n++
					}
				}
				seen[k] = fmt.Sprintf("%s%d", kind, n)
			}
			return seen[k]
		}
		var b strings.Builder
		last := ""
		for _, f := range rec.Frames() {
			switch {
			case f.Order != nil:
				o := *f.Order
				if o.WhatIf {
					o.OrderID = 0
				}
				line := struct {
					Order, Parent, Ref, Group string
					Fields                    twssim.PlaceOrder
				}{name("order", fmt.Sprint(o.OrderID)), name("order", fmt.Sprint(o.ParentID)), name("ref", o.OrderRef), name("group", o.OcaGroup), o}
				line.Fields.OrderID, line.Fields.ParentID, line.Fields.OrderRef, line.Fields.OcaGroup = 0, 0, "", ""
				raw, err := json.Marshal(line)
				if err != nil {
					t.Error(err)
				}
				if o.WhatIf && string(raw) == last {
					continue
				}
				last = string(raw)
				b.WriteString(last + "\n")
			case f.Name == "cancelOrder":
				last = ""
				fmt.Fprintf(&b, "{\"Cancel\":%q}\n", name("order", fmt.Sprint(f.CancelID)))
			}
		}
		out, err := os.OpenFile(filepath.Join(dir, strings.ReplaceAll(t.Name(), "/", "__")), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Error(err)
			return
		}
		defer out.Close()
		if _, err := out.WriteString(b.String()); err != nil {
			t.Error(err)
		}
	})
}
