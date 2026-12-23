// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canaryrpc_test

import (
	"fmt"

	"github.com/osauer/canary/v5/pkg/canaryrpc"
)

// An item of a Desk execution names exactly one source, a proposal or an
// addition; Validate refuses one that names neither before it is sent.
func ExampleDeskExecutionItem_Validate() {
	item := canaryrpc.DeskExecutionItem{RequestID: "r-1", EpisodeID: "e-1"}
	fmt.Println(item.Validate())
	// Output: desk execution item r-1 needs exactly one source
}
