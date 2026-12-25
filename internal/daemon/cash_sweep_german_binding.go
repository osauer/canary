// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondsource"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// GermanBill reads the factsheet the daemon keeps, and the clock once the read
// is over.
func (src serverBillSource) GermanBill(ctx context.Context, isin string, now time.Time) (bondsource.GermanBill, time.Time, error) {
	bill, err := src.s.bondSupport().german.Read(ctx, isin)
	if err != nil {
		return bill, now, err
	}
	return bill, src.s.nowUTC(), nil
}

// sessionBillSource bypasses the directory cache for held issuer mappings.
// Every request shares the connector session and concrete account captured at
// construction; a late scope change invalidates all evidence from the pass.
type sessionBillSource struct {
	serverBillSource
	connector *ibkrlib.Connector
	session   ibkrlib.ConnectorSessionBinding
	scope     stateio.BrokerScope
}

func (src sessionBillSource) current() bool {
	return src.connector != nil && src.connector.SessionCurrent(src.session) && src.s.gatewayConnector() == src.connector && sameBrokerScope(src.scope, src.s.currentBrokerStateScope())
}
func (src sessionBillSource) Lines(ctx context.Context, idType, id, ccy string, secTypes []string) ([]ibkrlib.BondContractDetails, error) {
	if !src.current() {
		return nil, ibkrlib.ErrIBKRUnavailable
	}
	lines, err := src.connector.BondContractDetailsForSession(ctx, src.session, ibkrlib.BondContractRequest{IDType: idType, ID: id, Currency: ccy, SecTypes: secTypes}, bondPositionWait)
	if !src.current() {
		return nil, ibkrlib.ErrIBKRUnavailable
	}
	return lines, err
}
func (src sessionBillSource) Held(ctx context.Context, conID int, ccy string, secTypes []string) ([]ibkrlib.BondContractDetails, error) {
	if !src.current() {
		return nil, ibkrlib.ErrIBKRUnavailable
	}
	lines, err := src.connector.BondContractDetailsForSession(ctx, src.session, ibkrlib.BondContractRequest{ConID: conID, Currency: ccy, SecTypes: secTypes}, bondPositionWait)
	if !src.current() {
		return nil, ibkrlib.ErrIBKRUnavailable
	}
	return lines, err
}
func (s *Server) heldGermanBinding(ctx context.Context, row rpc.PositionView, now time.Time) (cashplan.BillCandidate, error) {
	if s.policies.protectionPolicies == nil {
		return cashplan.BillCandidate{}, fmt.Errorf("no German bill policy is active")
	}
	policy, _ := s.policies.protectionPolicies.Active()
	bucket := policy.Cash.Sweep
	if !bucket.On() {
		return cashplan.BillCandidate{}, fmt.Errorf("cash sweep is disabled")
	}
	connector := s.gatewayConnector()
	if connector == nil {
		return cashplan.BillCandidate{}, ibkrlib.ErrIBKRUnavailable
	}
	session, ok := connector.CaptureSession()
	scope := s.currentBrokerStateScope()
	if !ok || !brokerScopeConcrete(scope) {
		return cashplan.BillCandidate{}, ibkrlib.ErrIBKRUnavailable
	}
	src := sessionBillSource{serverBillSource: serverBillSource{s}, connector: connector, session: session, scope: scope}
	ctx, cancel := context.WithTimeout(ctx, cashplan.ResolveBudget)
	defer cancel()
	candidate, err := cashplan.HeldGermanBill(ctx, src, serverBillSource{s}, bucket.ForCurrency("EUR"), row.ConID, now)
	if !src.current() {
		return cashplan.BillCandidate{}, fmt.Errorf("broker session or account changed during held bill identity reads")
	}
	return candidate, err
}
