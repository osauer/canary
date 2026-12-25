// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package proposallog

import (
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

type OpportunityEvent struct {
	Broker             string                            `json:"broker,omitempty"`
	Version            int                               `json:"version"`
	At                 time.Time                         `json:"at"`
	Type               string                            `json:"type"`
	Key                string                            `json:"key,omitempty"`
	Revision           string                            `json:"revision,omitempty"`
	AccountID          string                            `json:"account_id,omitempty"`
	AccountMode        string                            `json:"account_mode,omitempty"`
	PolicyID           string                            `json:"policy_id,omitempty"`
	PolicyVersion      int                               `json:"policy_version,omitempty"`
	PolicyFingerprint  rpc.Fingerprint                   `json:"policy_fingerprint,omitzero"`
	PreviewTokenID     string                            `json:"preview_token_id,omitempty"`
	OrderRef           string                            `json:"order_ref,omitempty"`
	Message            string                            `json:"message,omitempty"`
	Reason             string                            `json:"reason,omitempty"`
	SourceFingerprints rpc.OpportunitySourceFingerprints `json:"source_fingerprints,omitzero"`
}

func OpportunityIgnoreKey(scope stateio.BrokerScope, key string) string {
	return strings.ToUpper(strings.TrimSpace(scope.KeyAccount())) + "|" + strings.ToLower(strings.TrimSpace(scope.Mode)) + "|" + strings.TrimSpace(key)
}

const EventVersion = 1

type Event struct {
	Broker             string                              `json:"broker,omitempty"`
	Version            int                                 `json:"version"`
	At                 time.Time                           `json:"at"`
	Type               string                              `json:"type"`
	Key                string                              `json:"key,omitempty"`
	Revision           string                              `json:"revision,omitempty"`
	Bucket             string                              `json:"bucket,omitempty"`
	AccountID          string                              `json:"account_id,omitempty"`
	AccountMode        string                              `json:"account_mode,omitempty"`
	PolicyID           string                              `json:"policy_id,omitempty"`
	PolicyVersion      int                                 `json:"policy_version,omitempty"`
	PolicyFingerprint  rpc.Fingerprint                     `json:"policy_fingerprint,omitzero"`
	PreviewTokenID     string                              `json:"preview_token_id,omitempty"`
	OrderRef           string                              `json:"order_ref,omitempty"`
	Message            string                              `json:"message,omitempty"`
	Reason             string                              `json:"reason,omitempty"`
	SourceFingerprints rpc.TradeProposalSourceFingerprints `json:"source_fingerprints,omitzero"`
	// Shadow records that the row was generated under a shadow-mode bucket,
	// so the journal distinguishes observation from an offer to act.
	Shadow bool `json:"shadow,omitempty"`
	// Strategy, Sleeve and ConID name a strategy_rebalance row's register
	// entry, its sleeve and its line.
	Strategy string `json:"strategy,omitempty"`
	Sleeve   string `json:"sleeve,omitempty"`
	ConID    int    `json:"con_id,omitempty"`
}

func OperationalEvent(eventType string) bool {
	return eventType == "ignored" || eventType == "unignored" || eventType == "submitted"
}

func OperationalOpportunityEvent(eventType string) bool {
	return eventType == "ignored" || eventType == "submitted"
}

func EventValid(ev Event) bool {
	if ev.Version != EventVersion || ev.At.IsZero() || strings.TrimSpace(ev.Type) == "" {
		return false
	}
	if ev.Type == "ignored" || ev.Type == "unignored" {
		return strings.TrimSpace(ev.Key) != "" && stateio.RecordScope(ev.Broker, ev.AccountID, ev.AccountMode).Concrete()
	}
	return true
}

func OpportunityEventValid(ev OpportunityEvent) bool {
	if ev.Version != 1 || ev.At.IsZero() || strings.TrimSpace(ev.Type) == "" {
		return false
	}
	if ev.Type == "ignored" {
		return strings.TrimSpace(ev.Key) != "" && stateio.RecordScope(ev.Broker, ev.AccountID, ev.AccountMode).Concrete()
	}
	return true
}

func EventFor(eventType string, prop rpc.TradeProposal, at time.Time, tokenID, orderRef, msg string) Event {
	ev := Event{At: at, Type: eventType, Key: prop.Key, Revision: prop.Revision, Bucket: prop.Bucket, PolicyID: prop.PolicyID, PolicyVersion: prop.PolicyVersion, PolicyFingerprint: prop.PolicyFingerprint, PreviewTokenID: tokenID, OrderRef: orderRef, Message: msg, SourceFingerprints: prop.SourceFingerprints, Shadow: prop.Shadow}
	if prop.Bucket == rpc.TradeProposalBucketStrategyRebalance && prop.Core != nil {
		// The entry's id and sleeve go with its row's events, so its fills
		// are found by the row's order reference (strategy_placement.go)
		// and scored in its sleeve.
		ev.Strategy, ev.Sleeve, ev.ConID = prop.Core.Strategy, prop.Core.Sleeve, prop.Core.ConID
	}
	return ev
}

func IgnoreKey(scope stateio.BrokerScope, key string) string {
	return strings.ToUpper(strings.TrimSpace(scope.KeyAccount())) + "|" + strings.ToLower(strings.TrimSpace(scope.Mode)) + "|" + key
}
