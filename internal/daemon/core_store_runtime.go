// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/coreupgrade"
	"github.com/osauer/canary/v5/internal/daemon/gammastore"
	"github.com/osauer/canary/v5/internal/daemon/marketevents"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	coreStoreRecoveryPollInterval = 5 * time.Second
	coreStoreRecoveryTimeout      = time.Minute
)

// openCoreStore runs only after the socket-specific instance lock has been
// won. The second lock is rooted beside daemon.db, so alternate socket paths
// cannot create two writers for one authority.
func (s *Server) openCoreStore(ctx context.Context) error {
	if s == nil {
		return fmt.Errorf("open daemon authority: nil server")
	}
	if s.storage.coreStorePathErr != nil {
		return fmt.Errorf("resolve daemon authority: %w", s.storage.coreStorePathErr)
	}
	if s.storage.coreStorePath == "" {
		return fmt.Errorf("resolve daemon authority: empty database path")
	}
	lock, err := acquirePersistenceLock(s.storage.coreStorePath)
	if err != nil {
		return err
	}
	minimum, err := stateio.LoadAuthorityWatermark(s.storage.coreStorePath + ".head")
	if err != nil {
		lock.Release()
		return fmt.Errorf("load daemon authority watermark: %w", err)
	}
	if stateio.AuthorityWatermarkDamaged(s.storage.coreStorePath + ".head") {
		s.warnf("one of the two records of daemon.db.head was damaged, as a power loss during a save leaves it; the start checks the database against the other, which can be one save older, and writes both again")
	}
	if minimum != nil && !corestore.TestFastSyncEnabled() {
		// Commits change the watermark in place and sync only the file. A
		// process killed right after it had replaced the file may have left the
		// new name unsynced.
		if err := stateio.SyncPrivateDirectory(filepath.Dir(s.storage.coreStorePath)); err != nil {
			lock.Release()
			return fmt.Errorf("sync daemon authority directory: %w", err)
		}
	}
	_, statErr := os.Lstat(s.storage.coreStorePath)
	existed := statErr == nil
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		lock.Release()
		return fmt.Errorf("inspect daemon authority: %w", statErr)
	}
	if !existed && minimum != nil {
		lock.Release()
		return fmt.Errorf("daemon authority is missing but its anti-rollback watermark remains")
	}
	if existed && minimum == nil {
		lock.Release()
		return fmt.Errorf("daemon authority anti-rollback watermark is missing; explicit verified recovery is required")
	}

	var store *corestore.Store
	if existed {
		upgradePending, pendingErr := coreupgrade.Pending(s.storage.coreStorePath)
		if pendingErr != nil {
			err = pendingErr
		} else if upgradePending {
			minimum, err = s.upgradeCoreStoreSchema(ctx, minimum)
		}
		if err != nil {
			lock.Release()
			return fmt.Errorf("resume daemon authority schema upgrade: %w", err)
		}
		store, err = corestore.Open(ctx, s.liveCoreStoreOptions(minimum))
		if errors.Is(err, corestore.ErrUpgradeRequired) {
			minimum, err = s.upgradeCoreStoreSchema(ctx, minimum)
			if err == nil {
				store, err = corestore.Open(ctx, s.liveCoreStoreOptions(minimum))
			}
		}
		if errors.Is(err, corestore.ErrDamaged) {
			store, err = s.salvageCoreStore(ctx, minimum, err)
		}
	} else {
		store, err = s.createAndPublishCoreStore(ctx)
	}
	if err != nil {
		if store != nil {
			_ = store.Close()
		}
		lock.Release()
		return fmt.Errorf("open daemon authority: %w", err)
	}
	cleanup := func(cause error) error {
		_ = store.Close()
		lock.Release()
		s.coreStore = nil
		s.storage.persistenceLock = nil
		return cause
	}
	s.storage.persistenceLock = lock
	s.coreStore = store
	if err := s.validateMajorBridge(ctx, store); err != nil {
		return cleanup(err)
	}
	if err := s.attachCoreStoreAdapters(ctx, store); err != nil {
		return cleanup(err)
	}
	// Original Flex XML remains broker evidence outside SQLite. Reconcile its
	// complete fingerprinted projection before serving so offline additions,
	// restatements, and removals cannot leave daemon.db silently stale.
	if err := s.refreshStatementProjection(ctx); err != nil {
		return cleanup(fmt.Errorf("refresh retained statement projection: %w", err))
	}
	head, err := store.AuthorityHead(ctx)
	if err != nil {
		return cleanup(fmt.Errorf("read ready daemon authority head: %w", err))
	}
	if err := stateio.WriteAuthorityWatermark(s.storage.coreStorePath+".head", head); err != nil {
		return cleanup(err)
	}
	return nil
}

func (s *Server) upgradeCoreStoreSchema(ctx context.Context, minimum *corestore.AuthorityHead) (*corestore.AuthorityHead, error) {
	startedAt := time.Now()
	sourceBytes, sourceSizeErr := coreupgrade.SourceFootprint(s.storage.coreStorePath)
	if s.logger != nil {
		if sourceSizeErr == nil {
			s.logger.Infof(
				"daemon authority: one-time database schema upgrade starting; preparing and verifying a recoverable candidate from %s of database state before broker connection; do not interrupt",
				coreupgrade.FormatStorageBytes(sourceBytes),
			)
		} else {
			s.logger.Infof("daemon authority: one-time database schema upgrade starting; preparing and verifying a recoverable candidate before broker connection; do not interrupt")
		}
	}

	updatedMinimum, err := coreupgrade.EnsureCurrent(ctx, s.storage.coreStorePath, minimum, s.nowUTC())
	if err != nil {
		return nil, err
	}
	if s.logger != nil {
		elapsed := time.Since(startedAt).Round(time.Second)
		targetBytes, targetSizeErr := coreupgrade.SourceFootprint(s.storage.coreStorePath)
		if sourceSizeErr == nil && targetSizeErr == nil {
			s.logger.Infof(
				"daemon authority: one-time database schema upgrade completed in %s; database %s -> %s; recovery artifacts verified",
				elapsed,
				coreupgrade.FormatStorageBytes(sourceBytes),
				coreupgrade.FormatStorageBytes(targetBytes),
			)
		} else {
			s.logger.Infof(
				"daemon authority: one-time database schema upgrade completed in %s; recovery artifacts verified",
				elapsed,
			)
		}
	}
	return updatedMinimum, nil
}

// liveCoreStoreOptions builds the options for the one live authority handle.
// Arming the authority incident here keeps the store's health observer and
// the logger's blocked-store hook bound to the same incident on every live
// open path, including the schema-upgrade retry and the cutover reopen.
func (s *Server) liveCoreStoreOptions(minimum *corestore.AuthorityHead) corestore.Options {
	incident := s.armAuthorityIncident()
	return corestore.Options{
		Path:        s.storage.coreStorePath,
		MinimumHead: minimum,
		CommitObserver: func(head corestore.AuthorityHead) error {
			return stateio.WriteAuthorityWatermark(s.storage.coreStorePath+".head", head)
		},
		HealthObserver: incident.observe,
	}
}

func (s *Server) authorityTradingBlocker() (rpc.TradingBlocker, bool) {
	if s == nil || s.coreStore == nil {
		return rpc.TradingBlocker{
			Code:    "daemon_storage_unavailable",
			Message: "daemon authoritative storage is unavailable; broker writes are blocked",
			Action:  "Resolve daemon storage health and restart; use TWS/Gateway directly for an emergency cancellation.",
		}, true
	}
	health := s.coreStore.Health()
	if health.Ready {
		return rpc.TradingBlocker{}, false
	}
	message := "daemon authoritative storage is unhealthy; broker writes are blocked"
	if health.Code != "" {
		message = fmt.Sprintf("daemon authoritative storage reported %s; broker writes are blocked", health.Code)
	}
	return rpc.TradingBlocker{
		Code:    "daemon_storage_unavailable",
		Message: message,
		Action:  "Stop broker writes, resolve the storage fault, and restart; use TWS/Gateway directly for an emergency cancellation.",
	}, true
}

func (s *Server) authoritySubsystemHealth() rpc.SubsystemHealth {
	if s == nil || s.coreStore == nil {
		return rpc.SubsystemHealth{Name: "storage", Status: "unavailable", Message: "daemon.db is not attached"}
	}
	health := s.coreStore.Health()
	if health.Ready {
		return rpc.SubsystemHealth{Name: "storage", Status: "ready"}
	}
	message := "authoritative persistence is latched fail-closed"
	if health.RecoveryEligible {
		message = "authoritative persistence is fail-closed while a transient head-watermark proof is pending"
	}
	return rpc.SubsystemHealth{
		Name:        "storage",
		Status:      "unavailable",
		Message:     message,
		LastError:   health.Code,
		LastErrorAt: health.BlockedAt,
	}
}

func (s *Server) runCoreStoreRecoveryLoop(ctx context.Context) {
	ticker := time.NewTicker(coreStoreRecoveryPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tryCoreStoreRecovery(ctx)
		}
	}
}

func (s *Server) tryCoreStoreRecovery(ctx context.Context) {
	if s == nil || s.coreStore == nil {
		return
	}
	health := s.coreStore.Health()
	if health.Ready || !health.RecoveryEligible || health.Code != "head_watermark" {
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, coreStoreRecoveryTimeout)
	recovered, err := s.coreStore.RecoverTransientHeadWatermark(probeCtx)
	cancel()
	if err != nil {
		if !errors.Is(err, corestore.ErrRecoveryNotEligible) {
			// The unavailable storage subsystem is already operator-visible.
			// Retries are frequent by design, so keep repeated proof failures at
			// debug rather than turning a persistent watermark outage into WARN
			// log churn.
			s.debugf("daemon authority: transient head-watermark recovery proof failed: %v", err)
		}
		return
	}
	if recovered {
		// The store reported the Ready transition to its health observer,
		// which owns the single WARN bookend that closes the authority
		// incident; a second line here would double that evidence.
		s.debugf("daemon authority: transient head-watermark proof succeeded; recovery is announced by the authority incident bookend")
	}
}

// closeCoreStore closes SQLite before releasing its state-root lock. It is
// idempotent because both Stop and Start's deferred cleanup may reach it.
func (s *Server) closeCoreStore() error {
	if s == nil {
		return nil
	}
	s.storage.authorityCloseOnce.Do(func() {
		if s.coreStore != nil {
			s.storage.authorityCloseErr = errors.Join(s.storage.authorityCloseErr, s.coreStore.Close())
		}
		if s.storage.persistenceLock != nil {
			s.storage.persistenceLock.Release()
		}
	})
	return s.storage.authorityCloseErr
}

// rebuildableStateKinds are the state documents the daemon fetches or derives
// again on its own from public and broker sources. Losing one costs a refetch,
// never an order, a limit, a receipt or a decision record.
var rebuildableStateKinds = map[string]bool{
	macroStateKind:                 true,
	corestore.ChartCacheKind:       true,
	regimecore.HistoryStateKind:    true,
	regimecore.SeriesStateKind:     true,
	gammastore.ZeroStateKind:       true,
	gammastore.ExpiryGridStateKind: true,
	marketevents.HaltsStateKind:    true,
}

// salvageCoreStore repairs a damaged authority when it lost nothing but
// rebuildable documents (corestore.Salvage) and opens the result. Otherwise
// the daemon stays stopped as before, naming both causes. The damaged files
// are kept either way.
func (s *Server) salvageCoreStore(ctx context.Context, minimum *corestore.AuthorityHead, damaged error) (*corestore.Store, error) {
	keep := filepath.Join(filepath.Dir(s.storage.coreStorePath), "damaged")
	result, err := corestore.Salvage(ctx, s.storage.coreStorePath, *minimum, keep, func(kind string) bool { return rebuildableStateKinds[kind] })
	if err != nil {
		return nil, fmt.Errorf("%w; automatic repair refused: %v; the damaged files are kept in %s", damaged, err, cmp.Or(result.Preserved, keep))
	}
	kinds := slices.Sorted(maps.Keys(result.Dropped))
	parts := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		parts = append(parts, fmt.Sprintf("%d %s", result.Dropped[kind], kind))
	}
	s.logger.Warnf("daemon authority was damaged and is repaired: %v; dropped %s, which the daemon fetches again; the damaged files are kept in %s",
		damaged, cmp.Or(strings.Join(parts, ", "), "nothing"), result.Preserved)
	return corestore.Open(ctx, s.liveCoreStoreOptions(minimum))
}
