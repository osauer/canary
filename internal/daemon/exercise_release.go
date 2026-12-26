// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A sent exercise keeps its option and shares reserved until its outcome is
// known. A completed one leaves a broker statement (exercise_reconcile.go); a
// refused one leaves nothing that proves it: IBKR documents no code for it,
// and TWS can hold an accepted request until the clearing cutoff, so holdings
// that have not moved prove nothing yet. So a person who has checked TWS says
// it, and the daemon only refuses what its holdings contradict.

const exerciseHumanRefusalProvenance = "human-attested broker refusal"

// exerciseReleaseKind is a document of its own: a build that does not know it
// goes on holding the reservation.
const exerciseReleaseKind = "exercise_releases"

type exerciseRelease struct {
	Broker        string    `json:"broker,omitempty"`
	Account       string    `json:"account"`
	Mode          string    `json:"mode"`
	RequestRef    string    `json:"request_ref"`
	Revision      string    `json:"revision"`
	BrokerCode    int       `json:"broker_code,omitempty"`
	BrokerMessage string    `json:"broker_message,omitempty"`
	At            time.Time `json:"at"`
	Provenance    string    `json:"provenance"`
}

// exerciseReleaseDocument keys each release by the request's preview token.
type exerciseReleaseDocument struct {
	Version  int                        `json:"version"`
	Releases map[string]exerciseRelease `json:"releases"`
}

func (s *Server) exerciseReleases(ctx context.Context) (exerciseReleaseDocument, int64, error) {
	out := exerciseReleaseDocument{Version: 1, Releases: map[string]exerciseRelease{}}
	var revision int64
	if s == nil || s.coreStore == nil {
		return out, 0, fmt.Errorf("exercise release durability unavailable")
	}
	err := s.coreStore.WithAcceptedStateDocument(ctx, stateio.DaemonStateScope, exerciseReleaseKind, func(doc corestore.StateDocument, found bool) error {
		if !found {
			return nil
		}
		if err := stateio.DecodeStrictJSON(doc.JSON, &out); err != nil || out.Version != 1 || out.Releases == nil {
			return fmt.Errorf("invalid exercise release document")
		}
		for key, r := range out.Releases {
			if strings.TrimSpace(key) == "" || strings.TrimSpace(r.RequestRef) == "" || strings.TrimSpace(r.Revision) == "" || r.At.IsZero() || r.Provenance != exerciseHumanRefusalProvenance ||
				!brokerScopeConcrete(stateio.RecordScope(r.Broker, r.Account, r.Mode)) {
				return fmt.Errorf("invalid exercise release entry")
			}
		}
		revision = doc.Revision
		return nil
	})
	return out, revision, err
}

// releaseRefusedExercise ends the reservation of a request a person at a
// terminal says IBKR refused. It refuses while the broker's current holdings
// differ from those the request was sent on: an option line or shares that
// moved may be the exercise itself.
func (s *Server) releaseRefusedExercise(ctx context.Context, p rpc.ExerciseReconcileParams) (*rpc.ExerciseReconcileResult, error) {
	ref, revision := strings.TrimSpace(p.RequestRef), strings.TrimSpace(p.Revision)
	if ref == "" || revision == "" || p.ConfirmComplete || strings.TrimSpace(p.EvidenceID) != "" {
		return nil, errBadRequest("a refused exercise is released by request and revision alone; evidence and confirmation of completion belong to a completed one")
	}
	s.brokerWrites.brokerWriteMu.Lock()
	defer s.brokerWrites.brokerWriteMu.Unlock()
	scope := s.currentBrokerStateScope()
	if !brokerScopeConcrete(scope) {
		return nil, fmt.Errorf("current account and paper/live mode are required")
	}
	releases, docRevision, err := s.exerciseReleases(ctx)
	if err != nil {
		return nil, err
	}
	answer := func(r exerciseRelease, replay bool) *rpc.ExerciseReconcileResult {
		return &rpc.ExerciseReconcileResult{Accepted: true, Released: true, Replay: replay, RequestRef: r.RequestRef, Revision: r.Revision, Provenance: r.Provenance, AsOf: r.At}
	}
	for _, r := range releases.Releases {
		if r.RequestRef == ref && r.Revision == revision && sameBrokerScope(stateio.RecordScope(r.Broker, r.Account, r.Mode), scope) {
			return answer(r, true), nil
		}
	}
	pending, err := s.pendingExercises(ctx, scope)
	if err != nil {
		return nil, err
	}
	var selected *pendingExerciseRecord
	for i := range pending {
		if pending[i].Event.OrderRef == ref && pending[i].Revision == revision {
			if selected != nil {
				return nil, fmt.Errorf("exercise request reference is ambiguous")
			}
			selected = &pending[i]
		}
	}
	if selected == nil {
		return nil, errBadRequest("pending exercise request or revision changed; list exercises again")
	}
	reserved := selected.Event.ExerciseReservation
	if reserved == nil {
		return nil, errBadRequest("this request was recorded without its holdings, so Canary cannot check that they are unchanged; it stays reserved")
	}
	binding, err := s.exerciseHoldings(ctx, scope, *selected, reserved.OptionBefore, reserved.UnderlyingBefore)
	if err != nil {
		return nil, fmt.Errorf("the option and its shares must be held as they were when the exercise was sent; it stays reserved: %w", err)
	}
	release := exerciseRelease{Broker: scope.BrokerField(), Account: scope.Account, Mode: scope.Mode, RequestRef: ref, Revision: revision,
		BrokerCode: selected.BrokerCode, BrokerMessage: selected.BrokerMessage, At: s.orderNow(), Provenance: exerciseHumanRefusalProvenance}
	releases.Releases[selected.Event.PreviewTokenID] = release
	raw, err := json.Marshal(releases)
	if err != nil {
		return nil, err
	}
	receipt, err := json.Marshal(release)
	if err != nil {
		return nil, err
	}
	committed, err := s.withStableBrokerEvidence(binding, func() error {
		_, _, persistErr := s.coreStore.CompareAndSwapStateDocumentWithEvents(ctx, corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: exerciseReleaseKind, ExpectedRevision: docRevision, JSON: raw},
			[]corestore.EventInput{{ScopeKey: stateio.DaemonStateScope, EventKey: "exercise-released:" + selected.Event.PreviewTokenID, Type: "exercise_released", Action: coreEventActionUpdate, Origin: rpc.OrderOriginHumanTTY, OccurredAt: release.At, PayloadJSON: receipt}})
		return persistErr
	})
	if !committed && err == nil {
		err = fmt.Errorf("broker evidence changed")
	}
	if err != nil {
		return nil, fmt.Errorf("the exercise stays reserved: %w", err)
	}
	return answer(release, false), nil
}
