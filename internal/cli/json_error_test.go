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

type failingDaemonConn struct{ err error }

func (f failingDaemonConn) Call(context.Context, string, any, any) error { return f.err }
func (f failingDaemonConn) Stream(context.Context, string, any, func(json.RawMessage) error) error {
	return f.err
}

func TestFailEmitsJSONEnvelopeWhenJSONFlagIsSet(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	env := &Env{
		Stdout: &stdout,
		Stderr: &stderr,
		Conn:   failingDaemonConn{err: &rpc.Error{Code: rpc.CodeGatewayUnavailable, Message: "not connected"}},
	}
	code := Run(t.Context(), env, "account", []string{"--json"})
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if stdout.Len() != 0 {
		t.Fatalf("expected empty stdout on error, got %q", stdout.String())
	}
	var got jsonErrorEnvelope
	if err := json.Unmarshal(stderr.Bytes(), &got); err != nil {
		t.Fatalf("stderr is not valid JSON (%q): %v", stderr.String(), err)
	}
	if !strings.Contains(got.Error, "gateway_unavailable") {
		t.Fatalf("got.Error = %q, want gateway_unavailable", got.Error)
	}
	if got.Code != "gateway_unavailable" || got.Hint == "" {
		t.Fatalf("expected gateway_unavailable code and hint, got %+v", got)
	}

	// Without --json, stderr stays plain human-readable prose.
	stdout.Reset()
	stderr.Reset()
	code = Run(t.Context(), env, "account", nil)
	if code != 1 {
		t.Fatalf("plain exit code = %d, want 1", code)
	}
	if strings.HasPrefix(strings.TrimSpace(stderr.String()), "{") {
		t.Fatalf("plain mode unexpectedly emitted JSON: %q", stderr.String())
	}
}

func TestHasJSONFlagStopsAtTerminator(t *testing.T) {
	t.Parallel()
	if hasJSONFlag([]string{"--", "--json"}) {
		t.Fatal("flag after -- terminator must not enable jsonErrors")
	}
	if !hasJSONFlag([]string{"--json", "--", "arg"}) {
		t.Fatal("flag before -- terminator must enable jsonErrors")
	}
}
