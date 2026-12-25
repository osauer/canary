// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rulefacts

import (
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// Degraded reports whether any source is not in order.
func Degraded(health []rpc.SourceHealth) bool {
	for _, source := range health {
		if source.Status != rpc.SourceStatusOK {
			return true
		}
	}
	return false
}

// TapeHealth says whether the day's index move could be read; outside the
// regular session it is not due.
func TapeHealth(includeTape, sessionOpen, positionsHealthy bool, dayChange *float64, now time.Time) rpc.SourceHealth {
	switch {
	case !includeTape:
		return rpc.SourceHealth{Source: "tape", Status: "unavailable", Notes: []string{"canonical tape read was not requested"}}
	case !sessionOpen:
		return rpc.SourceHealth{
			Source: "tape", Status: rpc.SourceStatusOK, AsOf: now.UTC(), RefreshState: rpc.SourceRefreshNotDue,
			Notes: []string{"US equity tape rules are not due outside the live session"},
		}
	case !positionsHealthy:
		return rpc.SourceHealth{Source: "tape", Status: "unavailable", Notes: []string{"tape rules require a current scoped portfolio"}}
	case dayChange == nil:
		return rpc.SourceHealth{Source: "tape", Status: "unavailable", AsOf: now.UTC(), Notes: []string{"current SPY tape quote is unavailable"}}
	default:
		return rpc.SourceHealth{Source: "tape", Status: rpc.SourceStatusOK, AsOf: now.UTC()}
	}
}
