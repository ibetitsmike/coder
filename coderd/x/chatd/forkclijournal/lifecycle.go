package forkclijournal

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

const (
	// maxAssociations matches the check on chat_nested_calls.associations.
	maxAssociations = 16
	// maxDeliveryEvents bounds the delivery events of one call. Later
	// deliveries only count in deliveries.
	maxDeliveryEvents = 8
)

// Associate links an open call to a child, run or process it created.
func (j *Journal) Associate(ctx context.Context, key forkclitool.JournalKey, fence int64, a forkclitool.Association) error {
	if a.Kind == "" || len(a.Kind) > 64 || a.ID == "" || len(a.ID) > 256 {
		return xerrors.New("invalid nested call association")
	}
	return forkdb.InTx(j.db, func(_ database.Store, tx forkdb.Store) error {
		now := j.clock.Now()
		row, err := lockFenced(ctx, tx, key, fence)
		if err != nil {
			return err
		}
		if forkclitool.EventState(row.State).Terminal() {
			return ErrFenced
		}
		assocs := associations(row)
		if slices.Contains(assocs, a) {
			return nil
		}
		if len(assocs) >= maxAssociations {
			return xerrors.New("nested call has too many associations")
		}
		encoded, err := json.Marshal(append(assocs, a))
		if err != nil {
			return xerrors.Errorf("encode associations: %w", err)
		}
		params := sameParams(row, now)
		params.State = string(forkclitool.EventAssociated)
		params.Associations = encoded
		params.LastSeq = row.LastSeq + 1
		updated, err := tx.UpdateChatNestedCall(ctx, params)
		if err != nil {
			return xerrors.Errorf("associate nested call: %w", err)
		}
		return appendEvent(ctx, tx, updated, forkclitool.EventAssociated, 0, &a, nil, now)
	}, nil)
}

// Cancel ends an open call for reason and returns the call's status. It
// moves the fence, so the worker that runs the call cannot record a result
// after it. The call may have had its effect, so it ends uncertain. A
// finished call keeps its status.
func (j *Journal) Cancel(ctx context.Context, key forkclitool.JournalKey, reason forkclitool.CancelReason) (forkclitool.CallStatus, error) {
	var status forkclitool.CallStatus
	err := forkdb.InTx(j.db, func(_ database.Store, tx forkdb.Store) error {
		row, err := lockKey(ctx, tx, key)
		if err != nil {
			return err
		}
		if !forkclitool.EventState(row.State).Terminal() {
			row, err = endLost(ctx, tx, row, "canceled: "+string(reason), j.clock.Now())
			if err != nil {
				return err
			}
		}
		status = storedResult(row).Status
		return nil
	}, nil)
	return status, err
}

// Deliver records one hand-off of the outcome to the CLI and returns its
// attempt number, from 1.
func (j *Journal) Deliver(ctx context.Context, key forkclitool.JournalKey) (int, error) {
	var attempt int
	err := forkdb.InTx(j.db, func(_ database.Store, tx forkdb.Store) error {
		row, err := lockKey(ctx, tx, key)
		if err != nil {
			return err
		}
		if !forkclitool.EventState(row.State).Terminal() {
			return xerrors.New("nested call has no outcome to deliver")
		}
		now := j.clock.Now()
		attempt = int(row.Deliveries) + 1
		params := sameParams(row, now)
		params.Deliveries = row.Deliveries + 1
		if attempt <= maxDeliveryEvents {
			params.LastSeq = row.LastSeq + 1
		}
		updated, err := tx.UpdateChatNestedCall(ctx, params)
		if err != nil {
			return xerrors.Errorf("count nested call delivery: %w", err)
		}
		if attempt > maxDeliveryEvents {
			return nil
		}
		return appendEvent(ctx, tx, updated, forkclitool.EventDelivery, attempt, nil, nil, now)
	}, nil)
	return attempt, err
}

// Sweep ends open calls whose lease expired more than grace ago, after a
// worker or agent loss when no retry came. A replay safe call that a rerun
// may still claim, because its chat runs on the step of the call, ends only
// once its lease expired more than rerunGrace ago, so a server restart
// reruns it instead of ending it. ListChatNestedCallsLeaseExpired holds the
// rule. Each call ends uncertain. A rerun that claims the call first moves
// its fence, and the sweep then writes nothing. It returns how many it
// ended. It logs a row that fails with its chat and request IDs, goes on
// with the next row and returns the failures joined. The end of ctx stops
// it at once, without a log.
func (j *Journal) Sweep(ctx context.Context, logger slog.Logger, grace, rerunGrace time.Duration, limit int32) (int, error) {
	now := j.clock.Now()
	fdb, err := forkdb.From(j.db)
	if err != nil {
		return 0, err
	}
	rows, err := fdb.ListChatNestedCallsLeaseExpired(ctx, forkdb.ListChatNestedCallsLeaseExpiredParams{
		Now: now.Add(-grace), RerunBefore: now.Add(-max(grace, rerunGrace)), LimitCount: limit,
	})
	if err != nil {
		if ctx.Err() == nil {
			logger.Warn(ctx, "list expired nested calls", slog.Error(err))
		}
		return 0, xerrors.Errorf("list expired nested calls: %w", err)
	}
	ended := 0
	var errs []error
	for _, r := range rows {
		if ctx.Err() != nil {
			return ended, errors.Join(append(errs, ctx.Err())...)
		}
		ok, err := j.sweepOne(ctx, r, now.Add(-grace), now)
		if err != nil {
			if ctx.Err() != nil {
				return ended, errors.Join(append(errs, ctx.Err())...)
			}
			logger.Warn(ctx, "sweep nested call",
				slog.F("chat_id", r.ChatID), slog.F("request_id", r.RequestID), slog.Error(err))
			errs = append(errs, xerrors.Errorf("sweep nested call %s: %w", r.RequestID, err))
			continue
		}
		if ok {
			ended++
		}
	}
	return ended, errors.Join(errs...)
}

// sweepOne ends the call that the sweep listed as r, unless it moved on
// since the list: a takeover, an outcome, or a renewal that the list missed.
// A call whose chat was deleted since the list went with the chat, so it
// ends quietly.
func (j *Journal) sweepOne(ctx context.Context, r forkdb.ChatNestedCall, cutoff, now time.Time) (bool, error) {
	ended := false
	err := forkdb.InTx(j.db, func(_ database.Store, tx forkdb.Store) error {
		row, err := tx.GetChatNestedCallForUpdate(ctx, forkdb.GetChatNestedCallForUpdateParams{RequestID: r.RequestID, ChatID: r.ChatID})
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if row.Fence != r.Fence || forkclitool.EventState(row.State).Terminal() ||
			!row.LeaseExpiresAt.Valid || row.LeaseExpiresAt.Time.After(cutoff) {
			return nil
		}
		_, err = endLost(ctx, tx, row, "the worker or agent was lost", now)
		ended = err == nil
		return err
	}, nil)
	return ended, err
}
