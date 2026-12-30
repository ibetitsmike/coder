package forkclijournal

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"

	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// Admission is what an open call runs with after its pre tool use hooks.
type Admission struct {
	// Rewritten is set when a hook changed the input. Only then are
	// RewrittenBy and Input written.
	Rewritten   bool
	RewrittenBy string
	// Input is the exact input the tool runs with. One over
	// forkdb.MaxChatNestedCallEffectiveInputBytes is recorded by its length
	// only.
	Input json.RawMessage
	// TouchedPaths are the file paths the call reads, writes or edits. The
	// caller bounds them.
	TouchedPaths []string
}

// RecordAdmission writes a under the fence of the claim, before the tool
// runs. It returns how many distinct paths the call has before the journal
// keeps the first 64. ErrFenced means the call was taken over or finished.
func (j *Journal) RecordAdmission(ctx context.Context, key forkclitool.JournalKey, fence int64, a Admission) (int, error) {
	fdb, err := forkdb.From(j.db)
	if err != nil {
		return 0, err
	}
	params := forkdb.RecordChatNestedCallAdmissionParams{
		TouchedPaths: a.TouchedPaths,
		RequestID:    key.RequestID,
		ChatID:       key.ChatID,
		Fence:        fence,
		Rewritten:    a.Rewritten,
		RewrittenBy:  a.RewrittenBy,
		Now:          j.clock.Now(),
	}
	if params.TouchedPaths == nil {
		params.TouchedPaths = []string{}
	}
	if a.Rewritten {
		params.InputBytes = int32(min(len(a.Input), math.MaxInt32)) //nolint:gosec // Clamped to int32.
		if len(a.Input) <= forkdb.MaxChatNestedCallEffectiveInputBytes {
			params.Input = sql.NullString{String: string(a.Input), Valid: true}
		}
	}
	row, err := fdb.RecordChatNestedCallAdmission(ctx, params)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrFenced
	}
	if err != nil {
		return 0, xerrors.Errorf("record nested call admission: %w", err)
	}
	return int(row.MergedPaths), nil
}

// InputState says what the journal knows of the input a call ran with.
type InputState int

const (
	// InputOriginal means no hook rewrote the input, so the call ran with
	// the input the CLI sent.
	InputOriginal InputState = iota
	// InputStored means a hook rewrote the input and EffectiveInput.Input
	// holds the exact bytes.
	InputStored
	// InputOversized means a hook rewrote the input to more than the
	// journal stores. Only its length is known.
	InputOversized
	// InputUnavailable means a hook rewrote the input and the journal no
	// longer holds it, after the payload purge or `dbcrypt delete`.
	InputUnavailable
)

// EffectiveInput is the input a call ran with, as far as the journal knows.
type EffectiveInput struct {
	State       InputState
	RewrittenBy string
	// Input is set only for InputStored.
	Input json.RawMessage
	// Bytes is the length of a stored or oversized input.
	Bytes int
}

// EffectiveInput reads what a call ran with, from one snapshot of the call
// and its effective input. It is for the server: no API returns it.
func (j *Journal) EffectiveInput(ctx context.Context, key forkclitool.JournalKey) (EffectiveInput, error) {
	var out EffectiveInput
	err := forkdb.InTx(j.db, func(_ database.Store, tx forkdb.Store) error {
		row, err := tx.GetChatNestedCall(ctx, forkdb.GetChatNestedCallParams{RequestID: key.RequestID, ChatID: key.ChatID})
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return xerrors.Errorf("read nested call: %w", err)
		}
		out.RewrittenBy = row.RewrittenBy
		if row.RewrittenBy == "" {
			out.State = InputOriginal
			return nil
		}
		stored, err := tx.GetChatNestedCallEffectiveInput(ctx, forkdb.GetChatNestedCallEffectiveInputParams{RequestID: key.RequestID, ChatID: key.ChatID})
		if errors.Is(err, sql.ErrNoRows) {
			out.State = InputUnavailable
			return nil
		}
		if err != nil {
			return xerrors.Errorf("read nested call effective input: %w", err)
		}
		out.Bytes = int(stored.InputBytes)
		if !stored.Input.Valid {
			out.State = InputOversized
			return nil
		}
		out.State = InputStored
		out.Input = json.RawMessage(stored.Input.String)
		return nil
	}, &database.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	return out, err
}
