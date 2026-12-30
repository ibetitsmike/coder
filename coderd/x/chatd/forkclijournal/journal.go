// Package forkclijournal records the nested tool calls that `coder tool
// call` makes from inside one bash call (fork issue #720). The journal sits
// beside the transcript: it never adds a chat message or changes
// history_version. A call is keyed by the request ID that the CLI assigns
// before the first dispatch, so a retry replays the recorded outcome instead
// of running the tool again.
//
// Before the tool runs, RecordAdmission writes under the call's fence what
// the call runs with after its pre tool use hooks: the exact rewritten input
// and the file paths it touches (fork issue #721). A call that no hook
// rewrote and that touches no file gets no such write.
//
// A call whose worker was lost before it finished is a lost call. A lost
// call that is replay safe runs again under the same tool call ID when the
// CLI retries it, even when it recorded what it created: a read only tool,
// an idempotent tool, or a tool that dedupes by the tool call ID, such as
// write_file, edit_files and run_workflow, and spawn_agent, message_agent
// and Task while their replay wrappers are on. The tool then
// returns what the first run created. The retry must declare the call
// replay safe too, so a call whose replay wrapper went off since never runs
// again. Its pre tool use hooks run again on
// the rerun, as they do in other retry cases, and the first effect wins by
// the tool call ID. Scripts are never replay safe. A lost call that is not
// replay safe reconciles what it recorded, or ends uncertain. A built-in
// tool that repeats its effect when it runs again ends uncertain with a
// hint to check the effect first. The sweep spares a replay safe call for
// DefaultRerunGrace after its lease expired while its chat still runs the
// same turn, so a retry after a server restart still finds it. A worker
// that stops a replay safe call because it leaves the chat, such as at a
// graceful shutdown, releases the lease, so the rerun takes the call over
// at once. Every call that the sweep ends, ends uncertain.
//
// The package has no callers in production until #729 switches the path on.
package forkclijournal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/quartz"
)

const (
	// DefaultLease is how long a worker owns an open call without renewing.
	DefaultLease = time.Minute
	// DefaultRerunGrace is how long after its lease expired the sweep spares
	// a replay safe call that a rerun may still claim, such as after a
	// server restart.
	DefaultRerunGrace = 15 * time.Minute
)

var (
	// ErrNotFound means the message is not a live assistant message of an
	// active chat of the organization, so no call can bind to it.
	ErrNotFound = xerrors.New("nested call target not found")
	// ErrBindingMismatch means the request ID is bound to another call.
	ErrBindingMismatch = xerrors.New("request ID is bound to another call")
	// ErrBusy means another worker holds a live lease on the call.
	ErrBusy = xerrors.New("nested call is running")
	// ErrFenced means the call was taken over or finished since the writer
	// claimed it.
	ErrFenced = xerrors.New("nested call fence is stale")
	// ErrConflict means a second, different outcome for a finished call.
	ErrConflict = xerrors.New("nested call already has another outcome")
)

// CallError maps a journal error to the contract error the CLI gets.
func CallError(err error) *forkclitool.Error {
	switch {
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrBindingMismatch):
		return forkclitool.NewError(forkclitool.ErrorInvalidInput, err.Error())
	case errors.Is(err, ErrBusy):
		return forkclitool.NewError(forkclitool.ErrorBusy, err.Error())
	case errors.Is(err, ErrFenced), errors.Is(err, ErrConflict):
		return forkclitool.NewError(forkclitool.ErrorUncertain, err.Error())
	default:
		return forkclitool.NewError(forkclitool.ErrorInternal, "nested call journal failed")
	}
}

// Start is one call request with its server-set source identity.
type Start struct {
	Key       forkclitool.JournalKey
	ActorID   uuid.UUID
	AgentID   uuid.UUID
	ProcessID string
	ToolID    string
	// Input is the raw input the CLI sent. Only its digest binds the call;
	// the journal stores a redacted and bounded copy.
	Input json.RawMessage
	// ReplaySafe is the tool's declaration that running it twice is safe.
	ReplaySafe bool
	// NoAttach is the call's --no-attach. It binds the call with its input,
	// so a retry that changes it is another call.
	NoAttach bool
	// Owner names the worker that dispatches the call.
	Owner uuid.UUID
}

// Decision tells the caller what to do with a claimed call.
type Decision int

const (
	// Dispatch runs the tool under Claim.Fence.
	Dispatch Decision = iota
	// Replay returns Claim.Result, the recorded outcome, without running
	// the tool.
	Replay
	// Reconcile resolves a lost call that is not replay safe from
	// Claim.Associations under Claim.Fence and then finishes it. The tool
	// must not run again.
	Reconcile
)

type Claim struct {
	Decision     Decision
	Fence        int64
	Associations []forkclitool.Association
	Result       forkclitool.CallResult
}

// Journal writes and reads the nested call journal.
type Journal struct {
	db    database.Store
	clock quartz.Clock
	lease time.Duration
}

func New(db database.Store, clock quartz.Clock, lease time.Duration) *Journal {
	if lease <= 0 {
		lease = DefaultLease
	}
	return &Journal{db: db, clock: clock, lease: lease}
}

// InputDigest is sha256 of the request ID and the raw input.
func InputDigest(requestID uuid.UUID, input json.RawMessage) []byte {
	return CallDigest(requestID, input, false)
}

// CallDigest is the digest that binds a request ID to its call: the
// InputDigest, with a no_attach mark when the call asked for it. A call
// without --no-attach has the digest it had before the flag counted.
func CallDigest(requestID uuid.UUID, input json.RawMessage, noAttach bool) []byte { //nolint:revive // noAttach is the call's --no-attach, which the digest binds.
	h := sha256.New()
	_, _ = h.Write(requestID[:])
	_, _ = h.Write(input)
	if noAttach {
		// Valid JSON holds no NUL byte, so no input ends like this.
		_, _ = h.Write([]byte("\x00no_attach"))
	}
	return h.Sum(nil)
}

// Begin records a call before its dispatch, or answers a retry of the same
// request ID from the journal.
func (j *Journal) Begin(ctx context.Context, s Start) (Claim, error) {
	var claim Claim
	err := forkdb.InTx(j.db, func(_ database.Store, tx forkdb.Store) error {
		var err error
		claim, err = j.BeginTx(ctx, tx, s)
		return err
	}, nil)
	return claim, err
}

// BeginTx is Begin on tx, the store of a transaction the caller holds, so
// the claim commits with whatever else the transaction checks or writes and
// rolls back with it.
func (j *Journal) BeginTx(ctx context.Context, tx forkdb.Store, s Start) (Claim, error) {
	if s.Key.RequestID == uuid.Nil || s.ToolID == "" || s.Key.ProviderCallID == "" {
		return Claim{}, ErrNotFound
	}
	now := j.clock.Now()
	row, err := tx.InsertChatNestedCall(ctx, j.insertParams(s, now, string(forkclitool.EventStarted)))
	if err == nil {
		return Claim{Decision: Dispatch, Fence: row.Fence}, appendEvent(ctx, tx, row, forkclitool.EventStarted, 0, nil, nil, now)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Claim{}, xerrors.Errorf("insert nested call: %w", err)
	}
	row, err = j.lockBound(ctx, tx, s)
	if err != nil {
		return Claim{}, err
	}
	if forkclitool.EventState(row.State).Terminal() {
		return Claim{Decision: Replay, Fence: row.Fence, Result: storedResult(row)}, nil
	}
	if row.LeaseExpiresAt.Valid && row.LeaseExpiresAt.Time.After(now) {
		return Claim{}, ErrBusy
	}
	assocs := associations(row)
	// A lost call runs again only while both its first run and this retry
	// declare it replay safe, so a tool whose replay wrapper went off since
	// never runs twice.
	safe := row.ReplaySafe && s.ReplaySafe
	if len(assocs) == 0 && !safe {
		row, err = endLost(ctx, tx, row, "the call was lost and may have run", now)
		if err != nil {
			return Claim{}, err
		}
		return Claim{Decision: Replay, Fence: row.Fence, Result: storedResult(row)}, nil
	}
	row, err = tx.UpdateChatNestedCall(ctx, j.takeoverParams(row, s.Owner, now))
	if err != nil {
		return Claim{}, xerrors.Errorf("take over nested call: %w", err)
	}
	claim := Claim{Decision: Dispatch, Fence: row.Fence, Associations: assocs}
	// A replay safe call runs again even when it created a child or a run:
	// the tool returns what its first run created, by the tool call ID.
	if len(assocs) > 0 && !safe {
		claim.Decision = Reconcile
	} else if row.RewrittenBy != "" {
		// The call runs again from the input the CLI sent, and its pre tool
		// use hooks run again and record their rewrite again, so the lost
		// run's rewrite goes.
		if _, err := tx.ClearChatNestedCallRewrite(ctx, forkdb.ClearChatNestedCallRewriteParams{
			Now: now, RequestID: row.RequestID, ChatID: row.ChatID, Fence: row.Fence,
		}); err != nil {
			return Claim{}, xerrors.Errorf("clear nested call rewrite: %w", err)
		}
	}
	return claim, nil
}

// Deny records a call that policy refused before it started.
func (j *Journal) Deny(ctx context.Context, s Start, cerr *forkclitool.Error) (forkclitool.CallResult, error) {
	result := forkclitool.CallResult{
		Version: forkclitool.Version, RequestID: s.Key.RequestID, ToolID: s.ToolID,
		Status: forkclitool.CallDenied, Error: cerr,
	}
	var out forkclitool.CallResult
	err := forkdb.InTx(j.db, func(_ database.Store, tx forkdb.Store) error {
		now := j.clock.Now()
		params := j.insertParams(s, now, string(forkclitool.EventDenied))
		params.LeaseOwner, params.LeaseExpiresAt = uuid.NullUUID{}, sql.NullTime{}
		params.FinishedAt = sql.NullTime{Time: now, Valid: true}
		stored, digest := encodeResult(result, nil)
		params.Result = pqtype.NullRawMessage{RawMessage: stored, Valid: true}
		params.ResultDigest = digest
		row, err := tx.InsertChatNestedCall(ctx, params)
		if err == nil {
			out = result
			return appendEvent(ctx, tx, row, forkclitool.EventDenied, 0, nil, cerr, now)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return xerrors.Errorf("insert denied nested call: %w", err)
		}
		row, err = j.lockBound(ctx, tx, s)
		if err != nil {
			return err
		}
		if !forkclitool.EventState(row.State).Terminal() {
			return ErrConflict
		}
		out = storedResult(row)
		return nil
	}, nil)
	return out, err
}

// Finish records the outcome of a call under the fence of its claim. A
// repeat of the same outcome is accepted, so a writer may retry.
func (j *Journal) Finish(ctx context.Context, key forkclitool.JournalKey, fence int64, result forkclitool.CallResult) error {
	return j.FinishWithUserResult(ctx, key, fence, result, nil)
}

// FinishWithUserResult is Finish with the user-only result of the tool,
// such as a transcript for the UI. The journal row keeps it and the UI
// reads it, but no result the CLI or a replay gets carries it.
func (j *Journal) FinishWithUserResult(ctx context.Context, key forkclitool.JournalKey, fence int64, result forkclitool.CallResult, userResult json.RawMessage) error {
	return forkdb.InTx(j.db, func(_ database.Store, tx forkdb.Store) error {
		row, err := lockFenced(ctx, tx, key, fence)
		if err != nil {
			return err
		}
		if forkclitool.EventState(row.State).Terminal() {
			_, digest := encodeResult(result, userResult)
			if bytes.Equal(digest, row.ResultDigest) {
				return nil
			}
			return ErrConflict
		}
		_, err = finishFenced(ctx, tx, row, row.Fence, result, userResult, j.clock.Now())
		return err
	}, nil)
}

// Renew extends the lease of an open call.
func (j *Journal) Renew(ctx context.Context, key forkclitool.JournalKey, fence int64) error {
	return forkdb.InTx(j.db, func(_ database.Store, tx forkdb.Store) error {
		row, err := lockFenced(ctx, tx, key, fence)
		if err != nil {
			return err
		}
		if forkclitool.EventState(row.State).Terminal() {
			return ErrFenced
		}
		now := j.clock.Now()
		params := sameParams(row, now)
		params.LeaseExpiresAt = sql.NullTime{Time: now.Add(j.lease), Valid: true}
		_, err = tx.UpdateChatNestedCall(ctx, params)
		return err
	}, nil)
}

// Release gives up the lease of an open call without an outcome, so the
// next claim of its request ID takes it over at once instead of waiting
// for the lease to expire. The call stays open, and the sweep treats it as
// any call whose lease expired.
func (j *Journal) Release(ctx context.Context, key forkclitool.JournalKey, fence int64) error {
	return forkdb.InTx(j.db, func(_ database.Store, tx forkdb.Store) error {
		row, err := lockFenced(ctx, tx, key, fence)
		if err != nil {
			return err
		}
		if forkclitool.EventState(row.State).Terminal() {
			return ErrFenced
		}
		now := j.clock.Now()
		params := sameParams(row, now)
		params.LeaseExpiresAt = sql.NullTime{Time: now, Valid: true}
		_, err = tx.UpdateChatNestedCall(ctx, params)
		return err
	}, nil)
}

func (j *Journal) insertParams(s Start, now time.Time, state string) forkdb.InsertChatNestedCallParams {
	return forkdb.InsertChatNestedCallParams{
		RequestID:          s.Key.RequestID,
		ProviderCallID:     s.Key.ProviderCallID,
		ActorID:            s.ActorID,
		AgentID:            uuid.NullUUID{UUID: s.AgentID, Valid: s.AgentID != uuid.Nil},
		ProcessID:          s.ProcessID,
		ToolID:             s.ToolID,
		InputDigest:        CallDigest(s.Key.RequestID, s.Input, s.NoAttach),
		Input:              pqtype.NullRawMessage{RawMessage: boundInput(s.Input), Valid: true},
		ReplaySafe:         s.ReplaySafe,
		State:              state,
		LeaseOwner:         uuid.NullUUID{UUID: s.Owner, Valid: true},
		LeaseExpiresAt:     sql.NullTime{Time: now.Add(j.lease), Valid: true},
		Now:                now,
		ChatID:             s.Key.ChatID,
		OrganizationID:     s.Key.OrganizationID,
		AssistantMessageID: s.Key.AssistantMessageID,
	}
}

func (j *Journal) takeoverParams(row forkdb.ChatNestedCall, owner uuid.UUID, now time.Time) forkdb.UpdateChatNestedCallParams {
	params := sameParams(row, now)
	params.NewFence = row.Fence + 1
	params.LeaseOwner = uuid.NullUUID{UUID: owner, Valid: true}
	params.LeaseExpiresAt = sql.NullTime{Time: now.Add(j.lease), Valid: true}
	return params
}

// lockBound locks the row of a retried request ID and checks that the
// retry is the same call.
func (*Journal) lockBound(ctx context.Context, tx forkdb.Store, s Start) (forkdb.ChatNestedCall, error) {
	row, err := lockKey(ctx, tx, s.Key)
	if err != nil {
		return row, err
	}
	same := row.OrganizationID == s.Key.OrganizationID &&
		row.AssistantMessageID == s.Key.AssistantMessageID &&
		row.ProviderCallID == s.Key.ProviderCallID &&
		row.ActorID == s.ActorID &&
		row.ProcessID == s.ProcessID &&
		row.ToolID == s.ToolID &&
		bytes.Equal(row.InputDigest, CallDigest(s.Key.RequestID, s.Input, s.NoAttach))
	if !same {
		return row, ErrBindingMismatch
	}
	return row, nil
}

func lockKey(ctx context.Context, tx forkdb.Store, key forkclitool.JournalKey) (forkdb.ChatNestedCall, error) {
	row, err := tx.GetChatNestedCallForUpdate(ctx, forkdb.GetChatNestedCallForUpdateParams{RequestID: key.RequestID, ChatID: key.ChatID})
	if errors.Is(err, sql.ErrNoRows) {
		return row, ErrNotFound
	}
	if err != nil {
		return row, xerrors.Errorf("lock nested call: %w", err)
	}
	return row, nil
}

func lockFenced(ctx context.Context, tx forkdb.Store, key forkclitool.JournalKey, fence int64) (forkdb.ChatNestedCall, error) {
	row, err := lockKey(ctx, tx, key)
	if err == nil && row.Fence != fence {
		return row, ErrFenced
	}
	return row, err
}

// sameParams rewrites row as it is, for a caller to change some fields.
func sameParams(row forkdb.ChatNestedCall, now time.Time) forkdb.UpdateChatNestedCallParams {
	return forkdb.UpdateChatNestedCallParams{
		State:          row.State,
		Associations:   row.Associations,
		Result:         row.Result,
		ResultDigest:   row.ResultDigest,
		NewFence:       row.Fence,
		LeaseOwner:     row.LeaseOwner,
		LeaseExpiresAt: row.LeaseExpiresAt,
		LastSeq:        row.LastSeq,
		Deliveries:     row.Deliveries,
		FinishedAt:     row.FinishedAt,
		Now:            now,
		RequestID:      row.RequestID,
		ChatID:         row.ChatID,
		Fence:          row.Fence,
	}
}

// endLost ends an open call that will not report as uncertain. A replay
// safe call too, since it may have run, and an outcome of canceled could
// lead the model to run it again. It moves the fence.
func endLost(ctx context.Context, tx forkdb.Store, row forkdb.ChatNestedCall, why string, now time.Time) (forkdb.ChatNestedCall, error) {
	result := uncertainResult(row, why)
	row.Fence++
	return finishFenced(ctx, tx, row, row.Fence-1, result, nil, now)
}

// finishFenced writes the outcome of row, read under fence, and its event.
func finishFenced(ctx context.Context, tx forkdb.Store, row forkdb.ChatNestedCall, fence int64, result forkclitool.CallResult, userResult json.RawMessage, now time.Time) (forkdb.ChatNestedCall, error) {
	state := outcomeState(result.Status)
	if !forkclitool.ValidTransition(forkclitool.EventState(row.State), state) {
		return row, xerrors.Errorf("nested call cannot go from %s to %s", row.State, state)
	}
	stored, digest := encodeResult(result, userResult)
	params := sameParams(row, now)
	params.Fence = fence
	params.State = string(state)
	params.Result = pqtype.NullRawMessage{RawMessage: stored, Valid: true}
	params.ResultDigest = digest
	params.LeaseOwner, params.LeaseExpiresAt = uuid.NullUUID{}, sql.NullTime{}
	params.LastSeq = row.LastSeq + 1
	params.FinishedAt = sql.NullTime{Time: now, Valid: true}
	updated, err := tx.UpdateChatNestedCall(ctx, params)
	if errors.Is(err, sql.ErrNoRows) {
		return row, ErrFenced
	}
	if err != nil {
		return row, xerrors.Errorf("finish nested call: %w", err)
	}
	if err := appendEvent(ctx, tx, updated, state, 0, nil, result.Error, now); err != nil {
		return row, err
	}
	return updated, nil
}

// appendEvent appends the event of row's last_seq. row is the row as the
// same transaction wrote it.
func appendEvent(ctx context.Context, tx forkdb.Store, row forkdb.ChatNestedCall, state forkclitool.EventState, attempt int, a *forkclitool.Association, cerr *forkclitool.Error, now time.Time) error {
	params := forkdb.AppendChatNestedCallEventParams{
		ChatID: row.ChatID, RequestID: row.RequestID, Seq: row.LastSeq, State: string(state),
		Fence: row.Fence, Attempt: int32(attempt), Now: now, //nolint:gosec // attempt is at most maxDeliveryEvents.
	}
	if a != nil {
		params.AssociationKind, params.AssociationID = a.Kind, a.ID
	}
	if cerr != nil {
		params.Error = pqtype.NullRawMessage{RawMessage: encodeError(cerr), Valid: true}
	}
	if _, err := tx.AppendChatNestedCallEvent(ctx, params); err != nil {
		return xerrors.Errorf("append nested call event: %w", err)
	}
	return nil
}

func outcomeState(status forkclitool.CallStatus) forkclitool.EventState {
	switch status {
	case forkclitool.CallDenied:
		return forkclitool.EventDenied
	case forkclitool.CallCanceled:
		return forkclitool.EventCanceled
	case forkclitool.CallUncertain:
		return forkclitool.EventUncertain
	default:
		// A tool error is an outcome too: the tool ran and reported it.
		return forkclitool.EventCompleted
	}
}

func knownStatus(status forkclitool.CallStatus) bool {
	switch status {
	case forkclitool.CallCompleted, forkclitool.CallError, forkclitool.CallDenied,
		forkclitool.CallCanceled, forkclitool.CallUncertain:
		return true
	default:
		return false
	}
}

func uncertainResult(row forkdb.ChatNestedCall, why string) forkclitool.CallResult {
	return forkclitool.CallResult{
		Version: forkclitool.Version, RequestID: row.RequestID, ToolID: row.ToolID,
		Status: forkclitool.CallUncertain, Error: forkclitool.NewError(forkclitool.ErrorUncertain, why),
	}
}

func associations(row forkdb.ChatNestedCall) []forkclitool.Association {
	var out []forkclitool.Association
	_ = json.Unmarshal(row.Associations, &out)
	return out
}

// storedResult returns the recorded outcome of a finished call. After the
// payload purge only the status and the error code remain, so a failed call
// still replays as a failure.
func storedResult(row forkdb.ChatNestedCall) forkclitool.CallResult {
	var result forkclitool.CallResult
	if !row.PayloadPurgedAt.Valid {
		if row.Result.Valid && json.Unmarshal(row.Result.RawMessage, &result) == nil {
			return result
		}
		return uncertainResult(row, "the recorded result is unreadable")
	}
	var kept struct {
		Status forkclitool.CallStatus `json:"status"`
		Error  *struct {
			Code forkclitool.ErrorCode `json:"code"`
		} `json:"error"`
	}
	if !row.Result.Valid || json.Unmarshal(row.Result.RawMessage, &kept) != nil ||
		!knownStatus(kept.Status) || outcomeState(kept.Status) != forkclitool.EventState(row.State) {
		return uncertainResult(row, "the recorded result was purged")
	}
	result = forkclitool.CallResult{
		Version: forkclitool.Version, RequestID: row.RequestID, ToolID: row.ToolID,
		Status: kept.Status, Notices: []string{"the recorded result was purged"},
	}
	if kept.Error != nil && kept.Error.Code != "" {
		result.Error = forkclitool.NewError(kept.Error.Code, "the recorded error was purged")
	} else if kept.Status == forkclitool.CallError {
		result.Error = forkclitool.NewError(forkclitool.ErrorToolFailed, "the recorded error was purged")
	}
	return result
}

// storedUserResult returns the user-only result of a finished call, nil
// when it has none or the payload purge cleared it.
func storedUserResult(row forkdb.ChatNestedCall) json.RawMessage {
	if row.PayloadPurgedAt.Valid || !row.Result.Valid {
		return nil
	}
	var kept struct {
		UserResult json.RawMessage `json:"user_result"`
	}
	if json.Unmarshal(row.Result.RawMessage, &kept) != nil {
		return nil
	}
	return kept.UserResult
}
