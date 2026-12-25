// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkrpoll

import (
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// TWS sends its data-farm notices on a change and does not repeat a healthy one
// to a client that connects later. A missing notice is therefore only weak
// evidence, while a broken or disconnected farm always counts.

// ImpairedFarms lists the farms a reader must know about, as status shows them.
func ImpairedFarms(farms []ibkrlib.DataFarmStatus) []rpc.DataFarmHealth {
	out := make([]rpc.DataFarmHealth, 0, len(farms))
	for _, farm := range farms {
		if !FarmNeedsAttention(farm.Status) {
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

// FarmReadiness is one service's state, with the message and the error that
// explain it.
type FarmReadiness struct {
	Status      string
	message     string
	lastError   string
	lastErrorAt time.Time
}

// FarmSubsystem renders a service's readiness as a row of status.
func FarmSubsystem(name string, r FarmReadiness) rpc.SubsystemHealth {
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

// MarketDataFarms reads the market-data farms. A quote seen a moment ago stands in
// for a notice that never came; impact says what the reader should expect to
// fail.
func MarketDataFarms(connected bool, farms []ibkrlib.DataFarmStatus, quoteWitnessCurrent bool, impact string) FarmReadiness {
	return farmTypeReadiness(connected, farms, "market", "market-data", quoteWitnessCurrent, impact)
}

// HistoricalFarms reads the historical-data farms.
func HistoricalFarms(connected bool, farms []ibkrlib.DataFarmStatus) FarmReadiness {
	readiness := farmTypeReadiness(connected, farms, "historical", "historical-data", false, "history and technical screens may time out")
	// TWS farm notices are informational, edge-triggered observations and may
	// not be replayed to a daemon that connects after the farm is healthy.
	// Missing positive notice evidence is therefore not impairment; explicit
	// historical-farm or TWS/server failures above remain authoritative.
	if readiness.Status == "degraded" && readiness.lastError == "" {
		return FarmReadiness{Status: "ready"}
	}
	return readiness
}

// WithHistoryStall adds what no farm notice reports: a Gateway that
// accepts history requests and answers none. The farms have read healthy
// while the Mini's Gateway held every history query for hours.
func WithHistoryStall(readiness FarmReadiness, since time.Time, stalled bool) FarmReadiness {
	if !stalled || readiness.Status == "unavailable" {
		return readiness
	}
	return FarmReadiness{
		Status:      "degraded",
		message:     "the Gateway has answered no historical data request since " + since.Format(time.TimeOnly) + "; recorded history is served and Canary probes every few minutes; restarting the Gateway has cleared this before",
		lastError:   "gateway_history_stalled",
		lastErrorAt: since,
	}
}

func farmTypeReadiness(connected bool, farms []ibkrlib.DataFarmStatus, farmType, label string, directWitness bool, impact string) FarmReadiness {
	if !connected {
		return FarmReadiness{Status: "unavailable"}
	}
	seenReady := false
	for _, farm := range farms {
		fType := strings.ToLower(strings.TrimSpace(farm.Type))
		status := strings.ToLower(strings.TrimSpace(farm.Status))
		if fType == "connectivity" && FarmNeedsAttention(status) {
			return farmImpairedBy("unavailable", farm, "TWS/server connectivity")
		}
		if fType != farmType {
			continue
		}
		switch status {
		case "ok", "inactive":
			seenReady = true
		case "disconnected", "broken":
			return farmImpairedBy("degraded", farm, label+" farm")
		}
	}
	if seenReady {
		return FarmReadiness{Status: "ready"}
	}
	if directWitness {
		return FarmReadiness{Status: "ready", message: "successful quote observed without a farm connection notice"}
	}
	return FarmReadiness{
		Status:  "degraded",
		message: fmt.Sprintf("no %s farm connection notice observed; %s", label, impact),
	}
}

// ChainFarms reads the farms an option chain needs: market data for its quotes and
// security definitions for its contracts.
func ChainFarms(connected bool, farms []ibkrlib.DataFarmStatus, quoteWitnessCurrent bool) rpc.SubsystemHealth {
	market := MarketDataFarms(connected, farms, quoteWitnessCurrent, "option quote enrichment may time out")
	if market.Status != "ready" {
		return FarmSubsystem("chain", market)
	}
	for _, farm := range farms {
		if strings.ToLower(strings.TrimSpace(farm.Type)) != "security_definition" {
			continue
		}
		status := strings.ToLower(strings.TrimSpace(farm.Status))
		if FarmNeedsAttention(status) {
			return FarmSubsystem("chain", farmImpairedBy("degraded", farm, "security-definition farm"))
		}
	}
	return rpc.SubsystemHealth{Name: "chain", Status: "ready"}
}

func farmImpairedBy(status string, farm ibkrlib.DataFarmStatus, label string) FarmReadiness {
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
	return FarmReadiness{
		Status:      status,
		message:     message,
		lastError:   lastErr,
		lastErrorAt: farm.AsOf,
	}
}

// FarmNeedsAttention reports whether a farm's status means it is not serving.
func FarmNeedsAttention(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "broken", "disconnected":
		return true
	default:
		return false
	}
}
