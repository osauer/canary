// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/dial"
	"github.com/osauer/canary/v5/internal/rpc"
)

// `canary order --help` prints the command's help rather than failing as an
// unknown subcommand.
func TestRunOrderHelpPrintsUsage(t *testing.T) {
	t.Parallel()
	for _, arg := range []string{"--help", "-h", "help"} {
		var out, errb bytes.Buffer
		if code := Run(context.Background(), &Env{Stdout: &out, Stderr: &errb}, "order", []string{arg}); code != 0 || !strings.HasPrefix(out.String(), "canary order — ") {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", arg, code, out.String(), errb.String())
		}
	}
}

func TestRenderOrderPreviewShowsTokenAndSubmitEligibility(t *testing.T) {
	t.Parallel()
	var stdout bytes.Buffer
	env := &Env{Stdout: &stdout, Stderr: &bytes.Buffer{}}

	renderOrderPreviewText(env, &rpc.OrderPreviewResult{
		PreviewToken:          "ibkrp1.body.sig",
		PreviewTokenID:        "tok_123",
		PreviewTokenExpiresAt: time.Date(2026, 5, 30, 9, 30, 0, 0, time.UTC),
		TokenMinted:           true,
		SubmitEligible:        false,
		Executable:            false,
		Mode:                  "paper",
		Account:               "DU1234567",
		Endpoint:              "127.0.0.1:4002",
		ClientID:              31,
		Draft: rpc.OrderDraft{
			Action:     rpc.OrderActionBuy,
			Contract:   rpc.ContractParams{Symbol: "AAPL"},
			Quantity:   10,
			OrderType:  rpc.OrderTypeLMT,
			LimitPrice: 100.12,
			TIF:        rpc.OrderTIFDay,
			Strategy:   rpc.OrderStrategyPatientLimit,
		},
		Quote: rpc.OrderQuoteSnapshot{
			Symbol:       "AAPL",
			DataType:     rpc.MarketDataLive,
			QuoteQuality: "firm",
		},
		Position:         rpc.OrderPositionImpact{Before: 0, After: 10, Effect: rpc.OrderPositionEffectOpen},
		Notional:         1001.20,
		NotionalCurrency: "USD",
		NotionalBase:     921.10,
		BaseCurrency:     "EUR",
		WhatIf: rpc.OrderWhatIfResult{
			Status:            rpc.OrderWhatIfStatusUnavailable,
			RequiredForSubmit: true,
		},
	})

	got := stdout.String()
	for _, want := range []string{
		"Token minted   true",
		"NOT ELIGIBLE TO SUBMIT",
		"No order submitted.",
		"Submit eligible\n               false",
		"Broker preflight\n               unavailable · required before submission",
		"Token ID       tok_123",
		"Notional       1,001.20 USD",
		"Notional (base)\n               921.10 EUR",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("order preview missing %q:\n%s", want, got)
		}
	}
}

func TestPreviewCLIOrderTypeAndTrailDraftSummary(t *testing.T) {
	t.Parallel()
	got, err := previewCLIOrderType("", true, true)
	if err != nil {
		t.Fatalf("previewCLIOrderType: %v", err)
	}
	if got != rpc.OrderTypeTRAILLIMIT {
		t.Fatalf("default trail-limit order type = %q, want TRAIL LIMIT", got)
	}
	got, err = previewCLIOrderType("trail-limit", false, false)
	if err != nil {
		t.Fatalf("previewCLIOrderType trail-limit: %v", err)
	}
	if got != rpc.OrderTypeTRAILLIMIT {
		t.Fatalf("normalized trail-limit order type = %q, want TRAIL LIMIT", got)
	}
	if _, err := previewCLIOrderType("LMT", true, false); err == nil || !strings.Contains(err.Error(), "cannot include trail") {
		t.Fatalf("previewCLIOrderType LMT+trail err = %v, want contradiction", err)
	}

	pct, offset := 2.0, 0.05
	summary := formatOrderDraftSummary(rpc.OrderDraft{
		Action:    rpc.OrderActionSell,
		Contract:  rpc.ContractParams{Symbol: "SPY"},
		Quantity:  10,
		OrderType: rpc.OrderTypeTRAILLIMIT,
		TIF:       rpc.OrderTIFDay,
		Trail: &rpc.OrderTrailSpec{
			TrailingPercent:  &pct,
			InitialStopPrice: 98,
			LimitOffset:      &offset,
		},
	})
	for _, want := range []string{"SELL 10 SPY TRAIL LIMIT", "trail 2%", "stop 98.0000", "limit_offset 0.0500"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("draft summary %q missing %q", summary, want)
		}
	}
}

func TestHoistFlagsKeepsReplaceOrderValue(t *testing.T) {
	t.Parallel()
	got := hoistFlagsForCommand("order", []string{"preview", "--replace-order", "6", "--market", "de", "buy", "MBG", "1"})
	want := []string{"--replace-order", "6", "--market", "de", "preview", "buy", "MBG", "1"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("hoistFlags = %#v, want %#v", got, want)
	}
}

func TestHoistFlagsCommandScopedAndTerminator(t *testing.T) {
	t.Parallel()
	// --days is a bool on `edge` and a value flag on `calendar`.
	gotEdge := hoistFlagsForCommand("edge", []string{"levels", "--days", "extra"})
	wantEdge := []string{"--days", "levels", "extra"}
	if strings.Join(gotEdge, "\x00") != strings.Join(wantEdge, "\x00") {
		t.Fatalf("edge hoistFlags = %#v, want %#v", gotEdge, wantEdge)
	}

	gotCal := hoistFlagsForCommand("calendar", []string{"--days", "14", "extra"})
	wantCal := []string{"--days", "14", "extra"}
	if strings.Join(gotCal, "\x00") != strings.Join(wantCal, "\x00") {
		t.Fatalf("calendar hoistFlags = %#v, want %#v", gotCal, wantCal)
	}

	// `--` stops flag hoisting so trailing tokens stay untouched.
	gotTerm := hoistFlagsForCommand("order", []string{"preview", "--", "--json", "AAPL"})
	wantTerm := []string{"preview", "--", "--json", "AAPL"}
	if strings.Join(gotTerm, "\x00") != strings.Join(wantTerm, "\x00") {
		t.Fatalf("terminator hoistFlags = %#v, want %#v", gotTerm, wantTerm)
	}
}

// A flag's value stays with its flag, and a bool flag does not swallow the
// action after it, both when the flags move forward and when the command then
// looks for its action. --days is a bool on edge and takes a value on calendar.
func TestActionIsFoundBesideTheCommandsOwnFlags(t *testing.T) {
	t.Parallel()
	args := hoistFlagsForCommand("edge", []string{"levels", "--days"})
	if rest, ok := edgeSubaction(args, "levels"); !ok || !slices.Equal(rest, []string{"--days"}) {
		t.Errorf("edge levels --days: action found=%v rest=%q", ok, rest)
	}
	args = hoistFlagsForCommand("edge", []string{"--from", "levels"})
	if _, ok := edgeSubaction(args, "levels"); ok {
		t.Error("edge --from levels: the flag's value was read as the action")
	}
	got := hoistFlagsForCommand("policy", []string{"ensure", "--dry-run", "--socket", "/run/canary.sock"})
	if want := []string{"--dry-run", "--socket", "/run/canary.sock", "ensure"}; !slices.Equal(got, want) {
		t.Errorf("policy ensure --socket: %q, want %q", got, want)
	}
}

func TestRunOrderPreviewForwardsTriggerAndRouteFields(t *testing.T) {
	t.Parallel()
	conn, calls := startOrderPreviewFakeConn(t, rpc.OrderPreviewResult{PreviewTokenID: "tok", TokenMinted: true})
	defer conn.Close()

	var stdout, stderr bytes.Buffer
	env := &Env{Stdout: &stdout, Stderr: &stderr, Conn: conn}
	code := Run(context.Background(), env, "order", []string{
		"preview", "sell", "AAPL", "1",
		"--order-type", "TRAIL",
		"--trail-percent", "2",
		"--trigger-method", "4",
		"--exchange", "SMART",
		"--primary", "NASDAQ",
		"--currency", "USD",
		"--replace-order", "ibkr-123",
		"--json",
	})
	if code != 0 {
		t.Fatalf("order preview exit=%d stderr=%s", code, stderr.String())
	}
	call := <-calls
	if call.method != rpc.MethodOrderPreview {
		t.Fatalf("method = %s, want %s", call.method, rpc.MethodOrderPreview)
	}
	p := call.params
	if p.TriggerMethod != 4 || p.ReplaceID != "ibkr-123" {
		t.Fatalf("params trigger/replace = %d/%q, want 4/ibkr-123", p.TriggerMethod, p.ReplaceID)
	}
	if p.Contract.Exchange != "SMART" || p.Contract.PrimaryExch != "NASDAQ" || p.Contract.Currency != "USD" {
		t.Fatalf("contract route = %+v, want SMART/NASDAQ/USD", p.Contract)
	}
}

func TestRunOrderPreviewPreservesAdaptiveThroughRPC(t *testing.T) {
	conn, calls := startOrderPreviewFakeConn(t, rpc.OrderPreviewResult{})
	defer conn.Close()
	var output bytes.Buffer
	if code := Run(t.Context(), &Env{Conn: conn, Stdout: &output, Stderr: &output}, "order", []string{"preview", "buy", "SYN", "2", "--limit", "25", "--adaptive-priority", "Normal", "--json"}); code != 0 {
		t.Fatalf("preview: %s", &output)
	}
	if p := (<-calls).params; p.AdaptivePriority != "Normal" || p.Quantity != 2 || p.LimitPrice == nil || *p.LimitPrice != 25 {
		t.Fatalf("RPC lost reviewed algorithm or limit: %+v", p)
	}
}

func TestRunOrderPreviewRejectsInvalidTriggerMethodBeforeDial(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	env := &Env{Stdout: &stdout, Stderr: &stderr}
	code := runOrderPreview(context.Background(), env, []string{"--trigger-method", "9", "buy", "AAPL", "1"})
	if code != 1 {
		t.Fatalf("order preview exit=%d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "trigger method") {
		t.Fatalf("stderr missing trigger method error: %s", stderr.String())
	}
}

type orderPreviewCall struct {
	method string
	params rpc.OrderPreviewParams
}

func startOrderPreviewFakeConn(t *testing.T, result rpc.OrderPreviewResult) (*dial.Conn, <-chan orderPreviewCall) {
	t.Helper()
	socketPath := filepath.Join("/tmp", fmt.Sprintf("ibkr-cli-order-preview-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(socketPath) })
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen fake daemon: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	calls := make(chan orderPreviewCall, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		var req rpc.Request
		if err := json.NewDecoder(c).Decode(&req); err != nil {
			return
		}
		var params rpc.OrderPreviewParams
		_ = json.Unmarshal(req.Params, &params)
		calls <- orderPreviewCall{method: req.Method, params: params}
		raw, _ := json.Marshal(result)
		_ = json.NewEncoder(c).Encode(rpc.Response{ID: req.ID, Ok: true, Result: raw})
	}()

	conn, err := dial.Connect(socketPath)
	if err != nil {
		t.Fatalf("connect fake daemon: %v", err)
	}
	return conn, calls
}
