// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The registry is saved at each change of an alert, and nearly all of it is
// alerts that recovered weeks ago. Those nobody has observed for a week are
// therefore stored in a document of their own. An alert stands in one of the
// two, and both are written in one commit when one moves, so a crash cannot
// lose it or show it twice. Memory always holds them all.
//
// A build that knows only the registry reads every alert of the last week as
// before. One that comes back after that is opened there and not reopened. It
// leaves this document alone, and the next build that knows it takes the
// registry's word where both have an alert.

const (
	// SettledEpisodesStateKind is the document of the settled alerts.
	SettledEpisodesStateKind = "alert_episodes_settled"
	settledEpisodesVersion   = 1
	// settledAfterDays is how long nobody has observed a settled alert.
	settledAfterDays = 7
)

var _ = corestore.StoredAs[settledEpisodesDocument](SettledEpisodesStateKind)

type settledEpisodesDocument struct {
	Version  int                          `json:"version"`
	Episodes []alertEpisodeRegistryRecord `json:"episodes"`
}

// settledEpisodes is the document as it is stored: its bytes and revision,
// both zero without one.
type settledEpisodes struct {
	raw      []byte
	revision int64
}

// split takes the settled alerts out of document. raw is the document they
// belong in, nil when there is none and none is due. The bound is a whole day,
// so alerts that only grow old move once a day.
func (stored settledEpisodes) split(document alertEpisodeRegistryDocument) (current alertEpisodeRegistryDocument, raw []byte, err error) {
	before := document.UpdatedAt.UTC().Truncate(24*time.Hour).AddDate(0, 0, -settledAfterDays)
	settled := settledEpisodesDocument{Version: settledEpisodesVersion, Episodes: []alertEpisodeRegistryRecord{}}
	current = document
	current.Scopes = slices.Clone(document.Scopes)
	for i := range current.Scopes {
		kept := []alertEpisodeRegistryRecord{}
		for _, record := range current.Scopes[i].Episodes {
			if record.State == rpc.AlertEpisodeRecovered && !record.EmitRecovered && record.ObservedAt.Before(before) && record.LastSourceObservedAt.Before(before) {
				settled.Episodes = append(settled.Episodes, record)
			} else {
				kept = append(kept, record)
			}
		}
		current.Scopes[i].Episodes = kept
	}
	if len(settled.Episodes) == 0 && stored.revision == 0 {
		return document, nil, nil
	}
	raw, err = json.Marshal(settled)
	return current, raw, err
}

// joinSettledEpisodes puts the settled alerts back into document, up to the
// limit of recovered ones a registry keeps.
func joinSettledEpisodes(ctx context.Context, core *corestore.Store, document *alertEpisodeRegistryDocument, inactiveLimit int) (settledEpisodes, error) {
	stored, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, SettledEpisodesStateKind)
	if err != nil || !ok {
		return settledEpisodes{}, err
	}
	var settled settledEpisodesDocument
	if err := json.Unmarshal(stored.JSON, &settled); err != nil {
		return settledEpisodes{}, err
	}
	if settled.Version != settledEpisodesVersion {
		return settledEpisodes{}, fmt.Errorf("unsupported version %d", settled.Version)
	}
	for i := range document.Scopes {
		scope := &document.Scopes[i]
		known := map[string]bool{}
		for _, record := range scope.Episodes {
			known[record.EpisodeKey] = true
		}
		for _, record := range settled.Episodes {
			if record.AuthorityScope == scope.AuthorityScope && !known[record.EpisodeKey] {
				scope.Episodes = append(scope.Episodes, record)
			}
		}
		trimInactiveAlertEpisodes(scope, inactiveLimit)
		slices.SortFunc(scope.Episodes, func(a, b alertEpisodeRegistryRecord) int { return strings.Compare(a.EpisodeKey, b.EpisodeKey) })
	}
	return settledEpisodes{raw: stored.JSON, revision: stored.Revision}, nil
}

// save hands next to the store at the time at, under the registry's save rule,
// and returns the stored registry as SaveStateDocument does. When an alert has
// settled or come back, both documents are written at once. The caller holds
// mu.
func (r *EpisodeRegistry) save(ctx context.Context, at time.Time, next alertEpisodeRegistryDocument) (corestore.StateDocument, error) {
	current, settled, err := r.settled.split(next)
	if err != nil {
		return corestore.StateDocument{}, err
	}
	raw, err := json.Marshal(current)
	if err != nil {
		return corestore.StateDocument{}, err
	}
	update := corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: EpisodeRegistryStateKind, ExpectedRevision: r.revision, JSON: raw}
	if string(settled) == string(r.settled.raw) {
		return r.core.SaveStateDocument(ctx, at, update)
	}
	saved, err := r.core.SaveStateDocuments(ctx, corestore.StateCommit{Documents: []corestore.StateDocumentCAS{update, {
		ScopeKey: stateio.DaemonStateScope, Kind: SettledEpisodesStateKind, ExpectedRevision: r.settled.revision, JSON: settled,
	}}}, nil)
	if err != nil {
		return corestore.StateDocument{}, err
	}
	if len(saved) != 2 {
		return corestore.StateDocument{}, errors.New("the settled alerts were not saved with the registry")
	}
	r.settled = settledEpisodes{raw: settled, revision: saved[1].Revision}
	return saved[0], nil
}
