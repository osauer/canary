// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// stagingCalls records every daemon call and answers none.
type stagingCalls struct{ methods []string }

func (c *stagingCalls) Call(_ context.Context, method string, params, _ any) error {
	c.methods = append(c.methods, method)
	if method == rpc.MethodOrderPreview {
		raw, _ := json.Marshal(params)
		var p rpc.OrderPreviewParams
		_ = json.Unmarshal(raw, &p)
		c.methods = append(c.methods, p.Contract.SecType+" "+p.Contract.Expiry+" "+p.Contract.Right)
	}
	return context.Canceled
}

func (c *stagingCalls) Stream(context.Context, string, any, func(json.RawMessage) error) error {
	return context.Canceled
}

// An option is staged only with --expiry, --strike and --right together; a
// partial set, an unreadable expiry or right, or --class on a stock is
// refused before any daemon call. The full set asks for a staging review of
// one OPT contract, the expiry as the daemon reads it (YYYYMMDD).
func TestStagingOrderOptionFlags(t *testing.T) {
	base := []string{"order", "buy", "SYNTHB", "1", "--limit", "2.35"}
	for name, extra := range map[string][]string{
		"expiry alone":         {"--expiry", "2030-01-18"},
		"expiry and strike":    {"--expiry", "2030-01-18", "--strike", "100"},
		"strike and right":     {"--strike", "100", "--right", "C"},
		"right alone":          {"--right", "P"},
		"expiry not a date":    {"--expiry", "Jan30", "--strike", "100", "--right", "C"},
		"right neither C or P": {"--expiry", "2030-01-18", "--strike", "100", "--right", "X"},
		"negative strike":      {"--expiry", "2030-01-18", "--strike", "-5", "--right", "C"},
		"class on a stock":     {"--class", "SYNTHB"},
		"replaces on a stock":  {"--replaces", "canary-sale"},
	} {
		t.Run(name, func(t *testing.T) {
			conn := &stagingCalls{}
			var stdout, stderr bytes.Buffer
			env := &Env{Stdout: &stdout, Stderr: &stderr, Conn: conn}
			if code := Run(t.Context(), env, "staging", append(append([]string{}, base...), extra...)); code == 0 {
				t.Fatalf("exit 0 for %v", extra)
			}
			if len(conn.methods) != 0 {
				t.Fatalf("daemon calls %v before the refusal", conn.methods)
			}
			if !strings.Contains(stderr.String(), "staging order") {
				t.Fatalf("stderr = %q", stderr.String())
			}
		})
	}
	conn := &stagingCalls{}
	var stdout, stderr bytes.Buffer
	env := &Env{Stdout: &stdout, Stderr: &stderr, Conn: conn}
	Run(t.Context(), env, "staging", append(append([]string{}, base...), "--expiry", "2030-01-18", "--strike", "100", "--right", "put"))
	if len(conn.methods) != 2 || conn.methods[0] != rpc.MethodOrderPreview || conn.methods[1] != "OPT 20300118 P" {
		t.Fatalf("calls for a full option = %v", conn.methods)
	}
}

// A daemon that ignores the sale reference must not stage a plain buy.
func TestStagingBuyBackNeedsADaemonThatKnowsIt(t *testing.T) {
	var stdout, stderr bytes.Buffer
	env := &Env{Stdout: &stdout, Stderr: &stderr, Conn: goldenConn{rpc.MethodOrderPreview: goldenStagingOptionReview(), rpc.MethodOrderStage: goldenStagedOption()}}
	code := Run(t.Context(), env, "staging", []string{"order", "buy", "SYNTHB", "2", "--limit", "2.35", "--expiry", "2030-01-18", "--strike", "100", "--right", "C", "--replaces", "canary-sale"})
	if code == 0 || !strings.Contains(stderr.String(), "Nothing was staged") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
	}
}

// A roll is asked for whole: every flag but --class, a price above zero, and
// one review of a combination whose two options go to the daemon as given. A
// daemon that does not know rolls stages nothing.
func TestStagingRollFlags(t *testing.T) {
	full := map[string]string{"--from-expiry": "2030-01-18", "--from-strike": "100", "--to-expiry": "2030-06-21", "--to-strike": "105", "--right": "call", "--limit": "1.45"}
	args := func(change map[string]string) []string {
		out := []string{"roll", "synthb", "2"}
		for flag, value := range full {
			if v, ok := change[flag]; ok {
				value = v
			}
			if value != "" {
				out = append(out, flag+"="+value)
			}
		}
		return out
	}
	for flag, values := range map[string][]string{"--from-expiry": {"", "Jan30"}, "--from-strike": {"", "-1"}, "--to-expiry": {"", "2030"}, "--to-strike": {"", "0"},
		"--right": {"", "X"}, "--limit": {"", "0", "-0.5"}} {
		for _, value := range values {
			conn := &stagingCalls{}
			var stdout, stderr bytes.Buffer
			code := Run(t.Context(), &Env{Stdout: &stdout, Stderr: &stderr, Conn: conn}, "staging", args(map[string]string{flag: value}))
			if code == 0 || len(conn.methods) != 0 || !strings.Contains(stderr.String(), "staging roll") {
				t.Errorf("%s=%q: exit %d, calls %v, stderr %q", flag, value, code, conn.methods, stderr.String())
			}
		}
	}
	conn := &rollCall{}
	var stdout, stderr bytes.Buffer
	env := &Env{Stdout: &stdout, Stderr: &stderr, Conn: conn}
	code := Run(t.Context(), env, "staging", args(nil))
	want := rpc.ContractParams{Symbol: "SYNTHB", SecType: "OPT", Expiry: "20300118", Strike: 100, Right: "C"}
	later := want
	later.Expiry, later.Strike = "20300621", 105
	if p := conn.asked; !p.Stage || p.Action != "BUY" || p.Quantity != 2 || p.LimitPrice == nil || *p.LimitPrice != 1.45 || p.Contract.SecType != "BAG" || p.Roll == nil || p.Roll.Sell != want || p.Roll.Buy != later {
		t.Fatalf("review asked for = %+v", p)
	}
	if code == 0 || conn.staged || !strings.Contains(stderr.String(), "Nothing was staged") {
		t.Fatalf("a daemon without rolls: exit %d, staged %v, stderr %q", code, conn.staged, stderr.String())
	}
}

// rollCall is a daemon that does not know rolls: it reviews the order and
// says nothing of one.
type rollCall struct {
	stagingCalls
	asked  rpc.OrderPreviewParams
	staged bool
}

func (c *rollCall) Call(_ context.Context, method string, params, out any) error {
	if method == rpc.MethodOrderStage {
		c.staged = true
	}
	raw, _ := json.Marshal(params)
	_ = json.Unmarshal(raw, &c.asked)
	*out.(*rpc.OrderPreviewResult) = rpc.OrderPreviewResult{SubmitEligible: true, PreviewTokenScope: rpc.OrderTokenScopeStage}
	return nil
}
