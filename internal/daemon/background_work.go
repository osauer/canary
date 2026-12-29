// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"
)

// backgroundWork owns the jobs a request or a loop starts and does not wait
// for: a history read whose bars the next run finds, the refresh of a cache.
// A job outlives the request that started it and ends with the daemon, before
// daemon.db closes under it.
//
// Only a job that returns promptly once its context ends belongs here, since
// shutdown waits for it. The zero value is ready.
type backgroundWork struct {
	mu      sync.Mutex
	stopped bool
	life    context.Context // made by the first start; ends with stopAndWait
	end     context.CancelFunc
	wg      sync.WaitGroup
}

// start runs job on a context that keeps ctx's values, not its end or its
// deadline. It reports false, and runs nothing, once the daemon is stopping.
func (w *backgroundWork) start(ctx context.Context, job func(context.Context)) bool {
	jobCtx, end, ok := w.admit(ctx)
	if ok {
		w.wg.Go(func() {
			defer end()
			job(jobCtx)
		})
	}
	return ok
}

// admit is start for a caller that runs the job itself, in a goroutine it
// owns: stopAndWait waits until end is called.
func (w *backgroundWork) admit(ctx context.Context) (jobCtx context.Context, end func(), ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return nil, nil, false
	}
	if w.life == nil {
		w.life, w.end = context.WithCancel(context.Background())
	}
	jobCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	release := context.AfterFunc(w.life, cancel)
	w.wg.Add(1)
	return jobCtx, func() {
		release()
		cancel()
		w.wg.Done()
	}, true
}

// pastEnd is ctx for a step that the end of ctx must not cut off, be it the
// request's deadline or the daemon's stop: when ctx ends, or if it already has,
// it lives on for grace, so whoever waits for the step waits no longer than that.
func pastEnd(ctx context.Context, grace time.Duration) (context.Context, context.CancelFunc) {
	out, cancel := context.WithCancel(context.WithoutCancel(ctx))
	release := context.AfterFunc(ctx, func() { time.AfterFunc(grace, cancel) })
	return out, func() { release(); cancel() }
}

// toRecordOutcome is ctx for writing down what became of something sent to the
// broker. The request that sent it may be over by then; what was sent stays
// sent, and without its outcome nothing later could say so. A stop waits for a
// running request as long as this lets the write go on (requestStopGrace).
func toRecordOutcome(ctx context.Context) (context.Context, context.CancelFunc) {
	return pastEnd(ctx, requestStopGrace)
}

// stopAndWait ends every job, admits no other and returns when all have
// returned. A job is admitted under the lock that marks the stop, so none
// can start behind the wait.
func (w *backgroundWork) stopAndWait() {
	w.mu.Lock()
	w.stopped = true
	if w.end != nil {
		w.end()
	}
	w.mu.Unlock()
	w.wg.Wait()
}

// runningRequests counts the requests being answered, so a stop can wait for
// what they still have to record before daemon.db closes under them: the
// outcome of an order whose frame has left, above all. It counts every
// request but the streams, not a list of those that write orders, which a new
// method could be missing from. The zero value is ready.
type runningRequests struct {
	mu      sync.Mutex
	stopped bool
	until   time.Time // when the stop gives up waiting
	methods map[string]int
	done    chan struct{} // closed once stopped and none is left
}

// begin admits a request, or reports false once the daemon is stopping: a
// client whose connection is still open gets no answer from a closed store.
func (r *runningRequests) begin(method string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return false
	}
	if r.methods == nil {
		r.methods = map[string]int{}
	}
	r.methods[method]++
	return true
}

func (r *runningRequests) end(method string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.methods[method]--; r.methods[method] == 0 {
		delete(r.methods, method)
	}
	if r.stopped && len(r.methods) == 0 {
		close(r.done)
	}
}

// stopAndWait admits no further request and returns when none is left, or the
// methods still running when limit has passed since the first call.
func (r *runningRequests) stopAndWait(limit time.Duration) (left []string) {
	r.mu.Lock()
	if !r.stopped {
		r.stopped, r.until, r.done = true, time.Now().Add(limit), make(chan struct{})
		if len(r.methods) == 0 {
			close(r.done)
		}
	}
	done, wait := r.done, time.Until(r.until)
	r.mu.Unlock()
	select {
	case <-done:
		return nil
	case <-time.After(wait):
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Sorted(maps.Keys(r.methods))
}
