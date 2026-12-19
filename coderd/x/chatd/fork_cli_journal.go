package chatd

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/quartz"
)

// forkCLIJournalWriteTimeout bounds the write of an outcome, which runs even
// after the call was canceled.
const forkCLIJournalWriteTimeout = 30 * time.Second

// forkCLIJournalScope binds the script calls of one bash call to the nested
// call journal. A retry of a request ID replays the recorded outcome and
// never runs the tool or its hooks again. Authorization runs before the
// journal is read, so a stored outcome is disclosed only to a call that the
// current policy allows.
type forkCLIJournalScope struct {
	Journal *forkclijournal.Journal
	// Key names the bash call. Its RequestID is set per call.
	Key       forkclitool.JournalKey
	ActorID   uuid.UUID
	AgentID   uuid.UUID
	ProcessID string
	// Owner names this worker as the holder of a call's lease.
	Owner uuid.UUID
	// RenewEvery is how often a claimed call renews its lease. Zero renews
	// three times per forkclijournal.DefaultLease.
	RenewEvery time.Duration
	Clock      quartz.Clock
	Logger     slog.Logger
}

func (j *forkCLIJournalScope) start(inv forkCLIInvocation) forkclijournal.Start {
	key := j.Key
	key.RequestID = inv.RequestID
	return forkclijournal.Start{
		Key:       key,
		ActorID:   j.ActorID,
		AgentID:   j.AgentID,
		ProcessID: j.ProcessID,
		ToolID:    inv.ToolID,
		Input:     inv.Input,
		// No tool declares yet that a second run is safe, so a lost call
		// ends uncertain instead of running again.
		ReplaySafe: false,
		Owner:      j.Owner,
	}
}

func forkCLIJournalResult(inv forkCLIInvocation, status forkclitool.CallStatus, cerr *forkclitool.Error) forkclitool.CallResult {
	return forkclitool.CallResult{
		Version:   forkclitool.Version,
		RequestID: inv.RequestID,
		ToolID:    inv.ToolID,
		Status:    status,
		Error:     cerr,
	}
}

func forkCLIUncertainResult(inv forkCLIInvocation, message string) forkclitool.CallResult {
	return forkCLIJournalResult(inv, forkclitool.CallUncertain, forkclitool.NewError(forkclitool.ErrorUncertain, message))
}

// deny records a call that policy refused. The caller returns its own fresh
// refusal, never the outcome the journal holds for the request ID.
func (j *forkCLIJournalScope) deny(ctx context.Context, inv forkCLIInvocation, refusal *forkclitool.Error) {
	if j == nil {
		return
	}
	if _, err := j.Journal.Deny(ctx, j.start(inv), refusal); err != nil {
		j.Logger.Debug(ctx, "record refused script tool call", slog.F("request_id", inv.RequestID), slog.Error(err))
	}
}

// forkCLIJournalClaim is a call this worker owns until it finishes.
type forkCLIJournalClaim struct {
	scope  *forkCLIJournalScope
	inv    forkCLIInvocation
	key    forkclitool.JournalKey
	fence  int64
	parent context.Context
	// ctx runs the call. It is canceled when the lease is lost.
	ctx       context.Context
	cancel    context.CancelFunc
	stopRenew context.CancelFunc
	renewer   quartz.Waiter
}

// begin claims a call before its hooks run. A non-nil result ends the call
// without running it: a replay, a refusal of the journal, or a lost call.
func (j *forkCLIJournalScope) begin(ctx context.Context, inv forkCLIInvocation) (*forkCLIJournalClaim, *forkclitool.CallResult) {
	start := j.start(inv)
	claimed, err := j.Journal.Begin(ctx, start)
	if err != nil {
		if ctx.Err() != nil {
			result := forkCLIJournalResult(inv, forkclitool.CallCanceled, forkclitool.NewError(forkclitool.ErrorCanceled, "the call was canceled before it started"))
			return nil, &result
		}
		cerr := forkclijournal.CallError(err)
		status := forkclitool.CallError
		if cerr.Code == forkclitool.ErrorUncertain {
			status = forkclitool.CallUncertain
		}
		result := forkCLIJournalResult(inv, status, cerr)
		return nil, &result
	}
	claim := &forkCLIJournalClaim{scope: j, inv: inv, key: start.Key, fence: claimed.Fence, parent: ctx}
	switch claimed.Decision {
	case forkclijournal.Replay:
		return nil, &claimed.Result
	case forkclijournal.Reconcile:
		// Nothing here can tell what the lost call created, so it ends
		// uncertain and does not run again.
		result := claim.record(forkCLIUncertainResult(inv, "the call was lost after it started work"))
		return nil, &result
	}

	clock := j.Clock
	if clock == nil {
		clock = quartz.NewReal()
	}
	every := j.RenewEvery
	if every <= 0 {
		every = forkclijournal.DefaultLease / 3
	}
	claim.ctx, claim.cancel = context.WithCancel(ctx)
	var renewCtx context.Context
	renewCtx, claim.stopRenew = context.WithCancel(claim.ctx)
	// A call whose lease cannot be renewed may be taken over, so it stops.
	claim.renewer = clock.TickerFunc(renewCtx, every, func() error {
		err := j.Journal.Renew(renewCtx, claim.key, claim.fence)
		if err != nil && renewCtx.Err() == nil {
			j.Logger.Warn(renewCtx, "script tool call lost its lease", slog.F("request_id", inv.RequestID), slog.Error(err))
			claim.cancel()
		}
		return err
	}, "forkCLIJournal", "renew")
	return claim, nil
}

// finish stops renewing and records the outcome. An outcome the journal
// does not take is returned as uncertain, as a retry would read it.
func (c *forkCLIJournalClaim) finish(result forkclitool.CallResult) forkclitool.CallResult {
	c.stopRenew()
	// A renewal that failed was logged and canceled the call. The outcome
	// is recorded either way, and the journal refuses it if the lease moved.
	if err := c.renewer.Wait(); err != nil && !errors.Is(err, context.Canceled) {
		c.scope.Logger.Debug(c.parent, "script tool call renewal ended", slog.F("request_id", c.inv.RequestID), slog.Error(err))
	}
	c.cancel()
	return c.record(result)
}

func (c *forkCLIJournalClaim) record(result forkclitool.CallResult) forkclitool.CallResult {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.parent), forkCLIJournalWriteTimeout)
	defer cancel()
	if err := c.scope.Journal.Finish(ctx, c.key, c.fence, result); err != nil {
		c.scope.Logger.Warn(ctx, "record script tool call outcome", slog.F("request_id", c.inv.RequestID), slog.Error(err))
		return forkCLIUncertainResult(c.inv, "the outcome of the call could not be recorded")
	}
	return result
}
