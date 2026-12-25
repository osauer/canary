// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"slices"

	"github.com/osauer/canary/v5/internal/daemon/bondsource"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
)

// billUniverse returns the server's list, loading it from daemon.db on
// first use.
func (s *Server) billUniverse() *bondsource.USBills {
	b := s.bondSupport()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.universe == nil {
		b.universe = bondsource.LoadUSBills(s.coreStore)
	}
	return b.universe
}

// cashSweepWantsUSBills reports whether the policy in force sweeps USD into
// bills, the only reason to read TreasuryDirect.
func (s *Server) cashSweepWantsUSBills() bool {
	if s == nil || s.policies.protectionPolicies == nil {
		return false
	}
	policy, _ := s.policies.protectionPolicies.Active()
	bucket := policy.Cash.Sweep
	return bucket.On() && slices.Contains(bucket.ForCurrency("USD").Instruments, policyfiles.SweepUSTBill)
}

// startCashSweepBillUniverse runs the daily TreasuryDirect read while the
// sweep wants USD bills. An offline or test state database never starts
// the network reader (the macro sources' seam).
func (s *Server) startCashSweepBillUniverse(ctx context.Context) {
	u := s.billUniverse()
	if !s.storage.productionStateDatabase || s.storage.disableMacroSources {
		return
	}
	s.storage.macroLoopWG.Go(func() { u.KeepFresh(ctx, s.coreStore, s.cashSweepWantsUSBills, s.warnf) })
}
