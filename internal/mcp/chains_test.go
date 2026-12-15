// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mcp

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/osauer/canary/v3/internal/cli"
	"github.com/osauer/canary/v3/internal/dial"
	"github.com/osauer/canary/v3/internal/rpc"
)

// paramsDaemon answers every request with result and hands the requests to
// the test.
func paramsDaemon(t *testing.T, result string) (*dial.Conn, <-chan rpc.Request) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "canary-chains-mcp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "rpc.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	calls := make(chan rpc.Request, 16)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		dec, enc := json.NewDecoder(c), json.NewEncoder(c)
		for {
			var req rpc.Request
			if dec.Decode(&req) != nil {
				return
			}
			calls <- req
			if enc.Encode(rpc.Response{ID: req.ID, Ok: true, Result: json.RawMessage(result)}) != nil {
				return
			}
		}
	}()
	conn, err := dial.Connect(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, calls
}

func readOnlyTool(t *testing.T, name, method string) Tool {
	t.Helper()
	tool, ok := lookupTool(name)
	if !ok || tool.ReadOnlyHint == nil || !*tool.ReadOnlyHint || !slices.Equal(tool.RPCMethods, []string{method}) {
		t.Fatalf("%s is not a read-only tool of %s: %+v", name, method, tool)
	}
	return tool
}

func TestAddSearchToolSearchesListingsOnly(t *testing.T) {
	tool := readOnlyTool(t, "canary_add_search", rpc.MethodAddSearch)
	conn, calls := paramsDaemon(t, `{"query":"synthetic a","listings":[],"truncated":false}`)
	if _, err := tool.Handler(t.Context(), conn, json.RawMessage(`{"query":"synthetic a"}`)); err != nil {
		t.Fatal(err)
	}
	req := <-calls
	var p rpc.AddSearchParams
	if err := json.Unmarshal(req.Params, &p); err != nil || req.Method != rpc.MethodAddSearch || p.Pattern != "synthetic a" {
		t.Fatalf("call %+v %+v %v", req, p, err)
	}
	for _, args := range []string{`{}`, `{"query":"SYNA","sec_type":"OPT"}`, `{"pattern":"SYNA"}`} {
		if _, err := tool.Handler(t.Context(), nil, json.RawMessage(args)); err == nil {
			t.Fatalf("accepted %s", args)
		}
	}
}

// Expiries read IV by default; a model turns it off explicitly.
func TestChainsExpiriesToolReadsIVByDefault(t *testing.T) {
	tool := readOnlyTool(t, "canary_chains_expiries", rpc.MethodChainExpiries)
	conn, calls := paramsDaemon(t, `{"symbol":"SYNA","expiries":[],"as_of":"2030-01-02T15:04:05Z"}`)
	for _, tc := range []struct {
		args   string
		withIV bool
	}{
		{`{"symbol":"syna"}`, true},
		{`{"symbol":"SYNA","with_iv":false,"min_dte":7,"max_dte":60,"target_dte":30,"all_expiries":true,"require_live_iv":true}`, false},
	} {
		if _, err := tool.Handler(t.Context(), conn, json.RawMessage(tc.args)); err != nil {
			t.Fatal(err)
		}
		req := <-calls
		var p rpc.ChainExpiriesParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			t.Fatal(err)
		}
		if p.Symbol != "SYNA" || p.WithIV != tc.withIV {
			t.Fatalf("%s sent %+v", tc.args, p)
		}
		if !tc.withIV && (p.MinDTE != 7 || p.MaxDTE != 60 || p.TargetDTE != 30 || !p.AllExpiries || !p.RequireLiveIV) {
			t.Fatalf("%s lost a filter: %+v", tc.args, p)
		}
	}
	for _, args := range []string{`{}`, `{"symbol":"SYNA","withiv":true}`} {
		if _, err := tool.Handler(t.Context(), nil, json.RawMessage(args)); err == nil {
			t.Fatalf("accepted %s", args)
		}
	}
}

// The live chain read sends one expiry, a bounded width and the centre, and
// gives the model back an expiry it can pass straight to an option order.
func TestChainsLiveToolRequestsABoundedWindow(t *testing.T) {
	tool := readOnlyTool(t, "canary_chains_live", rpc.MethodChainFetch)
	conn, calls := paramsDaemon(t, `{"symbol":"SYNA","trading_class":"SYNA","spot":50,"expiry":"2030-01-18","dte":30,"data_type":"live","strikes":[],"as_of":"2030-01-02T15:04:05Z"}`)
	for _, tc := range []struct {
		args string
		want rpc.ChainFetchParams
	}{
		{`{"symbol":"syna","expiry":"20300118"}`, rpc.ChainFetchParams{Symbol: "SYNA", Expiry: "2030-01-18", Width: chainsLiveDefaultWidth, Side: "both"}},
		{`{"symbol":"synx","expiry":"2030-01-18","width":0,"side":"puts","center_strike":45.5,"trading_class":"synw"}`, rpc.ChainFetchParams{Symbol: "SYNX", Expiry: "2030-01-18", Width: 0, Side: "puts", CenterStrike: 45.5, TradingClass: "SYNW"}},
	} {
		out, err := tool.Handler(t.Context(), conn, json.RawMessage(tc.args))
		if err != nil {
			t.Fatal(err)
		}
		req := <-calls
		var p rpc.ChainFetchParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			t.Fatal(err)
		}
		if p != tc.want {
			t.Fatalf("%s sent %+v, want %+v", tc.args, p, tc.want)
		}
		var res rpc.ChainResult
		if err := json.Unmarshal(out, &res); err != nil || res.Expiry != "2030-01-18" || res.TradingClass != "SYNA" {
			t.Fatalf("answer %s: %v", out, err)
		}
	}
	for _, args := range []string{
		`{"symbol":"SYNA"}`,
		`{"symbol":"SYNA","expiry":"18/01/2030"}`,
		`{"symbol":"SYNA","expiry":"2030-01-18","width":16}`,
		`{"symbol":"SYNA","expiry":"2030-01-18","width":-1}`,
		`{"symbol":"SYNA","expiry":"2030-01-18","center_strike":0}`,
		`{"symbol":"SYNA","expiry":"2030-01-18","strike":50}`,
	} {
		if _, err := tool.Handler(t.Context(), nil, json.RawMessage(args)); err == nil {
			t.Fatalf("accepted %s", args)
		}
	}
	for _, field := range []string{"`symbol`", "`expiry`", "`strike`", "`right`", "`trading_class`", "canary_staging_order"} {
		if !strings.Contains(tool.Description, field) {
			t.Errorf("description does not say to pass %s on to staging", field)
		}
	}
}

// A command MCP serves in part names the tools that serve it, those tools
// exist, and the command is not also recorded as CLI only.
func TestPartialCLINamesRealTools(t *testing.T) {
	commands := map[string]bool{}
	for _, c := range cli.Commands() {
		commands[c.Name] = true
	}
	for name, split := range PartialCLI {
		if !commands[name] {
			t.Errorf("PartialCLI names %q, which is not a CLI command", name)
		}
		if _, excluded := ExcludedCLI[name]; excluded {
			t.Errorf("%q is both partly served and CLI only", name)
		}
		found := 0
		for _, tool := range Tools {
			if strings.HasPrefix(tool.Name, "canary_"+name+"_") {
				found++
				if !strings.Contains(split, "`"+tool.Name+"`") {
					t.Errorf("PartialCLI[%q] does not name %s", name, tool.Name)
				}
			}
		}
		if found == 0 {
			t.Errorf("PartialCLI[%q] has no MCP tool", name)
		}
	}
}
