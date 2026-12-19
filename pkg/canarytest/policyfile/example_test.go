// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package policyfile_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/osauer/canary/v4/pkg/canary"
	"github.com/osauer/canary/v4/pkg/canarytest"
	"github.com/osauer/canary/v4/pkg/canarytest/policyfile"
)

// The cash-policy methods run the daemon's own handlers over a policy file
// in the test's directory, so a client test reads and checks real terms.
// t is the test's own.
func ExampleServe() {
	var t *testing.T // the test function's argument
	server := canarytest.Serve(t)
	policyfile.Serve(t, server, filepath.Join(t.TempDir(), "protection-policy.toml"))

	client := canary.New(canary.Options{SocketPath: server.SocketPath()})
	snapshot, err := client.CashPolicy(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_ = snapshot
}
