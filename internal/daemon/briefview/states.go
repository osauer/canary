// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package briefview

import (
	"strings"

	"github.com/osauer/canary/v5/internal/rpc"
)

// OKState marks a row as fine and says what it shows.
func OKState(detail string) rpc.BriefRowState {
	if strings.TrimSpace(detail) == "" {
		detail = "available"
	}
	return rpc.BriefRowState{Status: rpc.BriefStatusOK, Detail: detail}
}

// AttentionState marks a row the reader must act on and says why.
func AttentionState(detail string) rpc.BriefRowState {
	if strings.TrimSpace(detail) == "" {
		detail = "needs attention"
	}
	return rpc.BriefRowState{Status: rpc.BriefStatusAttention, Detail: detail}
}

// DegradedState marks a row whose figures are incomplete and says how.
func DegradedState(detail string) rpc.BriefRowState {
	if strings.TrimSpace(detail) == "" {
		detail = "degraded"
	}
	return rpc.BriefRowState{Status: rpc.BriefStatusDegraded, Detail: detail}
}
