// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// Off for this broker is a result an AI host can read, never a tool error.
func TestNotApplicableIsATypedResult(t *testing.T) {
	if !notApplicable(fmt.Errorf("call: %w", &rpc.Error{Code: rpc.CodeNotApplicable, Message: "IBKR only"})) {
		t.Fatal("a wrapped not_applicable was not recognised")
	}
	if notApplicable(&rpc.Error{Code: rpc.CodeGatewayUnavailable}) || notApplicable(errors.New("broken")) {
		t.Fatal("another failure read as not_applicable")
	}
	var out map[string]string
	daemonSaid := &rpc.Error{Code: rpc.CodeNotApplicable, Message: "IBKR only: this daemon serves OpenD"}
	if err := json.Unmarshal(notApplicableResult("canary_edge", fmt.Errorf("call: %w", daemonSaid)), &out); err != nil {
		t.Fatal(err)
	}
	if out["status"] != "not_applicable" || out["tool"] != "canary_edge" || out["reason"] != daemonSaid.Message {
		t.Fatalf("result %v", out)
	}
}
