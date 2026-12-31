// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"crypto/sha256"
	"testing"
)

// The digest read returns what a full read would verify, without the content.
func TestStateDocumentDigestMatchesTheStoredDocument(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	if _, _, ok, err := s.StateDocumentDigest(t.Context(), "market/synthetic", "synthetic.v1"); err != nil || ok {
		t.Fatalf("absent document: ok=%v err=%v, want absent", ok, err)
	}
	payload := []byte(`{"version":1,"value":42}`)
	saved, err := s.CompareAndSwapStateDocument(t.Context(), StateDocumentCAS{ScopeKey: "market/synthetic", Kind: "synthetic.v1", JSON: payload})
	if err != nil {
		t.Fatal(err)
	}
	revision, digest, ok, err := s.StateDocumentDigest(t.Context(), "market/synthetic", "synthetic.v1")
	if err != nil || !ok {
		t.Fatalf("stored document: ok=%v err=%v", ok, err)
	}
	if revision != saved.Revision {
		t.Fatalf("revision = %d, want %d", revision, saved.Revision)
	}
	if digest != sha256.Sum256(payload) {
		t.Fatal("digest does not match the stored payload")
	}
	if _, _, _, err := s.StateDocumentDigest(t.Context(), "", "synthetic.v1"); err == nil {
		t.Fatal("accepted an empty scope key")
	}
}
