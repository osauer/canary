// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package stateio

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestBrokerScopeHelpers(t *testing.T) {
	ibkr := BrokerScope{Account: "DU1234567", Mode: rpc.AccountModePaper}
	if ibkr.BrokerField() != "" || ibkr.KeyAccount() != "DU1234567" || !ibkr.Concrete() {
		t.Fatalf("unexpected IBKR scope: %+v", ibkr)
	}
	opend := BrokerScope{Kind: broker.KindOpenD, Account: "ACC1", Mode: rpc.AccountModeLive}
	if opend.BrokerField() != "opend" || opend.KeyAccount() != "opend:ACC1" || !opend.Concrete() {
		t.Fatalf("unexpected OpenD scope: %+v", opend)
	}
	if got := ScopeFromKeyAccount("opend:ACC1", rpc.AccountModeLive); !got.Same(opend) {
		t.Fatalf("ScopeFromKeyAccount=%+v want %+v", got, opend)
	}
	if (BrokerScope{Account: "All", Mode: rpc.AccountModePaper}).Concrete() {
		t.Fatal("All account must not be concrete")
	}
	if (BrokerScope{Account: "U1,U2", Mode: rpc.AccountModeLive}).Concrete() {
		t.Fatal("comma-separated account must not be concrete")
	}
}

func TestWritePrivateStateAtomicAndStrictJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "state.json")
	if err := writeSyncedPrivateStateAtomic(path, []byte(`{"name":"ok"}`)); err != nil {
		t.Fatalf("WriteSyncedPrivateStateAtomic: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode=%o want 600", info.Mode().Perm())
	}
	var dst struct {
		Name string `json:"name"`
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if err := DecodeStrictJSON(raw, &dst); err != nil || dst.Name != "ok" {
		t.Fatalf("DecodeStrictJSON=%v dst=%+v", err, dst)
	}
	if err := DecodeStrictJSON([]byte(`{"name":"ok","extra":1}`), &dst); err == nil {
		t.Fatal("expected error for unknown JSON field")
	}
	if err := DecodeStrictJSON([]byte(`{"name":"ok"}{}`), &dst); err == nil {
		t.Fatal("expected error for trailing JSON value")
	}
}

func TestFingerprintIdentityAndNYSession(t *testing.T) {
	fp := OpaqueIdentity("test-domain", "a", "b")
	if !ValidSHA256Fingerprint(fp) {
		t.Fatalf("invalid opaque identity fingerprint: %q", fp)
	}
	if ValidSHA256Fingerprint("sha256:NOTHEX") || ValidSHA256Fingerprint("sha256:ABCDEF") {
		t.Fatal("accepted invalid fingerprint")
	}
	// 2026-12-21T02:00:00Z is still 2026-12-20 21:00 EST in New York.
	utc := time.Date(2026, 12, 21, 2, 0, 0, 0, time.UTC)
	if got := NYSessionKey(utc); got != "2026-12-20" {
		t.Fatalf("NYSessionKey=%q want 2026-12-20", got)
	}
}

func TestSaveAndLoadMarketDocument(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "private", "daemon.db")
	if err := EnsurePrivateStateDir(dbPath); err != nil {
		t.Fatalf("EnsurePrivateStateDir: %v", err)
	}
	store, err := corestore.Open(context.Background(), corestore.Options{Path: dbPath})
	if err != nil {
		t.Fatalf("open corestore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	payload := []byte(`{"v":1}`)
	if err := SaveMarketDocument(context.Background(), store, DaemonStateScope, "entitlement_gaps", payload); err != nil {
		t.Fatalf("SaveMarketDocument: %v", err)
	}
	// Idempotent digest match must succeed without bumping revision.
	if err := SaveMarketDocument(context.Background(), store, DaemonStateScope, "entitlement_gaps", payload); err != nil {
		t.Fatalf("SaveMarketDocument second write: %v", err)
	}
	got, ok, err := LoadMarketState(store, DaemonStateScope, "entitlement_gaps")
	if err != nil || !ok || string(got) != string(payload) {
		t.Fatalf("LoadMarketState=(%q, %v, %v)", string(got), ok, err)
	}
}

// An ID that starts with a dash reads as a flag on a command line, so the
// record it names could never be cancelled there. The odds are 1 in 64 an ID;
// 4,096 draws miss it less than once in 10^27 runs.
func TestRandomTokenIDNeverReadsAsAFlag(t *testing.T) {
	for range 4096 {
		id, err := RandomTokenID()
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(id, "-") {
			t.Fatalf("ID %q reads as a command-line flag", id)
		}
		if raw, err := base64.RawURLEncoding.DecodeString(id); err != nil || len(raw) != 16 {
			t.Fatalf("ID %q is not a canonical 16-byte ID: %v", id, err)
		}
	}
}
