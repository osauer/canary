// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/osauer/canary/v5/internal/breadth/spx"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/earnings"
	"github.com/osauer/canary/v5/internal/daemon/fxrates"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// attachCoreMarketAuthority attaches daemon.db to every market-observation
// projection. The Server constructors build them cold; startup must call this
// under the persistence lock before opening the daemon socket or gateway.
func (s *Server) attachCoreMarketAuthority(store *corestore.Store) error {
	if s == nil {
		return errors.New("attach market authority: nil server")
	}
	if store == nil {
		return errors.New("attach market authority: nil corestore")
	}
	if s.gamma == nil || s.regime.regimeHistory == nil || s.regime.regimeSeries == nil || s.regime.streaks == nil || s.breadthLane.breadth == nil {
		return errors.New("attach market authority: market stores are not installed")
	}
	if err := s.gamma.UseCoreStore(store); err != nil {
		return err
	}
	if err := s.regime.regimeHistory.UseCoreStore(store); err != nil {
		return fmt.Errorf("attach regime HMDS authority: %w", err)
	}
	if err := s.regime.regimeSeries.UseCoreStore(store); err != nil {
		return fmt.Errorf("attach official-series authority: %w", err)
	}
	if err := s.regime.streaks.UseCoreStore(store); err != nil {
		return fmt.Errorf("attach regime-streak authority: %w", err)
	}
	if err := s.breadthLane.breadth.UseCoreStore(store); err != nil {
		return fmt.Errorf("attach breadth authority: %w", err)
	}
	if s.marketCaches.contractStore == nil {
		// The legacy constructor can leave this nil when HOME/XDG resolution
		// fails. daemon.db does not need a cache directory, so install a cold
		// codec and attach it directly.
		s.marketCaches.contractStore = ibkrlib.NewContractStore("")
	}
	if err := s.marketCaches.contractStore.UseAuthority(coreContractCacheAuthority{store: store}); err != nil {
		return fmt.Errorf("attach contract-cache authority: %w", err)
	}
	if s.marketCaches.fxRates == nil {
		s.marketCaches.fxRates = fxrates.New(time.Now)
	}
	if err := s.marketCaches.fxRates.UseCoreStore(store); err != nil {
		return fmt.Errorf("attach FX-rate authority: %w", err)
	}
	if s.earningsState.earnings == nil {
		var logf, debugf func(string, ...any)
		if s.logger != nil {
			logf, debugf = s.logger.Warnf, s.logger.Debugf
		}
		s.earningsState.earnings = earnings.NewCacheMemory(logf, debugf)
	}
	if err := s.earningsState.earnings.UseCoreStore(store); err != nil {
		return fmt.Errorf("attach earnings authority: %w", err)
	}
	if s.earningsState.earningsTerminal == nil {
		s.earningsState.earningsTerminal = earnings.NewTerminalStore("")
	}
	if err := s.earningsState.earningsTerminal.UseCoreStore(context.Background(), store, s.orderNow()); err != nil {
		return fmt.Errorf("attach earnings terminal authority: %w", err)
	}
	if s.marketCaches.marketEvents == nil {
		s.installMarketEventCache()
	}
	if err := s.marketCaches.marketEvents.UseCoreStore(store); err != nil {
		return fmt.Errorf("attach market-events authority: %w", err)
	}
	// Said once per start, in counts only: symbols and currencies tell what the
	// account holds.
	fees, lists := s.marketCaches.marketEvents.FromFuture()
	rates, dates := s.marketCaches.fxRates.FromFuture(), s.earningsState.earnings.FromFuture()
	if total := rates + fees + lists + dates; total > 0 {
		s.warnf("daemon authority: dropped %d stored market entries dated in the future (currency rates %d, borrow fees %d, exchange lists %d, earnings dates %d); this machine's clock was probably set back, and their sources are asked again",
			total, rates, fees, lists, dates)
	}
	if s.breadthLane.membersCachePath != "" {
		if err := spx.UseCoreMembersStore(s.breadthLane.membersCachePath, store); err != nil {
			return fmt.Errorf("attach SPX-members authority: %w", err)
		}
		if asOf, ok := spx.RestoreSectors(s.breadthLane.membersCachePath); ok {
			s.infof("breadth: restored S&P sector map from daemon.db (as_of %s)", asOf.Format("2006-01-02"))
		}
	}
	return nil
}

const (
	contractAuthorityScope = "market/contracts"
	contractStateKind      = "contract_cache.current.v3"
)

// storedContractCache is the document pkg/ibkr's contract store encodes, for
// the save rule to name its parts.
type storedContractCache struct {
	Version     int                                    `json:"version"`
	AsOf        time.Time                              `json:"as_of"`
	MembersHash string                                 `json:"members_hash"`
	Contracts   map[string]ibkrlib.ContractDetailsLite `json:"contracts"`
	Options     map[string]ibkrlib.ContractDetailsLite `json:"options"`
}

var _ = corestore.StoredAs[storedContractCache](contractStateKind)

type coreContractCacheAuthority struct {
	store *corestore.Store
}

func (a coreContractCacheAuthority) LoadContractCache() ([]byte, bool, error) {
	return stateio.LoadMarketState(a.store, contractAuthorityScope, contractStateKind)
}

// SaveContractCache publishes the cache as current state only. It deliberately
// appends no observation: the contract cache is a local copy of contract
// details IBKR re-serves on request, nothing but the next boot reads it, and no
// decision rests on it. Writing the whole cache into the immutable ledger once
// a minute put 5.1 GB of unread snapshots in daemon.db, and because every boot
// re-hashes the ledger before opening the socket, that cost was paid as startup
// latency. The ledger's prohibitions are in the corestore package doc. The save
// rule may hold the payload back; the contract store serves it meanwhile.
func (a coreContractCacheAuthority) SaveContractCache(payload []byte, now time.Time) error {
	return stateio.SaveMarketDocumentAt(context.Background(), a.store, now, contractAuthorityScope, contractStateKind, payload)
}
