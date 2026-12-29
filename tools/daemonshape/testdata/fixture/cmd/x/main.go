// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// X is a stand-in command.
package main

import "github.com/osauer/canary/v5/pkg/ibkr"

func main() { new(ibkr.Connector).SaveChartCache() }
