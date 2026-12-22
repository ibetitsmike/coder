package chatloop

import (
	"context"
	"time"
)

type forkBilledIntervalKey struct{}

// forkBillingContext gives a running call access to its own billed
// interval, so a tool that wraps other work can shrink or drop it.
func forkBillingContext(ctx context.Context, interval *BilledInterval) context.Context {
	return context.WithValue(ctx, forkBilledIntervalKey{}, interval)
}

// ForkUnbillCall drops the running call from the step's billing. Use it
// when the call replays a result that an earlier attempt already billed.
// Call it from the goroutine that runs the tool.
func ForkUnbillCall(ctx context.Context) {
	if interval, ok := ctx.Value(forkBilledIntervalKey{}).(*BilledInterval); ok {
		interval.Start = time.Time{}
	}
}

// ForkBillCallFrom moves the running call's billed start to startedAt,
// so time spent waiting before the real work is not billed. An earlier
// startedAt, or a call that is not billed, is left alone. Call it from
// the goroutine that runs the tool.
func ForkBillCallFrom(ctx context.Context, startedAt time.Time) {
	interval, ok := ctx.Value(forkBilledIntervalKey{}).(*BilledInterval)
	if !ok || interval.Start.IsZero() || !startedAt.After(interval.Start) {
		return
	}
	interval.Start = startedAt
}
