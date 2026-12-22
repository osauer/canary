// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package riskcapital

import (
	"encoding/json"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
)

// Seams for tests in other packages. Production code never calls them.

func (st *Store) SetGenesisForTest(genesis time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.state.GenesisAt = genesis
	st.state.Seeded = true
}

func (st *Store) MarshalStateForTest() ([]byte, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return json.Marshal(st.state)
}

func (st *Store) OwnerSleeveForTest() *mandateOwnerSleeveStateV1 {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.state.OwnerSleeve
}

func (st *Store) LockForTest() { st.mu.Lock() }

func (st *Store) UnlockForTest() { st.mu.Unlock() }

func (st *Store) StateForTest() *StateFileV1 { return &st.state }

func (st *Store) CoreStoreForTest() *corestore.Store { return st.core }

func (st *Store) ScopeKeyForTest() string { return st.scopeKey }
