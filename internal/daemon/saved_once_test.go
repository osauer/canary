// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/closeseries"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/markettape"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/daemon/strategymonth"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Each kind is saved twice through its own path, saying the same both times.
// The second save writes nothing: the store's head, which every write moves,
// stays where it was.
func TestADocumentThatSaysTheSameIsSavedOnce(t *testing.T) {
	at := time.Date(2026, 9, 24, 15, 0, 0, 0, time.UTC)
	ctx := t.Context()
	for kind, bind := range map[string]func(t *testing.T, s *Server, core *corestore.Store) (save func() error){
		brokerPermissionsKind: func(t *testing.T, _ *Server, core *corestore.Store) func() error {
			var p brokerPermissionStore
			if err := p.bindCore(ctx, core); err != nil {
				t.Fatal(err)
			}
			scope := stateio.BrokerScope{Account: "DU1234567", Mode: rpc.AccountModePaper}
			return func() error {
				return p.observe(ctx, scope, rpc.BrokerPermissionFutures, brokerPermissionSourceCheck, rpc.OrderWhatIfResult{Status: rpc.OrderWhatIfStatusAccepted}, at)
			}
		},
		pushDeliveryProofStateKind: func(t *testing.T, _ *Server, core *corestore.Store) func() error {
			var a pushDeliveryProofAuthority
			if err := a.bindCore(ctx, core); err != nil {
				t.Fatal(err)
			}
			return func() error {
				_, err := a.record(ctx, testPushDeliveryProof(at), at)
				return err
			}
		},
		stateKindMandateDefaults: func(t *testing.T, s *Server, _ *corestore.Store) func() error {
			path := filepath.Join(t.TempDir(), "risk-policy.toml")
			if err := os.WriteFile(path, []byte(mandateDefaultsBase()), 0o600); err != nil {
				t.Fatal(err)
			}
			return func() error { s.recordMandateDefaults(path, nil); return nil }
		},
		stateKindCoreContract: func(_ *testing.T, s *Server, _ *corestore.Store) func() error {
			return func() error {
				return s.rememberCore(ctx, &strategymonth.Line{Version: coreContractDocVer, ISIN: "XX0000000001", ConID: 103, Symbol: "SYNA", Currency: "EUR", At: at})
			}
		},
		stateKindCoreTarget: func(_ *testing.T, s *Server, _ *corestore.Store) func() error {
			return func() error {
				return s.freezeCore(ctx, &coreFrozenTarget{Version: coreTargetDocVer, Scope: "synthetic", Decision: "2026-09-30", FrozenAt: at})
			}
		},
		"cash_sweep_fee_rates": func(t *testing.T, _ *Server, core *corestore.Store) func() error {
			var fees cashplan.FeeMemory
			if err := fees.Bind(ctx, core); err != nil {
				t.Fatal(err)
			}
			return func() error {
				return fees.Note(ctx, cashplan.BillUnitKey("USD", "bill"), cashplan.FeeRate{PerFace: 0.0001, ObservedAt: at})
			}
		},
		closeseries.StateKind: func(_ *testing.T, _ *Server, core *corestore.Store) func() error {
			var series closeseries.Store
			return func() error {
				return series.Save(ctx, closeseries.Access{Core: core}, &closeseries.Series{Version: closeseries.Version, Key: "synthetic", FetchedAt: at})
			}
		},
		"market_tape.archive.v1": func(_ *testing.T, _ *Server, core *corestore.Store) func() error {
			return func() error {
				_, err := markettape.UpdateArchiveStatus(ctx, core, at, true)
				return err
			}
		},
		stateKindLevelBars: func(_ *testing.T, s *Server, _ *corestore.Store) func() error {
			return func() error {
				return s.levelSave(ctx, "SYNA", "2026-09", map[string]levelBarsSession{"2026-09-24": {ReadAt: at, Bars: []levelBarRow{}}})
			}
		},
		edgeFlexAcquisitionStateKind: func(_ *testing.T, s *Server, _ *corestore.Store) func() error {
			return func() error { return s.saveEdgeFlexAcquisition(ctx, edgeFlexAcquisition{NextAttempt: at}) }
		},
		macroStateKind: func(_ *testing.T, _ *Server, core *corestore.Store) func() error {
			return func() error {
				return stateio.SaveMarketDocument(ctx, core, "public-macro:synthetic", macroStateKind, []byte(`{"synthetic":true}`))
			}
		},
		orderStagingKind: func(t *testing.T, _ *Server, core *corestore.Store) func() error {
			var staging orderStagingStore
			if err := staging.bindCore(ctx, core); err != nil {
				t.Fatal(err)
			}
			return func() error {
				_, err := staging.update(ctx, func(d *orderStagingData) error {
					d.Orders = []rpc.StagedOrder{{OrderRef: "synthetic", OrderID: 7, StagedAt: at, State: rpc.StagedOrderWaiting}}
					return nil
				})
				return err
			}
		},
	} {
		t.Run(kind, func(t *testing.T) {
			s := storedServer(t)
			save := bind(t, s, s.coreStore)
			head := func() corestore.AuthorityHead {
				t.Helper()
				if err := save(); err != nil {
					t.Fatal(err)
				}
				head, err := s.coreStore.AuthorityHead(ctx)
				if err != nil {
					t.Fatal(err)
				}
				return head
			}
			first := head()
			if first.HeadGeneration == 0 {
				t.Fatal("the first save wrote nothing")
			}
			if again := head(); again != first {
				t.Fatalf("the second save moved the store from %+v to %+v", first, again)
			}
		})
	}
}
