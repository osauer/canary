// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

// initializeFreshTradingAuthority establishes deterministic empty order safety
// state without consulting legacy paths. The corestore operation is atomic and
// refuses partial or nonempty trading authority.
func initializeFreshTradingAuthority(ctx context.Context, store *corestore.Store) error {
	if store == nil {
		return fmt.Errorf("trading authority is unavailable")
	}
	if err := store.InitializeFreshOrderAuthority(ctx); err != nil {
		return fmt.Errorf("initialize fresh trading authority: %w", err)
	}
	return nil
}

// initializeLockedOrderSigner must run only after startup owns the daemon and
// persistence locks. That is the first safe point for creating the private
// preview-token signing key.
func (s *Server) initializeLockedOrderSigner() error {
	if s == nil {
		return fmt.Errorf("initialize locked order authority: unavailable server")
	}
	if s.orders.orderTokens != nil {
		return nil
	}
	path, err := orderTokenKeyPathForDatabase(s.storage.coreStorePath)
	if err != nil {
		return fmt.Errorf("resolve order preview token key: %w", err)
	}
	signer, err := newOrderTokenSigner(path, s.now)
	if err != nil {
		return fmt.Errorf("initialize order preview token signer: %w", err)
	}
	s.orders.orderTokens = signer
	return nil
}

// attachCoreOrderAuthority is called by the Start winner after cutover and
// before RPC serving or broker connection. It also rotates token verification
// into daemon.db's authority epoch/signer generation.
func (s *Server) attachCoreOrderAuthority(ctx context.Context, store *corestore.Store) error {
	if s == nil || store == nil || s.orders.orderJournal == nil || s.orders.orderTokens == nil {
		return fmt.Errorf("order authority adapters are unavailable")
	}
	head, err := store.AuthorityHead(ctx)
	if err != nil {
		return fmt.Errorf("read order authority head: %w", err)
	}
	if err := s.orders.orderTokens.bindAuthority(head.AuthorityEpoch, head.SignerGeneration); err != nil {
		return err
	}
	if err := s.orders.orderJournal.UseCoreStore(store); err != nil {
		return err
	}
	return nil
}
