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

// carrier hides Server in a field; its method counts with Server's own.
type carrier struct{ s *Server }

func (c carrier) hidden() int { return c.s.reach() }

// deepCarrier hides Server two levels deep inside a slice of structs; its
// method still counts with Server's own.
type deepCarrier struct{ items []carrier }

func (d deepCarrier) deeplyHidden() int { return d.items[0].hidden() }
