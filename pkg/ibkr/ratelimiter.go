// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/osauer/canary/v4/pkg/ibkr/internal/logging"
)

var rateLimiterLogger = logging.Component("IBKR RateLimiter")

// RateLimiter manages rate limiting for IBKR API requests. The IBKR limits it
// enforces are recorded on the individual buckets and semaphores below.
type RateLimiter struct {
	// Token buckets for different rate limits
	messageRate    *TokenBucket // General messages: 40/sec (safe from 50/sec max)
	historicalRate *TokenBucket // Historical data: 60 requests per 10 minutes

	// Semaphores for concurrent limits
	historicalConcurrent *Semaphore // Max 50 concurrent historical requests
	marketDataSubs       *Semaphore // Max 100 concurrent market data subscriptions (retail)

	// Background-lane admission pools (see backgroundMessageSlots). One per
	// token bucket a background request can pre-book.
	backgroundMessage    *Semaphore
	backgroundHistorical *Semaphore

	// Queue for pacing requests
	requestQueue chan *RateLimitedRequest

	// Metrics
	metrics   *RateLimiterMetrics
	metricsMu sync.RWMutex

	// Circuit breaker for repeated rate limit violations
	circuitMu        sync.Mutex
	circuitOpenUntil time.Time
	circuitThreshold int
	circuitCooldown  time.Duration

	// Historical-only pause after repeated historical pacing violations
	// (error 162). It shares the threshold and cooldown above and is guarded
	// by circuitMu; it never refuses anything but RequestTypeHistorical.
	historicalPacingErrors    int
	lastHistoricalPacingError time.Time
	historicalOpenUntil       time.Time

	// Control
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	// submitTimeoutFn is an internal test seam for proving that a request
	// canceled by the limiter's own completion deadline cannot run later.
	// Production leaves it nil and uses submitTimeout.
	submitTimeoutFn func(RequestType) time.Duration
}

// RateLimiterMetrics is a snapshot of the limiter's counters and rates, as
// returned by [RateLimiter.GetMetrics].
type RateLimiterMetrics struct {
	TotalRequests        uint64
	ThrottledRequests    uint64
	RejectedRequests     uint64
	CurrentQueueDepth    int
	MessageRatePerSec    float64
	HistoricalRatePerMin float64
	LastRateLimitError   time.Time
	ConsecutiveErrors    int
}

// RateLimitedRequest wraps a scheduler-owned request with rate-limit metadata.
// It remains exported for v2 source compatibility.
type RateLimitedRequest struct {
	Type       RequestType
	Priority   RequestPriority
	Context    context.Context
	SendFunc   func(context.Context) error
	ResultChan chan error
	Timestamp  time.Time
	Retries    int
	MaxRetries int
}

// RequestType categorizes IBKR requests so each is paced by the right bucket.
type RequestType int

// Request types select the limiter bucket and pacing policy used for a call.
const (
	RequestTypeGeneral RequestType = iota
	RequestTypeMarketData
	RequestTypeHistorical
	RequestTypeOrder
	RequestTypeHeartbeat
	// RequestTypeMarketDataCancel frees a read subscription even during a
	// pacing cooldown. It still consumes the general message-rate token.
	RequestTypeMarketDataCancel
)

// RequestPriority selects the pacing lane for a submitted request. The
// default (PriorityInteractive) is right for caller-facing work; bulk
// prewarm/fan-out traffic opts into PriorityBackground via
// WithRequestPriority so a cold-boot fan-out cannot starve an interactive
// read that arrives mid-flight.
type RequestPriority int

const (
	// PriorityInteractive requests reserve pacing tokens immediately, in
	// arrival order. This is the default for any context without an
	// explicit priority.
	PriorityInteractive RequestPriority = iota
	// PriorityBackground requests must hold one of a small pool of
	// in-flight slots before reserving pacing tokens. The pool bounds how
	// many token reservations a fan-out can book ahead of an interactive
	// arrival, so the interactive request waits behind at most the pool,
	// not the whole fan-out. Token reservations stay FIFO across lanes and
	// slots release as sends complete, so background work keeps the full
	// bucket rate whenever no interactive request is competing — bounded
	// interactive delay, no starvation in either direction.
	PriorityBackground
)

// Background-lane pool sizes. A background request's token debt is capped
// at the pool size, so the worst-case interactive wait becomes
// (pool+1)/refill — ~225 ms on the 40/s message bucket and ~30 s on the
// 0.1/s historical bucket — instead of the fan-out's full drain time.
// The pools are sized to keep each bucket's refill rate saturated by
// background work alone (slots turn over as fast as tokens refill).
const (
	backgroundMessageSlots    = 8
	backgroundHistoricalSlots = 2
)

type requestPriorityContextKey struct{}

// WithRequestPriority returns a context whose connector requests submit on
// the given pacing lane. The priority travels with ctx through the
// connector's send paths; contexts without it submit as PriorityInteractive.
func WithRequestPriority(ctx context.Context, p RequestPriority) context.Context {
	return context.WithValue(ctx, requestPriorityContextKey{}, p)
}

// RequestPriorityFrom reports the pacing lane a context carries; contexts
// without one submit as PriorityInteractive.
func RequestPriorityFrom(ctx context.Context) RequestPriority { return requestPriorityFrom(ctx) }

func requestPriorityFrom(ctx context.Context) RequestPriority {
	if ctx == nil {
		return PriorityInteractive
	}
	if p, ok := ctx.Value(requestPriorityContextKey{}).(RequestPriority); ok {
		return p
	}
	return PriorityInteractive
}

// effectivePriority reads the context's pacing lane. Broker writes and
// heartbeats never queue behind the background pool, whatever their
// context says: orders because interactive latency is part of the write
// contract, heartbeats because they keep the session alive.
func effectivePriority(ctx context.Context, reqType RequestType) RequestPriority {
	switch reqType {
	case RequestTypeOrder, RequestTypeHeartbeat:
		return PriorityInteractive
	}
	return requestPriorityFrom(ctx)
}

// TokenBucket implements the token-bucket algorithm for rate limiting. It is
// safe for concurrent use.
type TokenBucket struct {
	capacity   int     // Max tokens
	tokens     float64 // Current tokens (float for fractional refill)
	refillRate float64 // Tokens per second
	lastRefill time.Time
	mu         sync.Mutex
}

// NewTokenBucket creates a full token bucket holding at most capacity tokens
// and refilling at refillRate tokens per second.
func NewTokenBucket(capacity int, refillRate float64) *TokenBucket {
	return &TokenBucket{
		capacity:   capacity,
		tokens:     float64(capacity), // Start full
		refillRate: refillRate,
		lastRefill: time.Now(),
	}
}

// TryAcquire takes n tokens without blocking and reports whether it did.
func (tb *TokenBucket) TryAcquire(n int) bool {
	if n <= 0 {
		return true
	}

	tb.mu.Lock()
	defer tb.mu.Unlock()

	tb.refillLocked(time.Now())
	if tb.tokens < float64(n) {
		return false
	}
	tb.tokens -= float64(n)
	return true
}

// WaitForTokens blocks until n tokens are available or ctx is done. It
// returns an error at once when n exceeds the bucket's capacity.
func (tb *TokenBucket) WaitForTokens(ctx context.Context, n int) error {
	if n <= 0 {
		return nil
	}
	if n > tb.capacity {
		return fmt.Errorf("token request %d exceeds bucket capacity %d", n, tb.capacity)
	}

	for {
		delay, reserved := tb.reserve(n, time.Now())
		if delay == 0 {
			return nil
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			if reserved {
				tb.cancelReservation(n, time.Now())
			}
			return ctx.Err()
		case <-timer.C:
			if reserved {
				return nil
			}
		}
	}
}

func (tb *TokenBucket) reserve(n int, now time.Time) (time.Duration, bool) {
	tb.mu.Lock()
	defer tb.mu.Unlock()

	tb.refillLocked(now)

	if tb.tokens >= float64(n) {
		tb.tokens -= float64(n)
		return 0, true
	}
	if tb.refillRate <= 0 {
		return time.Second, false
	}

	needed := float64(n) - tb.tokens
	delay := max(time.Duration(needed/tb.refillRate*float64(time.Second)), time.Millisecond)
	tb.tokens -= float64(n)
	return delay, true
}

func (tb *TokenBucket) refillLocked(now time.Time) {
	elapsed := now.Sub(tb.lastRefill).Seconds()
	if elapsed < 0 {
		elapsed = 0
	}
	tb.tokens = min(float64(tb.capacity), tb.tokens+elapsed*tb.refillRate)
	tb.lastRefill = now
}

func (tb *TokenBucket) cancelReservation(n int, now time.Time) {
	tb.mu.Lock()
	defer tb.mu.Unlock()

	tb.refillLocked(now)
	tb.tokens = min(float64(tb.capacity), tb.tokens+float64(n))
}

// Semaphore limits concurrent operations.
type Semaphore struct {
	ch chan struct{}
}

// NewSemaphore creates a semaphore with the given capacity.
func NewSemaphore(capacity int) *Semaphore {
	return &Semaphore{
		ch: make(chan struct{}, capacity),
	}
}

// Acquire blocks until a slot is available or ctx is done.
func (s *Semaphore) Acquire(ctx context.Context) error {
	select {
	case s.ch <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// acquireUntil is Acquire for a slot that only exists while its session does:
// it fails with errMarketDataAdmissionEnded once ended closes.
func (s *Semaphore) acquireUntil(ctx context.Context, ended <-chan struct{}) error {
	select {
	case <-ended:
		return errMarketDataAdmissionEnded
	default:
	}
	select {
	case s.ch <- struct{}{}:
		return nil
	case <-ended:
		return errMarketDataAdmissionEnded
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TryAcquire takes a slot without blocking and reports whether it did.
func (s *Semaphore) TryAcquire() bool {
	select {
	case s.ch <- struct{}{}:
		return true
	default:
		return false
	}
}

// Release frees a slot. Panics if the semaphore is empty — an over-release
// is always a bookkeeping bug at the caller (mismatched Acquire/Release pair),
// and silently absorbing it would mask the root cause.
func (s *Semaphore) Release() {
	select {
	case <-s.ch:
	default:
		panic("ibkr: Semaphore.Release called without matching Acquire")
	}
}

// Count returns the current number of acquired slots.
func (s *Semaphore) Count() int {
	return len(s.ch)
}

// NewRateLimiter creates a rate limiter paced inside IBKR's limits (40
// messages per second, 60 historical requests per 10 minutes, 50 concurrent
// historical requests, 100 market-data lines) and starts its dispatcher and
// metrics goroutines. Cancelling ctx or calling [RateLimiter.Stop] ends them.
func NewRateLimiter(ctx context.Context) *RateLimiter {
	ctx, cancel := context.WithCancel(ctx)

	rl := &RateLimiter{
		// Message rate: 40/sec (safe from 50/sec max)
		messageRate: NewTokenBucket(40, 40),

		// Historical: 60 requests per 10 minutes = 0.1 requests/sec
		historicalRate: NewTokenBucket(60, 0.1),

		// Concurrent limits
		historicalConcurrent: NewSemaphore(50),  // Max 50 concurrent historical
		marketDataSubs:       NewSemaphore(100), // Max 100 market data subscriptions

		// Background pacing lane
		backgroundMessage:    NewSemaphore(backgroundMessageSlots),
		backgroundHistorical: NewSemaphore(backgroundHistoricalSlots),

		// Request queue with buffer
		requestQueue: make(chan *RateLimitedRequest, 1000),

		metrics:          &RateLimiterMetrics{},
		ctx:              ctx,
		cancel:           cancel,
		circuitThreshold: 5,
		circuitCooldown:  10 * time.Second,
	}

	// Start request processor
	rl.wg.Add(1)
	go rl.processRequests()

	// Start metrics updater
	rl.wg.Add(1)
	go rl.updateMetrics()

	return rl
}

// Stop gracefully shuts down the rate limiter. The request queue is not
// closed: producers (Submit and the retry goroutine) race with shutdown and
// would panic on send to a closed channel. Instead, ctx cancellation signals
// both producers and consumers to exit, and the queue is GC'd once unreferenced.
func (rl *RateLimiter) Stop() {
	rl.cancel()
	rl.wg.Wait()
}

// Submit submits a request for rate-limited execution with the default
// retry count (3). For one-shot requests where any failure should bubble
// straight back to the caller (heartbeat path, test fixtures), use
// SubmitWithRetries(reqType, sendFunc, 0).
func (rl *RateLimiter) Submit(reqType RequestType, sendFunc func() error) error {
	return rl.SubmitWithRetries(reqType, sendFunc, 3)
}

// SubmitContext submits a request for rate-limited execution and cancels the
// queue/token wait when ctx is done. The send function should also check ctx
// if it may block after the limiter admits it.
func (rl *RateLimiter) SubmitContext(ctx context.Context, reqType RequestType, sendFunc func() error) error {
	return rl.SubmitWithRetriesContext(ctx, reqType, sendFunc, 3)
}

// submitTimeout caps how long Submit waits for a queued request to
// complete before giving up. The cap is type-aware: RequestTypeHistorical
// must accommodate the slow historicalRate bucket (60 tokens, refills at
// 0.1/sec — IBKR's 60-per-10-min pacing window). When a fan-out empties
// the bucket — common during the breadth-spx 500-name cold-start — the
// next refill arrives 10 s later, and with multiple workers competing
// the back-of-queue wait can approach the bucket's full drain time
// (~10 min). 12 min gives one minute of headroom past that worst case.
//
// The previous unconditional 30 s cap silently rejected most historical
// requests in any large fan-out: the engine at internal/breadth/spx/engine.go
// documented a ~60 min cold-start expectation that the 30 s cap made
// unachievable. General and market-data requests retain the original 30 s
// budget — those buckets refill fast enough that a longer wait would
// hide a genuine stall.
func submitTimeout(reqType RequestType) time.Duration {
	switch reqType {
	case RequestTypeHistorical:
		return 12 * time.Minute
	default:
		return 30 * time.Second
	}
}

// SubmitWithRetries submits a request with a custom retry count. Requests
// dispatch in arrival order; the only scheduling distinction is the
// context-carried pacing lane (see WithRequestPriority), which bounds how
// many token reservations PriorityBackground work may hold at once. A
// "queue jump" parameter existed before v0.16.0 but was never wired and
// was removed; the background lane is the deliberate replacement.
func (rl *RateLimiter) SubmitWithRetries(reqType RequestType, sendFunc func() error, maxRetries int) error {
	return rl.SubmitWithRetriesContext(context.Background(), reqType, sendFunc, maxRetries)
}

// SubmitWithRetriesContext is SubmitWithRetries plus caller-owned
// cancellation. This matters for interactive historical reads: the historical
// bucket can legitimately wait minutes during breadth fan-out, but a CLI/RPC
// request with a 60 s budget must leave that queue promptly when its caller is
// gone.
func (rl *RateLimiter) SubmitWithRetriesContext(ctx context.Context, reqType RequestType, sendFunc func() error, maxRetries int) error {
	return rl.SubmitWithRetriesContextFunc(ctx, reqType, func(context.Context) error {
		return sendFunc()
	}, maxRetries)
}

// SubmitWithRetriesContextFunc passes the limiter-owned request context to the
// admitted callback. In addition to caller cancellation, that context is
// canceled synchronously by the limiter's own completion timeout, so work
// already admitted but parked behind another transport cannot run late.
func (rl *RateLimiter) SubmitWithRetriesContextFunc(ctx context.Context, reqType RequestType, sendFunc func(context.Context) error, maxRetries int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := rl.checkCircuit(reqType); err != nil {
		return err
	}

	requestCtx, cancelRequest := context.WithCancel(ctx)
	defer cancelRequest()
	req := &RateLimitedRequest{
		Type:       reqType,
		Priority:   effectivePriority(ctx, reqType),
		Context:    requestCtx,
		SendFunc:   sendFunc,
		ResultChan: make(chan error, 1),
		Timestamp:  time.Now(),
		MaxRetries: maxRetries,
	}

	// Try to queue the request. Check ctx first so a shutdown in progress
	// returns immediately instead of racing the send.
	select {
	case <-rl.ctx.Done():
		return fmt.Errorf("rate limiter stopped")
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	timeout := submitTimeout(reqType)
	if rl.submitTimeoutFn != nil {
		timeout = rl.submitTimeoutFn(reqType)
	}
	select {
	case rl.requestQueue <- req:
		// Wait for result with timeout
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case err := <-req.ResultChan:
			return err
		case <-timer.C:
			// Revoke the queued dispatch synchronously before returning. This
			// closes the scheduler gap where the caller could observe a timeout
			// and the request could still acquire a token and reach SendFunc.
			cancelRequest()
			rl.incrementRejected()
			return fmt.Errorf("request timeout after %s", timeout)
		case <-ctx.Done():
			cancelRequest()
			return ctx.Err()
		case <-rl.ctx.Done():
			cancelRequest()
			return fmt.Errorf("rate limiter stopped")
		}
	case <-ctx.Done():
		return ctx.Err()
	case <-rl.ctx.Done():
		return fmt.Errorf("rate limiter stopped")
	default:
		// Queue is full
		rl.incrementRejected()
		return fmt.Errorf("request queue full (1000 pending)")
	}
}

// processRequests dispatches each queued request to its own goroutine.
// Per-request goroutines remove head-of-line blocking: a slow request
// stuck in WaitForTokens (e.g. a historical-data request waiting on the
// 0.1/sec refill of historicalRate) no longer blocks unrelated requests
// behind it in the FIFO. Before this dispatcher change, a 500-name
// breadth-spx fan-out would jam the queue so badly that contract-detail
// requests (RequestTypeGeneral, expected to clear in milliseconds) sat
// behind historical waits and failed their 5 s caller timeouts —
// surfacing as "contract details unresolved" in the daemon log.
//
// Per-request concurrency is bounded by the rate-limit primitives
// themselves: messageRate (40 tokens/sec) for every type, historicalRate
// (0.1/sec) and historicalConcurrent (50 slots) for historical, and the
// queue's own 1000-deep buffer for the dispatcher itself. All three are
// thread-safe, so spawning is the simplest correct change here.
func (rl *RateLimiter) processRequests() {
	defer rl.wg.Done()

	for {
		select {
		case <-rl.ctx.Done():
			return
		case req := <-rl.requestQueue:
			rl.wg.Add(1)
			go rl.dispatch(req)
		}
	}
}

// dispatch runs one request's rate-limited execution. Extracted from the
// processRequests loop body so per-request goroutines have a clean
// completion-and-retry boundary. Always closes the request out via
// req.ResultChan unless the request is re-queued for retry.
func (rl *RateLimiter) dispatch(req *RateLimitedRequest) {
	defer rl.wg.Done()

	err := rl.executeRequest(req)
	if err != nil && rl.shouldRetry(req, err) {
		req.Retries++
		// Re-queue with exponential backoff. Honor rl.ctx so a
		// shutdown mid-backoff doesn't leak a goroutine sleeping
		// out the remainder of the delay.
		rl.wg.Add(1)
		go func(backoff time.Duration) {
			defer rl.wg.Done()
			ctx := req.Context
			if ctx == nil {
				ctx = context.Background()
			}
			timer := time.NewTimer(backoff)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
				req.ResultChan <- ctx.Err()
				return
			case <-rl.ctx.Done():
				req.ResultChan <- fmt.Errorf("rate limiter stopped")
				return
			}
			select {
			case rl.requestQueue <- req:
				// Re-queued successfully
			case <-ctx.Done():
				req.ResultChan <- ctx.Err()
			case <-rl.ctx.Done():
				req.ResultChan <- fmt.Errorf("rate limiter stopped")
			default:
				// Queue full, give up
				req.ResultChan <- fmt.Errorf("retry failed: queue full")
			}
		}(time.Duration(req.Retries) * time.Second)
		return
	}
	// Send result back
	req.ResultChan <- err
}

// executeRequest executes a single request with appropriate rate limiting
func (rl *RateLimiter) executeRequest(req *RateLimitedRequest) error {
	rl.incrementTotal()

	ctx, cancel := rl.executionContext(req)
	defer cancel()

	// Background-lane admission: hold a pool slot before booking any
	// tokens, so a fan-out's pending reservations can never queue more
	// than the pool ahead of an interactive arrival. Held through the
	// send (the send is a socket write, not the response wait), released
	// between retry attempts.
	if req.Priority == PriorityBackground {
		pool := rl.backgroundMessage
		if req.Type == RequestTypeHistorical {
			pool = rl.backgroundHistorical
		}
		if err := pool.Acquire(ctx); err != nil {
			rl.incrementThrottled()
			return fmt.Errorf("background pacing lane: %w", err)
		}
		defer pool.Release()
	}

	// Wait for general message rate limit (all requests)
	if err := rl.messageRate.WaitForTokens(ctx, 1); err != nil {
		rl.incrementThrottled()
		return fmt.Errorf("rate limit cancelled: %w", err)
	}

	// Apply type-specific limits
	switch req.Type {
	case RequestTypeHistorical:
		// Wait for historical rate limit
		if err := rl.historicalRate.WaitForTokens(ctx, 1); err != nil {
			rl.incrementThrottled()
			return fmt.Errorf("historical rate limit: %w", err)
		}

		// Acquire concurrent slot
		if err := rl.historicalConcurrent.Acquire(ctx); err != nil {
			rl.incrementThrottled()
			return fmt.Errorf("historical concurrent limit: %w", err)
		}
		defer rl.historicalConcurrent.Release()

	}

	if err := ctx.Err(); err != nil {
		return err
	}

	// Slot admission belongs to AcquireMarketDataSlot. A successful socket
	// write is not a broker pacing acknowledgement; only inbound code 100
	// updates the pacing incident counter.
	return req.SendFunc(ctx)
}

func (rl *RateLimiter) executionContext(req *RateLimitedRequest) (context.Context, context.CancelFunc) {
	base := req.Context
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithCancel(base)
	stop := context.AfterFunc(rl.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func (rl *RateLimiter) shouldRetry(req *RateLimitedRequest, err error) bool {
	if err == nil || req.Retries >= req.MaxRetries {
		return false
	}
	if isContextDone(err) || rl.ctx.Err() != nil {
		return false
	}
	if errors.Is(err, errOutboundSessionEnded) {
		return false // the session the send was admitted to does not come back
	}
	if req.Context != nil && req.Context.Err() != nil {
		return false
	}
	return true
}

func isContextDone(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// AcquireMarketDataSlot blocks until a market-data subscription slot is free
// or ctx is done.
func (rl *RateLimiter) AcquireMarketDataSlot(ctx context.Context) error {
	return rl.marketDataSubs.Acquire(ctx)
}

// ReleaseMarketDataSlot releases a market-data subscription slot.
func (rl *RateLimiter) ReleaseMarketDataSlot() {
	rl.marketDataSubs.Release()
}

// GetMetrics returns a copy of the current rate limiter metrics.
func (rl *RateLimiter) GetMetrics() RateLimiterMetrics {
	rl.metricsMu.RLock()
	defer rl.metricsMu.RUnlock()

	metrics := *rl.metrics
	metrics.CurrentQueueDepth = len(rl.requestQueue)
	return metrics
}

// updateMetrics periodically updates rate metrics
func (rl *RateLimiter) updateMetrics() {
	defer rl.wg.Done()

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	var lastTotal uint64
	var lastHistorical uint64

	for {
		select {
		case <-rl.ctx.Done():
			return
		case <-ticker.C:
			rl.metricsMu.Lock()

			// Calculate rates
			currentTotal := rl.metrics.TotalRequests
			rl.metrics.MessageRatePerSec = float64(currentTotal - lastTotal)
			lastTotal = currentTotal

			// Historical rate (per minute)
			if time.Now().Unix()%60 == 0 {
				rl.metrics.HistoricalRatePerMin = float64(rl.metrics.TotalRequests - lastHistorical)
				lastHistorical = rl.metrics.TotalRequests
			}

			rl.metricsMu.Unlock()
		}
	}
}

// Helper methods for metrics
func (rl *RateLimiter) incrementTotal() {
	rl.metricsMu.Lock()
	rl.metrics.TotalRequests++
	rl.metricsMu.Unlock()
}

func (rl *RateLimiter) incrementThrottled() {
	rl.metricsMu.Lock()
	rl.metrics.ThrottledRequests++
	rl.metricsMu.Unlock()
}

func (rl *RateLimiter) incrementRejected() {
	rl.metricsMu.Lock()
	rl.metrics.RejectedRequests++
	rl.metricsMu.Unlock()
}

func (rl *RateLimiter) recordRateLimitError() {
	now := time.Now()
	rl.metricsMu.Lock()
	if now.Sub(rl.metrics.LastRateLimitError) >= rl.circuitCooldown {
		rl.metrics.ConsecutiveErrors = 0
	}
	rl.metrics.LastRateLimitError = now
	rl.metrics.ConsecutiveErrors++
	count := rl.metrics.ConsecutiveErrors
	rl.metricsMu.Unlock()

	rateLimiterLogger.Warnf("IBKR rate limit error detected (consecutive: %d)", count)

	if rl.circuitThreshold > 0 && count >= rl.circuitThreshold {
		rl.openCircuit(now.Add(rl.circuitCooldown))
	}
}

func (rl *RateLimiter) openCircuit(openUntil time.Time) {
	rl.circuitMu.Lock()
	if rl.circuitOpenUntil.Before(openUntil) {
		rl.circuitOpenUntil = openUntil
		rateLimiterLogger.Warnf("Circuit breaker open until %s", openUntil.Format(time.RFC3339))
	}
	rl.circuitMu.Unlock()
}

// recordHistoricalPacingError counts one historical pacing violation (error
// 162). The broker is pacing its historical farm, not the socket, so a burst
// pauses historical requests only: orders, previews, account reads and
// subscriptions are never refused on its account.
func (rl *RateLimiter) recordHistoricalPacingError() {
	now := time.Now()
	rl.circuitMu.Lock()
	if now.Sub(rl.lastHistoricalPacingError) >= rl.circuitCooldown {
		rl.historicalPacingErrors = 0
	}
	rl.lastHistoricalPacingError = now
	rl.historicalPacingErrors++
	count := rl.historicalPacingErrors
	opened := false
	openUntil := now.Add(rl.circuitCooldown)
	if rl.circuitThreshold > 0 && count >= rl.circuitThreshold && rl.historicalOpenUntil.Before(openUntil) {
		rl.historicalOpenUntil = openUntil
		opened = true
	}
	rl.circuitMu.Unlock()

	rateLimiterLogger.Warnf("IBKR historical pacing violation detected (consecutive: %d)", count)
	if opened {
		rateLimiterLogger.Warnf("Historical pacing pause until %s; other requests are not affected", openUntil.Format(time.RFC3339))
	}
}

func (rl *RateLimiter) checkCircuit(reqType RequestType) error {
	rl.circuitMu.Lock()
	defer rl.circuitMu.Unlock()

	now := time.Now()
	if !rl.circuitOpenUntil.IsZero() {
		if now.After(rl.circuitOpenUntil) {
			rl.circuitOpenUntil = time.Time{}
		} else if reqType != RequestTypeHeartbeat && reqType != RequestTypeMarketDataCancel {
			return fmt.Errorf("rate limiter circuit breaker open until %s", rl.circuitOpenUntil.Format(time.RFC3339))
		}
	}

	if reqType != RequestTypeHistorical || rl.historicalOpenUntil.IsZero() {
		return nil
	}
	if now.After(rl.historicalOpenUntil) {
		rl.historicalOpenUntil = time.Time{}
		return nil
	}
	return fmt.Errorf("historical pacing pause until %s", rl.historicalOpenUntil.Format(time.RFC3339))
}
