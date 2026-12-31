// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/pkg/ibkr"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

const (
	paperTestAccount  = "DU1234567"
	paperTestClientID = 17
)

// paperSession connects to a simulated login that announces accounts, as the
// broker's managedAccounts message spells them, and returns a gate that names
// the connection and the paper account.
func paperSession(t *testing.T, accounts string) (*twssim.Server, *ibkr.Connector, ibkr.PaperOrderGate) {
	t.Helper()
	book := twssim.Default()
	book.SetAccount(accounts)
	sim := twssim.Start(t, twssim.Options{Book: book})
	cfg := ibkr.DefaultConfig()
	cfg.Host, cfg.Port, cfg.Account = "127.0.0.1", sim.Port(), ""
	cfg.AutoReconnect, cfg.EnableTLSFallback = false, false
	c := ibkr.NewConnector(&ibkr.ConnectorConfig{PreferredClientID: paperTestClientID, BaseConfig: cfg})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Stop() })
	return sim, c, ibkr.PaperOrderGate{Mode: "paper", Account: paperTestAccount, Host: "127.0.0.1", Port: sim.Port(), ClientID: paperTestClientID}
}

func paperStock() *ibkr.Contract {
	return &ibkr.Contract{ConID: 900001, Symbol: "SYNA", SecType: "STK", Exchange: "SMART", Currency: "USD"}
}

// paperWrites are the paper methods of the Connector. The Connector numbers a
// single order; the two orders of an entry and its stop need explicit IDs,
// which are taken well ahead of the session's own.
func paperWrites(c *ibkr.Connector, gate ibkr.PaperOrderGate, account string) map[string]func(*testing.T) error {
	next := 5000000
	limit := func(t *testing.T, side string) *ibkr.RawOrder {
		return &ibkr.RawOrder{ClientID: gate.ClientID, Action: side, TotalQty: 1, OrderType: "LMT", LmtPrice: 60, LmtPriceSet: true, OrderRef: "paper-" + t.Name(), TIF: "DAY", Account: account}
	}
	bind := func(t *testing.T) ibkr.ConnectorSessionBinding {
		binding, ok := c.CaptureSession()
		if !ok {
			t.Fatal("no session")
		}
		return binding
	}
	return map[string]func(*testing.T) error{
		"submit": func(t *testing.T) error { return c.SubmitPaperOrder(gate, paperStock(), limit(t, "BUY")) },
		"submit for session": func(t *testing.T) error {
			return c.SubmitPaperOrderForSession(bind(t), gate, paperStock(), limit(t, "BUY"))
		},
		"submit guarded": func(t *testing.T) error {
			return c.SubmitPaperOrderForSessionGuarded(t.Context(), bind(t), gate, paperStock(), limit(t, "BUY"), nil)
		},
		"entry and stop": func(t *testing.T) error {
			entry := limit(t, "BUY")
			entry.Account = paperTestAccount
			next += 1000 // past any ID the Connector took since
			entry.OrderID = next
			return c.SubmitPaperStockEntryStopForSessionGuarded(t.Context(), bind(t), gate, paperStock(), entry, next+1, entry.OrderRef+"-stop", 40, nil)
		},
		"short entry and stop": func(t *testing.T) error {
			entry := limit(t, "SELL")
			entry.Account = paperTestAccount
			next += 1000 // past any ID the Connector took since
			entry.OrderID = next
			return c.SubmitPaperShortStockEntryStopForSessionGuarded(t.Context(), bind(t), gate, paperStock(), entry, next+1, entry.OrderRef+"-stop", 80, nil)
		},
		"cancel": func(*testing.T) error { return c.CancelPaperOrder(gate, 1) },
		"cancel guarded": func(t *testing.T) error {
			return c.CancelPaperOrderForSessionGuarded(t.Context(), bind(t), gate, 1, nil)
		},
	}
}

// assertNoOrderFrame proves the simulated broker received neither an order nor
// a cancel. A completed round trip after the refused writes shows that
// everything sent before it has arrived.
func assertNoOrderFrame(t *testing.T, sim *twssim.Server, c *ibkr.Connector) {
	t.Helper()
	if _, err := c.FetchContractDetails("SYNA", 5*time.Second); err != nil {
		t.Fatalf("round trip after the refusals: %v", err)
	}
	if got := sim.Recorder().PlaceOrders(); len(got) != 0 {
		t.Fatalf("the broker received %d orders: %+v", len(got), got)
	}
	if got := sim.Recorder().Counts()["cancelOrder"]; got != 0 {
		t.Fatalf("the broker received %d cancels", got)
	}
}

// A paper method writes only to a login the broker itself reports as paper:
// one live account in the list, or no list, refuses it before a byte leaves.
func TestPaperOrdersRefuseALoginThatIsNotPaper(t *testing.T) {
	t.Parallel()
	for name, accounts := range map[string]string{
		"live login":           "U1234567",
		"accounts not named":   "",
		"paper and live":       "DU1234567,U1234567",
		"live before paper":    "U1234567,DU1234567,",
		"another paper login":  "DU7654321",
		"aggregate with paper": "DU1234567,All",
	} {
		t.Run(name, func(t *testing.T) {
			sim, c, gate := paperSession(t, accounts)
			for method, write := range paperWrites(c, gate, "") {
				t.Run(method, func(t *testing.T) {
					err := write(t)
					if err == nil || ibkr.SendDispositionOf(err) != ibkr.SendDispositionDefinitelyUnsent {
						t.Fatalf("err = %v, want a refusal that is definitely unsent", err)
					}
					for account := range strings.SplitSeq(accounts, ",") {
						if account != "" && account != "All" && account != gate.Account && strings.Contains(err.Error(), account) {
							t.Fatalf("the refusal names the login's account: %v", err)
						}
					}
				})
			}
			assertNoOrderFrame(t, sim, c)
		})
	}
}

// A paper login takes the order, and the order carries the gate's account
// whether or not the caller named it.
func TestPaperOrdersReachAPaperLogin(t *testing.T) {
	t.Parallel()
	for name, account := range map[string]string{"account left empty": "", "account named": paperTestAccount} {
		t.Run(name, func(t *testing.T) {
			sim, c, gate := paperSession(t, paperTestAccount)
			writes := paperWrites(c, gate, account)
			delete(writes, "cancel")
			delete(writes, "cancel guarded")
			for method, write := range writes {
				t.Run(method, func(t *testing.T) {
					before := len(sim.Recorder().PlaceOrders())
					if err := write(t); err != nil {
						t.Fatal(err)
					}
					waitForSim(t, func() bool { return len(sim.Recorder().PlaceOrders()) > before })
				})
			}
			for _, o := range sim.Recorder().PlaceOrders() {
				if o.Account != paperTestAccount {
					t.Fatalf("order %d carries account %q, want the gate's", o.OrderID, o.Account)
				}
			}
		})
	}
}

// A cancel reaches a paper login.
func TestPaperCancelReachesAPaperLogin(t *testing.T) {
	t.Parallel()
	sim, c, gate := paperSession(t, paperTestAccount)
	resting := &ibkr.RawOrder{Action: "BUY", TotalQty: 1, OrderType: "LMT", LmtPrice: 1, TIF: "DAY"}
	if err := c.SubmitPaperOrder(gate, paperStock(), resting); err != nil {
		t.Fatal(err)
	}
	status := func() string {
		for _, o := range sim.Book().Orders() {
			if o.OrderID == resting.OrderID {
				return o.Status
			}
		}
		return ""
	}
	waitForSim(t, func() bool { return status() == "Submitted" })
	if err := c.CancelPaperOrder(gate, resting.OrderID); err != nil {
		t.Fatal(err)
	}
	waitForSim(t, func() bool { return status() == "Cancelled" })
}

// An order for another account of the same login is refused, paper or not.
func TestPaperOrderRefusesAnotherAccount(t *testing.T) {
	t.Parallel()
	sim, c, gate := paperSession(t, "DU1234567,DU7654321")
	for name, account := range map[string]string{"sibling": "DU7654321", "live": "U1234567"} {
		t.Run(name, func(t *testing.T) {
			err := paperWrites(c, gate, account)["submit"](t)
			if err == nil || ibkr.SendDispositionOf(err) != ibkr.SendDispositionDefinitelyUnsent || !strings.Contains(err.Error(), "account") {
				t.Fatalf("err = %v, want an unsent account refusal", err)
			}
		})
	}
	assertNoOrderFrame(t, sim, c)
}

func waitForSim(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("the simulated broker did not reach the expected state")
}
