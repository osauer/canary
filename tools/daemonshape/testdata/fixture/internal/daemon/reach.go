// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

func (s *Server) reach() int {
	go func() {}()
	return s.cache.rows["x"] + len(long())
}

// allowed uses the same group without a breach, and starts work that the
// group's WaitGroup waits for.
func (s *Server) allowed() int {
	s.cache.hits.Add(1)
	s.cache.wg.Add(1)
	go func() { defer s.cache.wg.Done() }()
	return s.cache.own["x"]
}
