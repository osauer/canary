// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

func (s *Server) reach() int {
	go func() {}()
	return s.cache.rows["x"] + len(long())
}
