// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canarytest_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/osauer/canary/v5/pkg/canary"
	"github.com/osauer/canary/v5/pkg/canarytest"
)

// A test of a program built on the client serves the daemon methods it
// needs from a fake daemon on a temporary socket. t is the test's own.
func Example() {
	var t *testing.T // the test function's argument
	server := canarytest.Serve(t)
	server.Handle("status.health", canarytest.Result(map[string]any{"daemon_version": "v-test"}))

	client := canary.New(canary.Options{SocketPath: server.SocketPath()})
	out, err := client.Call(context.Background(), "canary_status", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = out
}
