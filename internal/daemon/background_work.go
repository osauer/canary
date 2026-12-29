// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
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

// pastStop is ctx for a step that a stop must not cut off: when ctx ends, it
// lives on for grace, so whoever waits for the step waits no longer than that.
func pastStop(ctx context.Context, grace time.Duration) (context.Context, context.CancelFunc) {
	out, cancel := context.WithCancel(context.WithoutCancel(ctx))
	release := context.AfterFunc(ctx, func() { time.AfterFunc(grace, cancel) })
	return out, func() { release(); cancel() }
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
