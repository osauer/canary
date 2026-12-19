// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package futusim_test

import (
	"fmt"

	"github.com/osauer/canary/v4/pkg/futu/futusim"
)

// The default book is synthetic: its accounts and figures are made up and
// the same on every run.
func ExampleDefault() {
	book := futusim.Default()
	for _, account := range book.Accounts() {
		fmt.Println(account.ID, account.Env)
	}
	// Output:
	// 1000001 simulate
	// 1000002 real
}
