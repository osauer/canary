// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/settingsdoc"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

const cashPriorityReceiptType = "cash_sweep_priority_saved"

var cashPriorityRequestID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

func (s *Server) platformCashSweepSettings(data settingsdoc.Data) rpc.PlatformCashSweepSettings {
	policy, _ := s.policies.protectionPolicies.Active()
	value, source := cashplan.EffectivePriority(data.CashSweep.CurrencyPriority, policy.Cash.Sweep)
	return rpc.PlatformCashSweepSettings{CurrencyPriority: settingsString(value, rpc.SettingsAccessWrite, source, "ordering only; reserve policy, cash readiness and execution authority are unchanged")}
}

func (s *Server) handleCashSweepPreferencesContext(ctx context.Context) (*rpc.CashSweepPreferences, error) {
	if s.policies.platformSettings == nil {
		return nil, errBadRequest("runtime settings unavailable")
	}
	return s.policies.platformSettings.cashPriority(ctx, s.policies.protectionPolicies, s.orderNow), nil
}

// cashPriority rereads the accepted settings and answers with their cash
// priority. While the store cannot confirm them it answers with the last ones
// it accepted, and says so.
func (s *platformSettingsStore) cashPriority(ctx context.Context, protection *protectionPolicyManager, now func() time.Time) *rpc.CashSweepPreferences {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.core != nil && s.core.Health().Ready {
		if out, err := s.acceptCashPriorityLocked(ctx, "", 0, false, protection, now); err == nil {
			return out
		}
	}
	out := s.cashPriorityLocked(protection, now)
	out.Writable = false
	out.Reason = "Durable settings unavailable; previous accepted priority shown"
	return &out
}

// cashPriorityLocked is the priority the store holds and the one that applies
// beside the protection policy in force. The caller holds the lock.
func (s *platformSettingsStore) cashPriorityLocked(protection *protectionPolicyManager, now func() time.Time) rpc.CashSweepPreferences {
	policy, _ := protection.Active()
	value, source := cashplan.EffectivePriority(s.data.CashSweep.CurrencyPriority, policy.Cash.Sweep)
	var configured *string
	if s.data.CashSweep.CurrencyPriority != nil {
		configured = new(*s.data.CashSweep.CurrencyPriority)
	}
	return rpc.CashSweepPreferences{Revision: s.revision, CurrencyPriority: configured,
		EffectivePriority: value, Source: source, Writable: s.core != nil && s.core.Health().Ready, AsOf: now()}
}

type cashPriorityReceipt struct {
	Version       int                             `json:"version"`
	Request       rpc.SetCashSweepPriorityRequest `json:"request"`
	RequestDigest string                          `json:"request_digest"`
	Before        *string                         `json:"before"`
	SavedRevision int64                           `json:"saved_revision"`
}

func (s *Server) handleCashSweepPrioritySet(ctx context.Context, req *rpc.Request) (*rpc.CashSweepPreferences, error) {
	if len(req.Params) > 2048 {
		return nil, errBadRequest("cash priority request too large")
	}
	var wire struct {
		CurrencyPriority json.RawMessage `json:"currency_priority"`
		ExpectedRevision *int64          `json:"expected_revision"`
		RequestID        string          `json:"request_id"`
	}
	if err := stateio.DecodeStrictJSON(req.Params, &wire); err != nil {
		return nil, errBadRequest("invalid cash priority request")
	}
	if len(wire.CurrencyPriority) == 0 || wire.ExpectedRevision == nil || *wire.ExpectedRevision < 0 || !cashPriorityRequestID.MatchString(wire.RequestID) {
		return nil, errBadRequest("cash priority, expected revision and immutable request id required")
	}
	priority, err := settingsdoc.CashPriority(wire.CurrencyPriority)
	if err != nil {
		return nil, errBadRequest(err.Error())
	}
	in := rpc.SetCashSweepPriorityRequest{CurrencyPriority: priority, ExpectedRevision: *wire.ExpectedRevision, RequestID: wire.RequestID}
	if s.policies.platformSettings == nil {
		return nil, errBadRequest("runtime settings unavailable")
	}
	return s.policies.platformSettings.setCashPriority(ctx, in, s.policies.protectionPolicies, s.orderNow)
}

// setCashPriority saves the cash priority with its receipt in one
// transaction, at the revision the request names. A request id already saved
// answers with its receipt and writes nothing.
func (s *platformSettingsStore) setCashPriority(ctx context.Context, in rpc.SetCashSweepPriorityRequest, protection *protectionPolicyManager, now func() time.Time) (*rpc.CashSweepPreferences, error) {
	rawRequest, _ := json.Marshal(in)
	digest := sha256.Sum256(rawRequest)
	requestDigest := hex.EncodeToString(digest[:])
	idHash := sha256.Sum256([]byte(in.RequestID))
	eventKey := "cash-sweep-priority:" + hex.EncodeToString(idHash[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.core == nil || !s.core.Health().Ready {
		return nil, fmt.Errorf("cash priority durability unavailable")
	}
	event, found, err := s.core.GetEvent(ctx, stateio.DaemonStateScope, eventKey)
	if err != nil {
		return nil, fmt.Errorf("cash priority receipt unavailable")
	}
	if found {
		var receipt cashPriorityReceipt
		if event.Type != cashPriorityReceiptType || event.Origin != rpc.OrderOriginAgent || stateio.DecodeStrictJSON(event.PayloadJSON, &receipt) != nil || receipt.Version != 1 {
			return nil, fmt.Errorf("invalid cash priority receipt")
		}
		canonical, _ := json.Marshal(receipt.Request)
		verified := sha256.Sum256(canonical)
		if hex.EncodeToString(verified[:]) != receipt.RequestDigest {
			return nil, fmt.Errorf("cash priority receipt request digest mismatch")
		}
		if receipt.RequestDigest != requestDigest {
			return nil, errBadRequest("request id already names different cash priority terms")
		}
		return s.acceptCashPriorityLocked(ctx, in.RequestID, receipt.SavedRevision, true, protection, now)
	}
	if in.ExpectedRevision != s.revision {
		return nil, &rpc.Error{Code: rpc.CodeSettingsConflict, Message: "Cash priority changed; refresh settings before saving"}
	}
	next := s.data
	next.Version = settingsdoc.Version
	next.CashSweep.CurrencyPriority = in.CurrencyPriority
	before, _ := json.Marshal(s.data.CashSweep.CurrencyPriority)
	after, _ := json.Marshal(in.CurrencyPriority)
	changed := !bytes.Equal(before, after)
	revision := s.revision
	if changed {
		revision++
	}
	rawReceipt, _ := json.Marshal(cashPriorityReceipt{Version: 1, Request: in, RequestDigest: requestDigest, Before: s.data.CashSweep.CurrencyPriority, SavedRevision: revision})
	input := corestore.EventInput{ScopeKey: stateio.DaemonStateScope, EventKey: eventKey, Type: cashPriorityReceiptType, Action: coreEventActionUpdate, Origin: rpc.OrderOriginAgent, OccurredAt: now().UTC(), PayloadJSON: rawReceipt}
	cas := corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: stateKindPlatformSettings, ExpectedRevision: s.revision}
	if changed {
		cas.JSON, err = json.Marshal(next)
		if err != nil {
			return nil, err
		}
		_, _, err = s.core.CompareAndSwapStateDocumentWithEvents(ctx, cas, []corestore.EventInput{input})
	} else {
		_, err = s.core.AppendEventsAtStateRevision(ctx, cas, []corestore.EventInput{input})
	}
	if errors.Is(err, corestore.ErrRevisionConflict) {
		return nil, &rpc.Error{Code: rpc.CodeSettingsConflict, Message: "Cash priority changed; refresh settings before saving"}
	}
	if err != nil {
		return nil, fmt.Errorf("cash priority save unconfirmed")
	}
	return s.acceptCashPriorityLocked(ctx, in.RequestID, revision, false, protection, now)
}

// The settings mutex is held by the caller. The authority write lock keeps a
// different writer's watermark failure from racing publication of this view.
func (s *platformSettingsStore) acceptCashPriorityLocked(ctx context.Context, requestID string, savedRevision int64, replay bool, protection *protectionPolicyManager, now func() time.Time) (*rpc.CashSweepPreferences, error) {
	var out rpc.CashSweepPreferences
	err := s.core.WithAcceptedStateDocument(ctx, stateio.DaemonStateScope, stateKindPlatformSettings, func(doc corestore.StateDocument, found bool) error {
		if found {
			data, err := settingsdoc.Decode(doc.JSON)
			if err != nil {
				return err
			}
			s.data, s.revision = data, doc.Revision
		} else if s.revision != 0 {
			return fmt.Errorf("runtime settings disappeared")
		}
		out = s.cashPriorityLocked(protection, now)
		out.RequestID, out.SavedRevision, out.Replay = requestID, savedRevision, replay
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("cash priority durability unconfirmed")
	}
	return &out, nil
}

// currentCashSweepPriority is consumed only after planning and reserve gates.
func (s *platformSettingsStore) currentCashSweepPriority() *string {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.data.CashSweep.CurrencyPriority == nil {
		return nil
	}
	v := *s.data.CashSweep.CurrencyPriority
	return &v
}
