// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/rpc"
)

type setupCLIConn struct {
	method   string
	params   rpc.SetupEvaluateParams
	options  rpc.SetupOptionsParams
	coverage rpc.SetupCoverageParams
	markout  rpc.SetupMarkoutsParams
}

func (c *setupCLIConn) Call(_ context.Context, method string, params, out any) error {
	c.method = method
	if method == rpc.MethodSetupsMarkouts {
		c.markout = params.(rpc.SetupMarkoutsParams)
		*out.(*rpc.SetupMarkoutsResult) = rpc.SetupMarkoutsResult{Version: 1, Kind: rpc.SetupMarkoutsKind}
		return nil
	}
	if method == rpc.MethodSetupsCoverage {
		c.coverage = params.(rpc.SetupCoverageParams)
		*out.(*rpc.SetupCoverageResult) = rpc.SetupCoverageResult{Version: 1, SessionDate: c.coverage.Session, Sessions: []string{}, Contracts: []rpc.SetupCoverageContract{}}
		return nil
	}
	if method == rpc.MethodSetupsOptions {
		c.options = params.(rpc.SetupOptionsParams)
		*out.(*rpc.SetupOptionsResult) = rpc.SetupOptionsResult{Version: 1, Underlying: c.options.Underlying, Expiries: []rpc.SetupOptionExpiry{}, Calls: []rpc.SetupOptionCall{}}
		return nil
	}
	c.params = params.(rpc.SetupEvaluateParams)
	*out.(*rpc.SetupResult) = rpc.SetupResult{State: "unavailable", Spec: c.params.Spec, Contract: c.params.Contract}
	return nil
}

func TestSetupOptionsCLIUsesFixedReadOnlyMethodAndExactTuple(t *testing.T) {
	// The command refuses an expiry before today on the wall clock, so the
	// accepted expiry is a year after the test runs, not a fixed date.
	expiry := time.Now().AddDate(1, 0, 0).Format("20060102")
	for _, args := range [][]string{
		{"options", "--symbol", "SYNTH", "--con-id", "17", "--json"},
		{"options", "--symbol", "SYNTH", "--con-id", "17", "--expiry", expiry, "--json"},
		{"options", "--symbol", "SYNTH", "--con-id", "17", "--expiry", expiry, "--strike", "100", "--json"},
	} {
		var stdout, stderr bytes.Buffer
		c := &setupCLIConn{}
		env := &Env{Stdout: &stdout, Stderr: &stderr, Conn: c}
		if code := Run(t.Context(), env, "setups", args); code != 0 {
			t.Fatal(code, stderr.String())
		}
		if c.method != rpc.MethodSetupsOptions || c.options.Underlying.ConID != 17 || !strings.Contains(stdout.String(), `"expiries": []`) || !strings.Contains(stdout.String(), `"calls": []`) {
			t.Fatal(c, stdout.String())
		}
		if len(args) > 9 && (c.options.Strike == nil || *c.options.Strike != 100) {
			t.Fatal("selected strike lost", c.options)
		}
	}
	for _, args := range [][]string{
		{"options", "--symbol", "SYNTH"},
		{"options", "--symbol", "SYNTH", "--con-id", "17", "--strike", "100"},
		{"options", "--symbol", "SYNTH", "--con-id", "17", "--expiry", "20000101"},
		{"options", "--symbol", "SYNTH", "--con-id", "17", "--expiry", expiry, "--strike", "NaN"},
	} {
		c := &setupCLIConn{}
		env := &Env{Stdout: new(bytes.Buffer), Stderr: new(bytes.Buffer), Conn: c}
		if Run(t.Context(), env, "setups", args) == 0 || c.method != "" {
			t.Fatal("invalid tuple reached daemon", args)
		}
	}
}
func (*setupCLIConn) Stream(context.Context, string, any, func(json.RawMessage) error) error {
	return nil
}

func TestSetupsCLIForwardsExactContractAndStrictSpec(t *testing.T) {
	var stdout, stderr bytes.Buffer
	c := &setupCLIConn{}
	env := &Env{Stdout: &stdout, Stderr: &stderr, Stdin: strings.NewReader(`{"revision":"synthetic-v1"}`), Conn: c}
	if code := Run(t.Context(), env, "setups", []string{"evaluate", "--spec", "-", "--symbol", "SYNTH", "--con-id", "17", "--json"}); code != 0 {
		t.Fatal(code, stderr.String())
	}
	if c.method != rpc.MethodSetupsEvaluate || c.params.Contract.ConID != 17 || c.params.Spec.SpikeMultiple != 3 {
		t.Fatal(c)
	}
	for _, bad := range []string{`{"revision":"v1","expression":"true"}`, `{"revision":"v1"} {}`, strings.Repeat(" ", 16385)} {
		c.method = ""
		env.Stdin = strings.NewReader(bad)
		if Run(t.Context(), env, "setups", []string{"evaluate", "--spec", "-", "--symbol", "SYNTH"}) == 0 || c.method != "" {
			t.Fatal("invalid spec reached daemon")
		}
	}
}

func TestSetupMarkoutsCLIIsAReadOnlyEntryDiagnostic(t *testing.T) {
	var stdout, stderr bytes.Buffer
	c := &setupCLIConn{}
	env := &Env{Stdout: &stdout, Stderr: &stderr, Conn: c}
	args := []string{"markouts", "--json", "--order-ref", " ref-1 ", "--since", "2026-10-01", "--symbol", "synx"}
	if code := Run(t.Context(), env, "setups", args); code != 0 {
		t.Fatal(code, stderr.String())
	}
	if c.method != rpc.MethodSetupsMarkouts || c.markout != (rpc.SetupMarkoutsParams{OrderRef: "ref-1", Since: "2026-10-01", Symbol: "SYNX"}) {
		t.Fatalf("markouts call = %+v", c)
	}
	if !strings.Contains(stdout.String(), `"kind": "entry_diagnostic"`) || !strings.Contains(stdout.String(), `"targets": []`) {
		t.Fatal(stdout.String())
	}
	for _, args := range [][]string{
		{"markouts", "--since", "2026-13-01"},
		{"markouts", "--con-id", "17"},
		{"markouts", "--expiry", "20351120"},
		{"markouts", "--session", "2026-09-30"},
		{"coverage", "--json", "--order-ref", "ref-1"},
		{"evaluate", "--spec", "-", "--symbol", "SYNX", "--order-ref", "ref-1"},
	} {
		c := &setupCLIConn{}
		env := &Env{Stdout: new(bytes.Buffer), Stderr: new(bytes.Buffer), Conn: c, Stdin: strings.NewReader(`{"revision":"r1"}`)}
		if Run(t.Context(), env, "setups", args) == 0 || c.method != "" {
			t.Fatal("invalid markout read reached daemon", args)
		}
	}
}

func TestSetupCoverageCLIForwardsOnlyItsFilters(t *testing.T) {
	var stdout, stderr bytes.Buffer
	c := &setupCLIConn{}
	env := &Env{Stdout: &stdout, Stderr: &stderr, Conn: c}
	if code := Run(t.Context(), env, "setups", []string{"coverage", "--json", "--session", "2026-09-30", "--symbol", "aaa"}); code != 0 {
		t.Fatal(code, stderr.String())
	}
	if c.method != rpc.MethodSetupsCoverage || c.coverage != (rpc.SetupCoverageParams{Session: "2026-09-30", Symbol: "AAA"}) || !strings.Contains(stdout.String(), `"contracts": []`) {
		t.Fatal(c, stdout.String())
	}
	for _, args := range [][]string{
		{"coverage", "--session", "2026-9-30"},
		{"coverage", "--symbol", "AAA,BBB"},
		{"coverage", "--con-id", "17"},
		{"coverage", "--at", "2026-09-30T10:20:00-04:00"},
		{"evaluate", "--spec", "-", "--symbol", "AAA", "--session", "2026-09-30"},
		{"options", "--symbol", "AAA", "--con-id", "17", "--session", "2026-09-30"},
	} {
		c := &setupCLIConn{}
		env := &Env{Stdout: new(bytes.Buffer), Stderr: new(bytes.Buffer), Stdin: strings.NewReader(`{"revision":"v1"}`), Conn: c}
		if Run(t.Context(), env, "setups", args) == 0 || c.method != "" {
			t.Fatal("invalid coverage request reached daemon", args)
		}
	}
}
