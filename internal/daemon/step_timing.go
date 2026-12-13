package daemon

import (
	"context"
	"maps"
	"sync"
	"time"
)

// Step names a preparation's decision line may carry (decisionEvent.Steps).
// They are fixed words: a step never names a contract, an account or a
// reference. The refresh_* steps are parts of resolve, and resolve is the
// whole proposal revalidation; the others do not overlap.
const (
	stepResolve          = "resolve"
	stepRefreshAccount   = "refresh_account"
	stepRefreshPositions = "refresh_positions"
	stepRefreshRegime    = "refresh_regime"
	stepRefreshEvents    = "refresh_events"
	stepRefreshGenerate  = "refresh_generate"
	stepRefreshSweep     = "refresh_sweep"
	stepRefreshLeveling  = "refresh_leveling"
	stepRefreshInstall   = "refresh_install"

	// Parts of refresh_generate; what they leave is the untimed buckets.
	stepGenerateRisk         = "generate_risk"
	stepGenerateBudget       = "generate_budget"
	stepGenerateMandate      = "generate_mandate"
	stepGenerateCore         = "generate_core" // the core's row and every other strategy's
	stepGenerateStockTrails  = "generate_stock_trails"
	stepGenerateOptionBook   = "generate_option_book"
	stepGenerateOptionQuotes = "generate_option_quotes"

	stepContract       = "contract"
	stepPosition       = "position"
	stepQuote          = "quote"
	stepNotional       = "notional"
	stepExitInventory  = "exit_inventory"
	stepLimits         = "limits"
	stepCover          = "cover"
	stepDeltaEvidence  = "delta_evidence"
	stepMandatePremium = "mandate_premium"
	stepWhatIf         = "what_if"
	stepPermission     = "permission"
	stepAdd            = "add"
	stepAttachedStop   = "attached_stop"
	stepPostChecks     = "post_checks"
	stepRetain         = "retain"
	stepStore          = "store"
)

// stepTimes collects how long the named steps of one preparation took. It is
// diagnostic evidence for the decision log and never feeds a decision.
type stepTimes struct {
	mu sync.Mutex
	ms map[string]int64
}

type stepTimesKey struct{}

// withStepTimes returns a context whose timed steps are collected. A context
// that already collects keeps its collector, so a nested call adds to the
// caller's record.
func withStepTimes(ctx context.Context) (context.Context, *stepTimes) {
	if t, ok := ctx.Value(stepTimesKey{}).(*stepTimes); ok {
		return ctx, t
	}
	t := &stepTimes{ms: map[string]int64{}}
	return context.WithValue(ctx, stepTimesKey{}, t), t
}

// timeStep starts timing one step; the returned func ends it. A step that
// runs more than once adds up. Without a collector on ctx (a submission, the
// background refresh) it records nothing.
func timeStep(ctx context.Context, name string) func() {
	t, ok := ctx.Value(stepTimesKey{}).(*stepTimes)
	if !ok {
		return func() {}
	}
	started := time.Now()
	return func() {
		ms := max(time.Since(started).Milliseconds(), 0)
		t.mu.Lock()
		t.ms[name] += ms
		t.mu.Unlock()
	}
}

// snapshot is the steps recorded so far, nil when none ran.
func (t *stepTimes) snapshot() map[string]int64 {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.ms) == 0 {
		return nil
	}
	return maps.Clone(t.ms)
}
