// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"github.com/osauer/canary/v4/internal/daemon/briefview"
	"github.com/osauer/canary/v4/internal/marketcal"
	"github.com/osauer/canary/v4/internal/rpc"
)

type briefTopic = briefview.Topic

func composeBriefNarrative(res *rpc.BriefResult) *rpc.BriefNarrative {
	return briefview.ComposeNarrative(res)
}

func composeBriefOverview(res *rpc.BriefResult, topics []briefTopic) *rpc.BriefOverview {
	return briefview.ComposeOverview(res, topics)
}

func briefOverviewLine(label, value string) rpc.BriefParagraph {
	return briefview.OverviewLine(label, value)
}

func briefSessionMarket(pos *rpc.PositionsResult) marketcal.Market {
	return briefview.SessionMarket(pos)
}

func listingMarket(primaryExch, exchange, currency string) marketcal.Market {
	return briefview.ListingMarket(primaryExch, exchange, currency)
}

func briefThousands(v float64, decimals int) string {
	return briefview.Thousands(v, decimals)
}

func briefVerb(count int, singular, plural string) string {
	return briefview.Verb(count, singular, plural)
}
