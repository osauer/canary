// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import "github.com/osauer/canary/v5/internal/rpc"

// Short forms of production entry points that only tests call. They live
// here so the shipped package holds nothing production cannot reach.

// renderEdgeText projects the typed Edge result in the desk layout shared
// with brief and stress: a title line, the headline, then labelled
// sections separated by blank lines. Money goes through the house
// formatter everywhere, including the headline, which is composed here from
// the typed pattern the daemon selected. The daemon's own prose headline is
// shown only when no pattern is selected, because that text explains a gate
// and carries no amounts.
func renderEdgeText(env *Env, result rpc.EdgeResult) {
	renderEdgeView(env, result, false, rpc.MaxEdgeOptionResults)
}
