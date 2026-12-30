package chatd

import (
	"context"
	"errors"

	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
)

// errForkTaskReleased is the cause of a chat task that ends because its
// worker leaves the chat: a server stop, a lost runner lease or another
// owner. Another task reruns the work, on this worker or another. It wraps
// context.Canceled, so every reader that checks for a cancel still sees one.
var errForkTaskReleased = xerrors.Errorf("the worker released the chat task: %w", context.Canceled)

// forkTaskAttemptKey holds the context of the running task attempt, whose
// cause tells why the attempt ended.
type forkTaskAttemptKey struct{}

// forkTaskContext returns the context of a chat task under the runner's
// context parent. The end of parent ends the task with errForkTaskReleased.
// The returned cancel ends it with its cause, where nil is
// context.Canceled, as for a new chat state such as an interrupt.
func forkTaskContext(parent context.Context) (context.Context, context.CancelCauseFunc) {
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(parent))
	stop := context.AfterFunc(parent, func() { cancel(errForkTaskReleased) })
	return ctx, func(cause error) {
		stop()
		cancel(cause)
	}
}

// forkTaskAttemptContext marks ctx as the context of one task attempt, so
// a call under it can read why the attempt ended. The cause of a context
// below it may differ, since any of them can be canceled on its own.
func forkTaskAttemptContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, forkTaskAttemptKey{}, ctx)
}

// forkTaskRerun reports whether the task attempt that ctx runs under ended
// so that the same work runs again: its worker released the task, or the
// attempt timed out and the task retries it. An interrupt, a new chat state
// and every cancel below the attempt report false.
func forkTaskRerun(ctx context.Context) bool {
	attempt, ok := ctx.Value(forkTaskAttemptKey{}).(context.Context)
	if !ok {
		return false
	}
	cause := context.Cause(attempt)
	return errors.Is(cause, errForkTaskReleased) || errors.Is(cause, errTaskTimeout)
}

// releasable reports whether the claimed call, which stopped before it
// returned, is left open for a rerun instead of ending. Only a replay safe
// call is, so a rerun takes it over and runs it again, and only when its
// task ended for a rerun. A call that is not replay safe ends canceled or
// uncertain, since a takeover would end it uncertain anyway.
func (c *forkCLIJournalClaim) releasable() bool {
	return c.scope.replaySafe && forkTaskRerun(c.parent)
}

// release stops renewing and gives up the lease of the call without an
// outcome, so the next claim takes it over at once. A release that fails
// is logged, and the call waits for its lease to expire.
func (c *forkCLIJournalClaim) release() {
	c.stopRenew()
	if err := c.renewer.Wait(); err != nil && !errors.Is(err, context.Canceled) {
		c.scope.Logger.Debug(c.parent, "script tool call renewal ended", slog.F("request_id", c.inv.RequestID), slog.Error(err))
	}
	c.cancel()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.parent), forkCLIJournalWriteTimeout)
	defer cancel()
	if err := c.scope.journal.Release(ctx, c.key, c.fence); err != nil {
		c.scope.Logger.Warn(ctx, "release script tool call", slog.F("request_id", c.inv.RequestID), slog.Error(err))
	}
}
