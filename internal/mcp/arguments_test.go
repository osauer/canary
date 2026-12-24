// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/dial"
	"github.com/osauer/canary/v5/internal/rpc"
)

// recordingDaemon answers order.preview with a stageable review and refuses
// everything else, and records the method of every request.
type recordingDaemon struct {
	socket string
	mu     sync.Mutex
	calls  []string
}

func (d *recordingDaemon) methods() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.calls)
}

func (d *recordingDaemon) connect(t *testing.T) *dial.Conn {
	t.Helper()
	conn, err := dial.Connect(d.socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func startRecordingDaemon(t *testing.T) *recordingDaemon {
	t.Helper()
	dir, err := os.MkdirTemp("", "canary-args")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d := &recordingDaemon{socket: filepath.Join(dir, "d.sock")}
	ln, err := net.Listen("unix", d.socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	review, err := json.Marshal(rpc.OrderPreviewResult{SubmitEligible: true, PreviewTokenScope: rpc.OrderTokenScopeStage, PreviewToken: "t"})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				lines := bufio.NewScanner(c)
				lines.Buffer(nil, 1<<20)
				for lines.Scan() {
					var req struct {
						Method string `json:"method"`
					}
					_ = json.Unmarshal(lines.Bytes(), &req)
					d.mu.Lock()
					d.calls = append(d.calls, req.Method)
					d.mu.Unlock()
					resp := rpc.Response{Error: &rpc.Error{Code: "reached", Message: "the daemon was called"}}
					if req.Method == rpc.MethodOrderPreview {
						resp = rpc.Response{Ok: true, Result: review}
					}
					raw, _ := json.Marshal(resp)
					_, _ = c.Write(append(raw, '\n'))
				}
			}()
		}
	}()
	return d
}

// A misspelt or invented argument must never be dropped: dropping
// "reviewOnly" stages an order the caller asked only to review.
func TestStagingRefusesUnknownArguments(t *testing.T) {
	daemon := startRecordingDaemon(t)
	tool, ok := lookupTool("canary_staging_order")
	if !ok {
		t.Fatal("no canary_staging_order")
	}
	for name, value := range map[string]string{
		"reviewOnly": "true", "Review_Only": "true", "dry_run": "true", "tif": `"GTC"`, "stop_price": "90",
	} {
		args := fmt.Sprintf(`{"action":"buy","symbol":"SYNA","quantity":1,"limit_price":100,%q:%s}`, name, value)
		_, err := tool.Handler(t.Context(), daemon.connect(t), json.RawMessage(args))
		if err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "review_only") {
			t.Errorf("%s: err = %v, want a refusal naming it and the accepted arguments", name, err)
		}
	}
	if calls := daemon.methods(); len(calls) != 0 {
		t.Fatalf("a refused call reached the daemon: %v", calls)
	}
	// Through the server: the refusal is a tool error the model reads, and it
	// comes before any daemon connection is opened.
	dialled := false
	s := NewServer(nil, "test")
	s.SetContextDialer(func(context.Context) (*dial.Conn, error) {
		dialled = true
		return nil, errors.New("dialled")
	})
	var out bytes.Buffer
	line := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"canary_staging_order","arguments":{"action":"buy","symbol":"SYNA","quantity":1,"limit_price":100,"reviewOnly":true}}}` + "\n"
	if err := s.ServeWithOptions(t.Context(), &oneLineThenWait{Reader: strings.NewReader(line), done: t.Context().Done()}, &out, ServeOptions{IdleTimeout: 50 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	if dialled || !strings.Contains(out.String(), `"isError":true`) || !strings.Contains(out.String(), "reviewOnly") {
		t.Fatalf("dialled = %t, answer = %s", dialled, out.String())
	}
}

// Every tool refuses an argument its schema does not list, whether or not its
// handler reads arguments, and reaches its daemon method with each one the
// schema documents.
func TestEveryToolTakesExactlyItsDocumentedArguments(t *testing.T) {
	daemon := startRecordingDaemon(t)
	for _, tool := range Tools {
		t.Run(tool.Name, func(t *testing.T) {
			var schema sampleSchema
			if err := json.Unmarshal(tool.JSONSchema, &schema); err != nil {
				t.Fatal(err)
			}
			requireClosed(t, tool.Name, tool.JSONSchema)
			handlers := map[string]toolHandler{"handler": tool.Handler}
			if tool.Program != nil {
				handlers["program"] = tool.Program
			}
			for kind, handler := range handlers {
				before := len(daemon.methods())
				_, err := handler(t.Context(), daemon.connect(t), json.RawMessage(`{"no_such_argument":1}`))
				if err == nil || !strings.Contains(err.Error(), "no_such_argument") {
					t.Fatalf("%s: err = %v, want the unknown argument refused by name", kind, err)
				}
				for name := range schema.Properties {
					if !strings.Contains(err.Error(), name) {
						t.Errorf("%s: the refusal does not name the accepted argument %q: %v", kind, name, err)
					}
				}
				if after := daemon.methods(); len(after) != before {
					t.Fatalf("%s: the refused call reached the daemon: %v", kind, after[before:])
				}
				if tool.Name == reportingSetupTool.Name {
					// Its accepted call opens a browser window.
					continue
				}
				for name, prop := range schema.Properties {
					args, _ := json.Marshal(map[string]any{name: prop.sample()})
					// A missing companion argument or an out-of-range sample may
					// still be refused; the argument itself must be known.
					_, err := handler(t.Context(), daemon.connect(t), args)
					if err != nil && strings.Contains(err.Error(), "unknown") {
						t.Errorf("%s: documented argument %s is refused: %v", kind, name, err)
					}
				}
			}
		})
	}
}

// Desk names a chart's contract with the fields an earlier answer gave it.
func TestHistoryContractTakesTheFieldsAnAnswerCarries(t *testing.T) {
	daemon := startRecordingDaemon(t)
	tool, _ := lookupTool("canary_market_history")
	args := `{"range":"1D","contract":{"con_id":9001,"symbol":"SYNA","sec_type":"OPT","market":"us","exchange":"SMART","primary_exchange":"NYSE","currency":"USD","local_symbol":"S","trading_class":"S","expiry":"20300118","strike":100,"right":"C","multiplier":100,"min_tick":0.01}}`
	_, err := tool.Handler(t.Context(), daemon.connect(t), json.RawMessage(args))
	if refused, ok := errors.AsType[*rpc.Error](err); !ok || refused.Code != "reached" {
		t.Fatalf("err = %v, want the call to reach the daemon", err)
	}
	_, err = tool.Handler(t.Context(), daemon.connect(t), json.RawMessage(`{"range":"1D","contract":{"symbol":"SYNA","secType":"STK"}}`))
	if err == nil || !strings.Contains(err.Error(), "contract.secType") {
		t.Fatalf("err = %v, want the nested argument named", err)
	}
}

// Protocol metadata sits beside arguments, in params; it is not an argument.
func TestCallMetadataIsNotAnArgument(t *testing.T) {
	daemon := startRecordingDaemon(t)
	s := NewServer(nil, "test")
	s.SetContextDialer(func(context.Context) (*dial.Conn, error) { return dial.Connect(daemon.socket) })
	var out bytes.Buffer
	line := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"canary_settings","arguments":{},"_meta":{"progressToken":1}}}` + "\n"
	if err := s.ServeWithOptions(t.Context(), &oneLineThenWait{Reader: strings.NewReader(line), done: t.Context().Done()}, &out, ServeOptions{IdleTimeout: 50 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	if calls := daemon.methods(); !slices.Equal(calls, []string{rpc.MethodSettingsGet}) {
		t.Fatalf("calls = %v, answer = %s", calls, out.String())
	}
}

// oneLineThenWait keeps standard input open after its text, as a host does.
type oneLineThenWait struct {
	*strings.Reader
	done <-chan struct{}
}

func (r *oneLineThenWait) Read(p []byte) (int, error) {
	if r.Len() == 0 {
		<-r.done
	}
	return r.Reader.Read(p)
}

type sampleSchema struct {
	Type       any                     `json:"type"`
	Enum       []any                   `json:"enum"`
	Items      *sampleSchema           `json:"items"`
	Properties map[string]sampleSchema `json:"properties"`
}

func (s sampleSchema) sample() any {
	if len(s.Enum) > 0 {
		return s.Enum[0]
	}
	switch s.Type {
	case "string":
		return "2030-01-18"
	case "integer", "number":
		return 1
	case "boolean":
		return true
	case "array":
		return []any{s.Items.sample()}
	case "object":
		out := map[string]any{}
		for name, prop := range s.Properties {
			out[name] = prop.sample()
		}
		return out
	}
	return nil
}

// requireClosed holds every object in a tool's schema to the names it lists.
func requireClosed(t *testing.T, path string, raw json.RawMessage) {
	t.Helper()
	var node struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Additional *bool                      `json:"additionalProperties"`
	}
	if json.Unmarshal(raw, &node) != nil || node.Properties == nil {
		return
	}
	if node.Additional == nil || *node.Additional {
		t.Errorf("%s: the schema admits arguments it does not list", path)
	}
	for name, prop := range node.Properties {
		requireClosed(t, path+"."+name, prop)
	}
}
