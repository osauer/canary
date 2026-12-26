// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/bondsource"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// A daemon that asks no public site asks no bond issuer either: TreasuryDirect,
// the ECB, OpenFIGI and the German issuer all answer that it is offline.
func TestASimulatedDaemonAsksNoBondIssuer(t *testing.T) {
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	offline := &Server{}
	offline.storage.disableMacroSources = true
	treasury, british, german := bondline.IdentifierForTest("91282CZZ"), bondline.IdentifierForTest("GB000SYN009"), bondline.IdentifierForTest("DE000SYN009")
	evidence := func(ctx context.Context, srv *Server, id string) error {
		_, err := srv.bondEvidenceSupport().EvidenceFor(ctx, ibkrlib.BondContractDetails{ConID: 1}, id, time.Now())
		return err
	}
	factsheet := func(ctx context.Context, srv *Server) error {
		_, err := srv.bondSupport().german.Read(ctx, german)
		return err
	}
	for _, tc := range []struct {
		source  string
		err     error
		offline int // how many sources the words call offline
	}{
		{"TreasuryDirect", evidence(t.Context(), offline, treasury), 1},
		{"the ECB, then OpenFIGI", evidence(t.Context(), offline, british), 2},
		{"the German issuer", factsheet(t.Context(), offline), 1},
		// The installed daemon does ask. Its context has ended, so these get
		// no further than that.
		{"TreasuryDirect, installed", evidence(ended, &Server{}, treasury), 0},
		{"the German issuer, installed", factsheet(ended, &Server{}), 0},
	} {
		if tc.err == nil || strings.Count(tc.err.Error(), bondsource.ErrOffline.Error()) != tc.offline {
			t.Errorf("%s: %v", tc.source, tc.err)
		}
	}
}
