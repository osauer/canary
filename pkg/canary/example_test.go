// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canary_test

import (
	"fmt"

	"github.com/osauer/canary/v4/pkg/canary"
)

// The catalogue is the one canary mcp serves; a program finds a tool's
// name, hints and input schema in it without a daemon.
func ExampleLookup() {
	tool, ok := canary.Lookup("canary_status")
	fmt.Println(ok, tool.Name, tool.ReadOnly)
	// Output: true canary_status true
}
