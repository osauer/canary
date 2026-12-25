// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/optionchain"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

// The strike ladder lists this many listed strikes of one expiry around the
// row's pick, and quotes them all at once: nine option lines beside the
// underlying's, well inside the broker's market-data allowance.
const addLadderStrikes = 9

// addLadder is one expiry's strikes nearest req.Around, in strike order, each
// quoted as an Add row is (live, or planning prices while the options session
// is closed) and carrying the delta range its expiry suggests. It ranks
// nothing and refuses nothing for its delta: the owner picks, and every order
// still passes the gates. A strike whose quote does not answer keeps its
// contract with Unavailable set.
func (s *Server) addLadder(ctx context.Context, side optionchain.Side, c *ibkr.Connector, binding ibkr.ConnectorSessionBinding, under ibkr.Contract, listing map[string][]ibkr.ExpiryClassedStrikes, req rpc.AddLadderRequest, class *optionchain.ClassSession) []rpc.AddCallCandidate {
	calls := s.addLadderContracts(ctx, side, c, binding, under, listing, req)
	rows := make([]rpc.AddCallCandidate, len(calls))
	_, dte := optionchain.HorizonExpiry([]rpc.SetupOptionExpiry{{Date: req.Expiry}}, 0, 0, 400, time.Now())
	addParallel(len(calls), addLadderStrikes, func(i int) {
		row := s.addResolvedCallForSession(ctx, side, c, binding, under, calls[i], class.Of(calls[i]))
		if row.Contract == nil {
			contract := setupOptionContract(calls[i].Contract)
			row.Contract = &contract
		}
		row.DTE = dte
		row.DeltaBand = side.BandFor(row.Contract).RPC()
		rows[i] = row
	})
	slices.SortFunc(rows, func(a, b rpc.AddCallCandidate) int { return cmp.Compare(a.Contract.Strike, b.Contract.Strike) })
	return rows
}

// addLadderContracts resolves the listed strikes nearest around as exact
// contracts, nearest first, falling back to the expiry's complete broker
// inventory when too few listed strikes resolve.
func (s *Server) addLadderContracts(ctx context.Context, side optionchain.Side, c *ibkr.Connector, binding ibkr.ConnectorSessionBinding, under ibkr.Contract, listing map[string][]ibkr.ExpiryClassedStrikes, req rpc.AddLadderRequest) []ibkr.ResolvedOrderContract {
	var calls []ibkr.ResolvedOrderContract
	if listed, err := setupListedStrikes(listing, under.Symbol, req.Expiry); err == nil {
		calls = optionchain.NearestListed(listed, req.Around, addLadderStrikes, func(k float64) (ibkr.ResolvedOrderContract, error) {
			requested := ibkr.Contract{Symbol: under.Symbol, SecType: "OPT", Exchange: "SMART", Currency: "USD", Expiry: req.Expiry, Strike: k, Right: side.Right, Multiplier: 100, TradingClass: under.Symbol}
			exact, err := s.addResolveContract(ctx, c, binding, requested, 5*time.Second)
			if err == nil {
				err = ibkr.ValidateSetupOptionResolution(exact, under, req.Expiry, k, side.Right)
			}
			return exact, err
		})
	}
	if len(calls) < 3 {
		if all, err := c.FetchSetupExpiryOptions(ctx, binding, under, req.Expiry, side.Right, 30*time.Second); err == nil {
			calls = all
		}
	}
	return nearestLadderContracts(calls, req.Around)
}

// nearestLadderContracts keeps the addLadderStrikes contracts nearest around,
// one per strike.
func nearestLadderContracts(calls []ibkr.ResolvedOrderContract, around float64) []ibkr.ResolvedOrderContract {
	out := slices.Clone(calls)
	slices.SortStableFunc(out, func(a, b ibkr.ResolvedOrderContract) int {
		return optionchain.CompareDistance(a.Contract.Strike, b.Contract.Strike, around)
	})
	out = slices.CompactFunc(out, func(a, b ibkr.ResolvedOrderContract) bool { return a.Contract.Strike == b.Contract.Strike })
	return out[:min(len(out), addLadderStrikes)]
}
