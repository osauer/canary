// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package reportingsetup

// Short forms of production entry points that only tests call. They live
// here so the shipped package holds nothing production cannot reach.

// Addr returns the bound loopback host:port.
func (s *Server) Addr() string {
	return s.addr
}
