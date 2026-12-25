// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package datafarms

import (
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Impaired lists the farms a reader must know about, as status shows them.
func Impaired(farms []ibkrlib.DataFarmStatus) []rpc.DataFarmHealth {
	out := make([]rpc.DataFarmHealth, 0, len(farms))
	for _, farm := range farms {
		if !NeedsAttention(farm.Status) {
			continue
		}
		out = append(out, rpc.DataFarmHealth{
			Name:    farm.Name,
			Type:    farm.Type,
			Status:  farm.Status,
			Code:    farm.Code,
			Message: farm.Message,
			AsOf:    farm.AsOf,
		})
	}
	return out
}

// Readiness is one service's state, with the message and the error that
// explain it.
type Readiness struct {
	Status      string
	message     string
	lastError   string
	lastErrorAt time.Time
}

// Subsystem renders a service's readiness as a row of status.
func Subsystem(name string, r Readiness) rpc.SubsystemHealth {
	status := strings.TrimSpace(r.Status)
	if status == "" {
		status = "ready"
	}
	return rpc.SubsystemHealth{
		Name:        name,
		Status:      status,
		Message:     r.message,
		LastError:   r.lastError,
		LastErrorAt: r.lastErrorAt,
	}
}

// MarketData reads the market-data farms. A quote seen a moment ago stands in
// for a notice that never came; impact says what the reader should expect to
// fail.
func MarketData(connected bool, farms []ibkrlib.DataFarmStatus, quoteWitnessCurrent bool, impact string) Readiness {
	return ofType(connected, farms, "market", "market-data", quoteWitnessCurrent, impact)
}

// Historical reads the historical-data farms.
func Historical(connected bool, farms []ibkrlib.DataFarmStatus) Readiness {
	readiness := ofType(connected, farms, "historical", "historical-data", false, "history and technical screens may time out")
	// TWS farm notices are informational, edge-triggered observations and may
	// not be replayed to a daemon that connects after the farm is healthy.
	// Missing positive notice evidence is therefore not impairment; explicit
	// historical-farm or TWS/server failures above remain authoritative.
	if readiness.Status == "degraded" && readiness.lastError == "" {
		return Readiness{Status: "ready"}
	}
	return readiness
}

// WithHistoryStall adds what no farm notice reports: a Gateway that
// accepts history requests and answers none. The farms have read healthy
// while the Mini's Gateway held every history query for hours.
func WithHistoryStall(readiness Readiness, since time.Time, stalled bool) Readiness {
	if !stalled || readiness.Status == "unavailable" {
		return readiness
	}
	return Readiness{
		Status:      "degraded",
		message:     "the Gateway has answered no historical data request since " + since.Format(time.TimeOnly) + "; recorded history is served and Canary probes every few minutes; restarting the Gateway has cleared this before",
		lastError:   "gateway_history_stalled",
		lastErrorAt: since,
	}
}

func ofType(connected bool, farms []ibkrlib.DataFarmStatus, farmType, label string, directWitness bool, impact string) Readiness {
	if !connected {
		return Readiness{Status: "unavailable"}
	}
	seenReady := false
	for _, farm := range farms {
		fType := strings.ToLower(strings.TrimSpace(farm.Type))
		status := strings.ToLower(strings.TrimSpace(farm.Status))
		if fType == "connectivity" && NeedsAttention(status) {
			return impairedBy("unavailable", farm, "TWS/server connectivity")
		}
		if fType != farmType {
			continue
		}
		switch status {
		case "ok", "inactive":
			seenReady = true
		case "disconnected", "broken":
			return impairedBy("degraded", farm, label+" farm")
		}
	}
	if seenReady {
		return Readiness{Status: "ready"}
	}
	if directWitness {
		return Readiness{Status: "ready", message: "successful quote observed without a farm connection notice"}
	}
	return Readiness{
		Status:  "degraded",
		message: fmt.Sprintf("no %s farm connection notice observed; %s", label, impact),
	}
}

// Chain reads the farms an option chain needs: market data for its quotes and
// security definitions for its contracts.
func Chain(connected bool, farms []ibkrlib.DataFarmStatus, quoteWitnessCurrent bool) rpc.SubsystemHealth {
	market := MarketData(connected, farms, quoteWitnessCurrent, "option quote enrichment may time out")
	if market.Status != "ready" {
		return Subsystem("chain", market)
	}
	for _, farm := range farms {
		if strings.ToLower(strings.TrimSpace(farm.Type)) != "security_definition" {
			continue
		}
		status := strings.ToLower(strings.TrimSpace(farm.Status))
		if NeedsAttention(status) {
			return Subsystem("chain", impairedBy("degraded", farm, "security-definition farm"))
		}
	}
	return rpc.SubsystemHealth{Name: "chain", Status: "ready"}
}

func impairedBy(status string, farm ibkrlib.DataFarmStatus, label string) Readiness {
	farmName := strings.TrimSpace(farm.Name)
	if farmName == "" {
		farmName = strings.TrimSpace(farm.Type)
	}
	farmStatus := strings.TrimSpace(farm.Status)
	if farmStatus == "" {
		farmStatus = "unhealthy"
	}
	message := fmt.Sprintf("%s %s %s", label, farmName, farmStatus)
	if detail := strings.TrimSpace(farm.Message); detail != "" {
		message += ": " + detail
	}
	lastErr := farmStatus
	if farm.Code != 0 {
		lastErr = fmt.Sprintf("IBKR %d %s", farm.Code, farmStatus)
	}
	return Readiness{
		Status:      status,
		message:     message,
		lastError:   lastErr,
		lastErrorAt: farm.AsOf,
	}
}

// NeedsAttention reports whether a farm's status means it is not serving.
func NeedsAttention(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "broken", "disconnected":
		return true
	default:
		return false
	}
}
