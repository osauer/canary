// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import "github.com/osauer/canary/v5/internal/daemon/bondsource"

// bondEvidenceSupport returns the server's sources, built on first use.
func (s *Server) bondEvidenceSupport() *bondsource.Issuers {
	b := s.bondSupport()
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.evidence == nil {
		b.evidence = &bondsource.Issuers{Offline: s.storage.disableMacroSources}
	}
	return b.evidence
}
