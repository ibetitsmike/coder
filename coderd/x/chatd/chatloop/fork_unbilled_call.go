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

// ForkBillCallSpan narrows the running call's billed interval to span, so
// time spent before and after the real work is not billed. A span start
// before the billed start is ignored, and the call ends its interval at
// span.End instead of when it returns. A call that is not billed is left
// alone. Call it from the goroutine that runs the tool.
func ForkBillCallSpan(ctx context.Context, span BilledInterval) {
	interval, ok := ctx.Value(forkBilledIntervalKey{}).(*BilledInterval)
	if !ok || interval.Start.IsZero() {
		return
	}
	if span.Start.After(interval.Start) {
		interval.Start = span.Start
	}
	interval.End = span.End
}

// forkCompletedAt is when a call that returned at now ends its billed
// interval: the end that ForkBillCallSpan set, or now.
func forkCompletedAt(interval BilledInterval, now time.Time) time.Time {
	if interval.End.IsZero() || interval.End.After(now) {
		return now
	}
	return interval.End
}
