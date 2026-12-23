package chatd

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/quartz"
)

// forkCLIJournalWriteTimeout bounds the write of an outcome, which runs even
// after the call was canceled.
const forkCLIJournalWriteTimeout = 30 * time.Second

// forkCLIJournalScope binds the script calls of one bash call to the nested
// call journal. A retry of a request ID replays the recorded outcome and
// never runs the tool or its hooks again. A replay of a call that a worker
// claimed settles that outcome in a slot of the coordinator that serves the
// retry, so later calls halt and see prior results as on the worker that ran
// it. Authorization runs before the journal is read, so a stored outcome is
// disclosed only to a call that the current policy allows.
type forkCLIJournalScope struct {
	Store database.Store
	// Lease is how long a claim holds a call. Zero is
	// forkclijournal.DefaultLease.
	Lease time.Duration
	// Key names the bash call. Its RequestID is set per call.
	Key       forkclitool.JournalKey
	ActorID   uuid.UUID
	AgentID   uuid.UUID
	ProcessID string
	// Owner names this worker as the holder of a call's lease.
	Owner uuid.UUID
	// RenewEvery is how often a claimed call renews its lease. Zero renews
	// three times per lease.
	RenewEvery time.Duration
	Clock      quartz.Clock
	Logger     slog.Logger
	// ClaimTx, when set, runs the claim of a call in a transaction it opens
	// and checks, such as one that fences the chat's generation, so the
	// claim commits only while the check holds. An error that is not the
	// claim's own refuses the call without running it: canceled when the
	// check failed because the task lost the chat or its context ended,
	// internal when the claim rolled back for another reason, and uncertain
	// when it may have committed. Nil claims in a transaction of its own.
	ClaimTx func(ctx context.Context, claim func(forkdb.Store) error) error

	// replaySafe marks a lost call of the bound tool as one that may run
	// again under the same tool call ID. Only a server control or literal
	// call sets it. A script call keeps it false, so a lost script call
	// ends uncertain.
	replaySafe bool
	journal    *forkclijournal.Journal
}

// bind returns a copy of the scope with its journal, or an error when the
// scope cannot journal calls. A journaled coordinator never runs a call
// without its journal.
func (j *forkCLIJournalScope) bind() (*forkCLIJournalScope, error) {
	switch {
	case j == nil:
		return nil, xerrors.New("journaled script tool calls need a journal scope")
	case j.Store == nil:
		return nil, xerrors.New("journaled script tool calls need a store")
	case j.Owner == uuid.Nil:
		return nil, xerrors.New("journaled script tool calls need a lease owner")
	}
	bound := *j
	if bound.Clock == nil {
		bound.Clock = quartz.NewReal()
	}
	if bound.Lease <= 0 {
		bound.Lease = forkclijournal.DefaultLease
	}
	if bound.RenewEvery <= 0 {
		bound.RenewEvery = bound.Lease / 3
	}
	bound.journal = forkclijournal.New(bound.Store, bound.Clock, bound.Lease)
	return &bound, nil
}

func (j *forkCLIJournalScope) start(inv forkCLIInvocation) forkclijournal.Start {
	key := j.Key
	key.RequestID = inv.RequestID
	return forkclijournal.Start{
		Key:        key,
		ActorID:    j.ActorID,
		AgentID:    j.AgentID,
		ProcessID:  j.ProcessID,
		ToolID:     inv.ToolID,
		Input:      inv.Input,
		ReplaySafe: j.replaySafe,
		NoAttach:   inv.NoAttach,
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
// refusal, never the outcome the journal holds for the request ID. A failed
// write is only logged, so it may leave no denial for a retry to replay.
func (j *forkCLIJournalScope) deny(ctx context.Context, inv forkCLIInvocation, refusal *forkclitool.Error) {
	if _, err := j.journal.Deny(ctx, j.start(inv), refusal); err != nil {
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
// dispatched is set when the result belongs to a call that a worker once
// claimed, so the call took a place among the script's calls. An error or
// refusal of the journal, a call canceled before its claim and a replayed
// policy refusal took none.
func (j *forkCLIJournalScope) begin(ctx context.Context, inv forkCLIInvocation) (claim *forkCLIJournalClaim, final *forkclitool.CallResult, dispatched bool) {
	start := j.start(inv)
	claimed, outcome, err := j.claim(ctx, start)
	if err != nil {
		var result forkclitool.CallResult
		switch {
		case outcome == forkCLIClaimUnknown:
			result = forkCLIUncertainResult(inv, "the claim of the call may have been recorded")
		case ctx.Err() != nil, outcome == forkCLIClaimRolledBack && forkCLIClaimStopped(err):
			result = forkCLIJournalResult(inv, forkclitool.CallCanceled, forkclitool.NewError(forkclitool.ErrorCanceled, "the call was canceled before it started"))
		case outcome == forkCLIClaimRolledBack:
			result = forkCLIJournalResult(inv, forkclitool.CallError, forkclitool.NewError(forkclitool.ErrorInternal, "the call did not run; it can be tried again"))
		default:
			cerr := forkclijournal.CallError(err)
			status := forkclitool.CallError
			if cerr.Code == forkclitool.ErrorUncertain {
				status = forkclitool.CallUncertain
			}
			result = forkCLIJournalResult(inv, status, cerr)
		}
		return nil, &result, false
	}
	claim = &forkCLIJournalClaim{scope: j, inv: inv, key: start.Key, fence: claimed.Fence, parent: ctx}
	switch claimed.Decision {
	case forkclijournal.Replay:
		return nil, &claimed.Result, !forkCLIPolicyRefusal(claimed.Result)
	case forkclijournal.Reconcile:
		// A lost call that is not replay safe and created something ends
		// uncertain and does not run again: nothing here can tell what
		// else it did. A replay safe call runs again instead, and its tool
		// returns what the first run created.
		result := claim.record(forkCLIUncertainResult(inv, "the call was lost after it started work"), nil)
		return nil, &result, true
	}

	claim.ctx, claim.cancel = context.WithCancel(claim.withAssociate(ctx))
	var renewCtx context.Context
	renewCtx, claim.stopRenew = context.WithCancel(claim.ctx)
	// A call whose lease cannot be renewed may be taken over, so it stops.
	claim.renewer = j.Clock.TickerFunc(renewCtx, j.RenewEvery, func() error {
		err := j.journal.Renew(renewCtx, claim.key, claim.fence)
		if err != nil && renewCtx.Err() == nil {
			j.Logger.Warn(renewCtx, "script tool call lost its lease", slog.F("request_id", inv.RequestID), slog.Error(err))
			claim.cancel()
		}
		return err
	}, "forkCLIJournal", "renew")
	return claim, nil, false
}

// forkCLIClaimOutcome says what a failed claim left in the journal.
type forkCLIClaimOutcome int

const (
	// forkCLIClaimOwn is an error of the journal's claim itself.
	forkCLIClaimOwn forkCLIClaimOutcome = iota
	// forkCLIClaimRolledBack is a ClaimTx error that left no claim.
	forkCLIClaimRolledBack
	// forkCLIClaimUnknown is a ClaimTx error after a claim that wrote, when
	// the journal shows that write or cannot be read.
	forkCLIClaimUnknown
)

// forkCLIClaimProbeTimeout bounds the read that tells whether a claim
// committed, which runs even after the call was canceled.
const forkCLIClaimProbeTimeout = 10 * time.Second

// forkCLIClaimStopped reports whether ClaimTx refused a claim because the
// task no longer owns the chat, its generation moved, or the chat is gone.
func forkCLIClaimStopped(err error) bool {
	return errors.Is(normalizeTaskTransitionError(err, "claim script tool call"), errTaskExpectedExit)
}

// claim runs the journal's claim of start, in ClaimTx when it is set. The
// outcome of an error says whether the claim may have committed.
func (j *forkCLIJournalScope) claim(ctx context.Context, start forkclijournal.Start) (forkclijournal.Claim, forkCLIClaimOutcome, error) {
	if j.ClaimTx == nil {
		claimed, err := j.journal.Begin(ctx, start)
		return claimed, forkCLIClaimOwn, err
	}
	var (
		claimed  forkclijournal.Claim
		claimErr error
		ran      bool
	)
	err := j.ClaimTx(ctx, func(tx forkdb.Store) error {
		ran = true
		claimed, claimErr = j.journal.BeginTx(ctx, tx, start)
		return claimErr
	})
	switch {
	case err == nil:
		return claimed, forkCLIClaimOwn, nil
	case claimErr != nil:
		return forkclijournal.Claim{}, forkCLIClaimOwn, claimErr
	}
	j.Logger.Debug(ctx, "claim of script tool call refused", slog.F("request_id", start.Key.RequestID), slog.Error(err))
	// A replay writes nothing this call depends on, and a later retry reads
	// the journal again.
	if !ran || claimed.Decision == forkclijournal.Replay {
		return forkclijournal.Claim{}, forkCLIClaimRolledBack, err
	}
	return forkclijournal.Claim{}, j.probeClaim(ctx, start, claimed), err
}

// probeClaim tells whether a claim that wrote committed although ClaimTx
// failed after it, as when the check after the claim or the commit failed.
// The claim committed when the call holds its fence under this owner.
func (j *forkCLIJournalScope) probeClaim(ctx context.Context, start forkclijournal.Start, claimed forkclijournal.Claim) forkCLIClaimOutcome {
	fdb, err := forkdb.From(j.Store)
	if err != nil {
		return forkCLIClaimUnknown
	}
	probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), forkCLIClaimProbeTimeout)
	defer cancel()
	row, err := fdb.GetChatNestedCall(probeCtx, forkdb.GetChatNestedCallParams{RequestID: start.Key.RequestID, ChatID: start.Key.ChatID})
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return forkCLIClaimRolledBack
	case err != nil:
		j.Logger.Warn(ctx, "read claim of script tool call", slog.F("request_id", start.Key.RequestID), slog.Error(err))
		return forkCLIClaimUnknown
	case row.Fence == claimed.Fence && row.LeaseOwner.Valid && row.LeaseOwner.UUID == start.Owner:
		return forkCLIClaimUnknown
	default:
		return forkCLIClaimRolledBack
	}
}

// forkCLIPolicyRefusal reports whether a recorded outcome is a refusal that
// deny wrote before any worker claimed the call. A pre tool use hook denial
// comes after the claim and carries ErrorDenied. The code survives the
// payload purge.
func forkCLIPolicyRefusal(result forkclitool.CallResult) bool {
	return result.Status == forkclitool.CallDenied && (result.Error == nil || result.Error.Code != forkclitool.ErrorDenied)
}

// finish stops renewing and records the outcome, with the user-only result
// of the tool for the journal row. An outcome the journal does not take is
// returned as uncertain to this caller. A retry may read something else:
// the result already recorded, or busy while a write that failed before
// commit leaves the lease live.
func (c *forkCLIJournalClaim) finish(result forkclitool.CallResult, userResult json.RawMessage) forkclitool.CallResult {
	c.stopRenew()
	// A renewal that failed was logged and canceled the call. The outcome
	// is recorded either way, and the journal refuses it if the lease moved.
	if err := c.renewer.Wait(); err != nil && !errors.Is(err, context.Canceled) {
		c.scope.Logger.Debug(c.parent, "script tool call renewal ended", slog.F("request_id", c.inv.RequestID), slog.Error(err))
	}
	c.cancel()
	return c.record(result, userResult)
}

const (
	// forkCLIMaxTouchedPaths and forkCLIMaxTouchedPathBytes bound the
	// touched paths of one call, as the CHECK of chat_nested_calls does.
	forkCLIMaxTouchedPaths     = 64
	forkCLIMaxTouchedPathBytes = 4096
)

// recordAdmission writes what the claimed call runs with after its pre tool
// use hooks, before it runs: the exact input when a hook rewrote it, and the
// file paths it touches. The caller does not run the call when it fails.
// Paths over the bounds are dropped and the cut is logged, without the
// paths.
func (c *forkCLIJournalClaim) recordAdmission(ctx context.Context, rewrittenBy string, input json.RawMessage, rewritten bool, paths []string) error {
	kept := make([]string, 0, min(len(paths), forkCLIMaxTouchedPaths))
	dropped := 0
	for _, p := range paths {
		if p == "" || len(p) > forkCLIMaxTouchedPathBytes || len(kept) == forkCLIMaxTouchedPaths {
			dropped++
			continue
		}
		kept = append(kept, p)
	}
	merged, err := c.scope.journal.RecordAdmission(ctx, c.key, c.fence, forkclijournal.Admission{
		Rewritten: rewritten, RewrittenBy: rewrittenBy, Input: input, TouchedPaths: kept,
	})
	if err != nil {
		return err
	}
	if merged > forkCLIMaxTouchedPaths {
		dropped += merged - forkCLIMaxTouchedPaths
	}
	if dropped > 0 {
		c.scope.Logger.Warn(ctx, "script tool call touched paths were cut",
			slog.F("request_id", c.inv.RequestID), slog.F("dropped", dropped), slog.F("kept", min(merged, forkCLIMaxTouchedPaths)))
	}
	return nil
}

func (c *forkCLIJournalClaim) record(result forkclitool.CallResult, userResult json.RawMessage) forkclitool.CallResult {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.parent), forkCLIJournalWriteTimeout)
	defer cancel()
	if err := c.scope.journal.FinishWithUserResult(ctx, c.key, c.fence, result, userResult); err != nil {
		c.scope.Logger.Warn(ctx, "record script tool call outcome", slog.F("request_id", c.inv.RequestID), slog.Error(err))
		return forkCLIUncertainResult(c.inv, "the outcome of the call could not be recorded")
	}
	return result
}
