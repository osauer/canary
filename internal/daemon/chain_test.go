// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/optionchain"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestChainFetchRefusesWidthAboveTheLineCap(t *testing.T) {
	s := newTestServer(t)
	for _, params := range []string{
		fmt.Sprintf(`{"symbol":"SYNA","expiry":"2030-01-18","width":%d}`, optionchain.MaxWidth+1),
		`{"symbol":"SYNA","expiry":"2030-01-18","width":-1}`,
		`{"symbol":"SYNA","expiry":"2030-01-18","width":5,"center_strike":-90}`,
	} {
		_, err := s.handleChainFetch(t.Context(), &rpc.Request{ID: "t", Method: rpc.MethodChainFetch, Params: json.RawMessage(params)})
		if _, bad := errors.AsType[*badRequestError](err); !bad {
			t.Fatalf("%s: err %v, want a bad request", params, err)
		}
	}
	_, err := s.handleChainFetch(t.Context(), &rpc.Request{ID: "t", Method: rpc.MethodChainFetch, Params: json.RawMessage(fmt.Sprintf(`{"symbol":"SYNA","expiry":"2030-01-18","width":%d,"center_strike":90}`, optionchain.MaxWidth))})
	if _, bad := errors.AsType[*badRequestError](err); bad || err == nil {
		t.Fatalf("width %d refused or served without a broker: %v", optionchain.MaxWidth, err)
	}
}
