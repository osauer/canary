// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

func (s *Server) reach() int {
	go func() {}()
	return s.cache.rows["x"] + len(long())
}

// allowed starts work that a WaitGroup field waits for, and work whose end it
// waits for itself.
func (s *Server) allowed() int {
	s.cache.wg.Add(1)
	go func() { defer s.cache.wg.Done() }()
	done := make(chan struct{})
	go func() { defer close(done) }()
	<-done
	return 0
}
