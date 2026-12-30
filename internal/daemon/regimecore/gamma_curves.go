// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// The gamma curves are nearly all of a regime snapshot, change only when gamma
// is computed, and are stored with the gamma result. The stored snapshot
// therefore names them and leaves them out. The daemon holds and serves the
// whole snapshot; a start puts the curves back when the store still has the
// very ones the snapshot was built on, and says so where it has not. They are
// for display: no figure, band, verdict or fingerprint of the regime is read
// from them.
//
// The curves of a diagnostic result are stored nowhere else and stay.

// gammaCurvesReplaced is what a reader of the curves is told after a start
// that could not put them back.
const gammaCurvesReplaced = "The curves this result was built on were not found after a restart; the next regime refresh brings current ones."

// storedSnapshot is the stored document: the snapshot, and which curves were
// left out of it. A build that does not know gamma_curves skips it and serves
// the snapshot without curves.
type storedSnapshot struct {
	*rpc.RegimeSnapshotResult
	GammaCurves map[string]gammaCurvesRef `json:"gamma_curves,omitempty"`
}

// gammaCurvesRef names the curves of one gamma result by when it was computed
// and by what they are. The digest decides: a served result can take an index
// from a computation of that index alone.
type gammaCurvesRef struct {
	AsOf   time.Time `json:"as_of"`
	SHA256 string    `json:"sha256"`
}

type gammaCurves struct {
	All   []rpc.GammaProfilePoint `json:"profile"`
	Day0  []rpc.GammaProfilePoint `json:"profile_0dte"`
	Week1 []rpc.GammaProfilePoint `json:"profile_1to7"`
	Term  []rpc.GammaProfilePoint `json:"profile_term"`
}

func gammaCurvesOf(c *rpc.GammaZeroComputed) gammaCurves {
	return gammaCurves{All: c.Profile, Day0: c.Profile0DTE, Week1: c.Profile1to7, Term: c.ProfileTerm}
}

func (g gammaCurves) putInto(c *rpc.GammaZeroComputed) {
	c.Profile, c.Profile0DTE, c.Profile1to7, c.ProfileTerm = g.All, g.Day0, g.Week1, g.Term
}

func (g gammaCurves) empty() bool {
	return len(g.All) == 0 && len(g.Day0) == 0 && len(g.Week1) == 0 && len(g.Term) == 0
}

func (g gammaCurves) ref(asOf time.Time) (gammaCurvesRef, error) {
	raw, err := json.Marshal(g)
	if err != nil {
		return gammaCurvesRef{}, fmt.Errorf("encode gamma curves: %w", err)
	}
	digest := sha256.Sum256(raw)
	return gammaCurvesRef{AsOf: asOf.UTC(), SHA256: hex.EncodeToString(digest[:])}, nil
}

// gammaParts are the results in c that can have curves, by name: the index, or
// "result" for the result itself.
func gammaParts(c *rpc.GammaZeroComputed) map[string]*rpc.GammaZeroComputed {
	parts := map[string]*rpc.GammaZeroComputed{}
	if c == nil {
		return parts
	}
	parts["result"] = c
	for index, part := range c.PerIndex {
		if part != nil {
			parts[index] = part
		}
	}
	return parts
}

// storedSnapshotDocument is the document to store for the whole snapshot raw.
func storedSnapshotDocument(raw []byte) ([]byte, error) {
	var snapshot rpc.RegimeSnapshotResult
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return nil, fmt.Errorf("read regime snapshot for storing: %w", err)
	}
	refs := map[string]gammaCurvesRef{}
	for name, part := range gammaParts(snapshot.GammaZero.Envelope.Result) {
		curves := gammaCurvesOf(part)
		if curves.empty() {
			continue
		}
		ref, err := curves.ref(part.AsOf)
		if err != nil {
			return nil, err
		}
		refs[name] = ref
		gammaCurves{}.putInto(part)
	}
	if len(refs) == 0 {
		return raw, nil
	}
	stored, err := json.Marshal(storedSnapshot{&snapshot, refs})
	if err != nil {
		return nil, fmt.Errorf("encode stored regime snapshot: %w", err)
	}
	return stored, nil
}

// wholeSnapshotDocument is the snapshot of a stored document with its curves,
// taken from the gamma results the store holds now. A document that left none
// out is returned as it is. read is called only when there are curves to find.
func wholeSnapshotDocument(stored []byte, read func() []*rpc.GammaZeroComputed) ([]byte, error) {
	var document storedSnapshot
	if err := json.Unmarshal(stored, &document); err != nil {
		return nil, fmt.Errorf("read stored regime snapshot: %w", err)
	}
	if len(document.GammaCurves) == 0 {
		return stored, nil
	}
	held := map[gammaCurvesRef]gammaCurves{}
	if read != nil {
		for _, result := range read() {
			for _, part := range gammaParts(result) {
				curves := gammaCurvesOf(part)
				ref, err := curves.ref(part.AsOf)
				if err != nil {
					return nil, err
				}
				held[ref] = curves
			}
		}
	}
	parts := gammaParts(document.GammaZero.Envelope.Result)
	for name, ref := range document.GammaCurves {
		part := parts[name]
		if part == nil {
			continue
		}
		ref.AsOf = ref.AsOf.UTC()
		if curves, ok := held[ref]; ok && part.AsOf.Equal(ref.AsOf) {
			curves.putInto(part)
		} else {
			part.ProfilesUnavailable = gammaCurvesReplaced
		}
	}
	whole, err := json.Marshal(document.RegimeSnapshotResult)
	if err != nil {
		return nil, fmt.Errorf("encode regime snapshot with its gamma curves: %w", err)
	}
	return whole, nil
}
