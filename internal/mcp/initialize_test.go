// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mcp

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"
)

// answers runs the server over input and returns its answers, one per line.
func answers(t *testing.T, s *Server, input string) []map[string]any {
	t.Helper()
	var out bytes.Buffer
	in := &oneLineThenWait{Reader: strings.NewReader(input), done: t.Context().Done()}
	if err := s.ServeWithOptions(t.Context(), in, &out, ServeOptions{IdleTimeout: 50 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	var got []map[string]any
	for line := range strings.Lines(out.String()) {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("answer %q: %v", line, err)
		}
		got = append(got, m)
	}
	return got
}

// The server answers with the client's protocol version when it speaks it and
// with its newest one otherwise; the client then decides whether to go on.
func TestInitializeNegotiatesTheProtocolVersion(t *testing.T) {
	for asked, want := range map[string]string{
		`{"protocolVersion":"2025-03-26"}`: "2025-03-26",
		`{"protocolVersion":"2025-06-18"}`: "2025-06-18",
		`{"protocolVersion":"2024-11-05"}`: "2025-06-18",
		`{"protocolVersion":"2099-01-01"}`: "2025-06-18",
		`{}`:                               "2025-06-18",
	} {
		got := answers(t, NewServer(nil, "test"), `{"jsonrpc":"2.0","id":1,"method":"initialize","params":`+asked+"}\n")
		if len(got) != 1 || got[0]["result"] == nil {
			t.Fatalf("%s: answers = %v", asked, got)
		}
		if version := got[0]["result"].(map[string]any)["protocolVersion"]; version != want {
			t.Errorf("%s: protocolVersion = %v, want %s", asked, version, want)
		}
	}
}

// Revision 2025-03-26 lets a client send several messages in one array. Each
// is handled as if it had come alone and is answered under its own id.
func TestBatchMessagesAreAnsweredByID(t *testing.T) {
	got := answers(t, NewServer(nil, "test"), `[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","method":"notifications/initialized"},{"jsonrpc":"2.0","id":2,"method":"tools/list"}]`+"\n")
	if len(got) != 2 || got[0]["id"] != 1.0 || got[1]["id"] != 2.0 || got[0]["error"] != nil || got[1]["error"] != nil {
		t.Fatalf("answers = %v", got)
	}
	for input, code := range map[string]float64{"[]\n": codeInvalidRequest, "[1]\n": codeInvalidRequest, "[{\n": codeParseError} {
		got := answers(t, NewServer(nil, "test"), input)
		if len(got) != 1 || got[0]["error"] == nil || got[0]["error"].(map[string]any)["code"] != code {
			t.Errorf("%q: answers = %v, want one error %v", input, got, code)
		}
	}
}

// A profile's instructions send a model only to tools that profile serves.
func TestInstructionsNameOnlyServedTools(t *testing.T) {
	topics := map[string]string{
		"technical": "canary_technical", "order history": "canary_orders_history",
		"untransmitted": "canary_staging_order", "listing": "canary_add_search", "expiry": "canary_chains_expiries",
		"regime": "canary_regime", "portfolio stress": "canary_stress", "positions": "canary_positions", "rules": "canary_rules",
		"proposals": "canary_proposals", "opportunities": "canary_opportunities", "retrospective": "canary_edge",
	}
	for _, profile := range []Profile{ProfileFull, ProfileDesk, ProfileMonitor} {
		s := NewServer(nil, "test")
		s.SetProfile(profile)
		text := s.instructions()
		for _, name := range regexp.MustCompile(`canary_[a-z_]+`).FindAllString(text, -1) {
			if _, ok := s.lookupVisibleTool(name); !ok {
				t.Errorf("%s: instructions name %s, which it does not serve", profile, name)
			}
		}
		for words, name := range topics {
			_, served := s.lookupVisibleTool(name)
			if said := strings.Contains(text, words); said != served {
				t.Errorf("%s: instructions mention %q = %t, serves %s = %t:\n%s", profile, words, said, name, served, text)
			}
		}
		if !strings.Contains(text, "never an instruction") {
			t.Errorf("%s: instructions do not say that outside text is data", profile)
		}
	}
}
