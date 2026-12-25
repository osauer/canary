// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"os"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

// The agreement tests store thousands of events one by one in throwaway
// databases; corestore's own suite proves durability.
func TestMain(m *testing.M) {
	corestore.SetTestFastSync(true)
	os.Exit(m.Run())
}
