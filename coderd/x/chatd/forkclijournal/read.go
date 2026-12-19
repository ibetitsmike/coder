package forkclijournal

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// Call is one call of a snapshot, with its stored, redacted payloads.
type Call struct {
	Key          forkclitool.JournalKey
	ToolID       string
	RewrittenBy  string
	State        forkclitool.EventState
	Seq          int64
	Associations []forkclitool.Association
	// Input is nil when the payload purge cleared it. Result is nil while
	// the call is open, and keeps only the outcome after the purge.
	Input      json.RawMessage
	Result     *forkclitool.CallResult
	Deliveries int
	CreatedAt  time.Time
	FinishedAt *time.Time
}

// Snapshot returns the calls of a chat and the chat_seq to stream events
// after. It reads the cursor first, so an event that commits during the read
// shows in both, and a reader drops it by its seq.
func (j *Journal) Snapshot(ctx context.Context, chatID uuid.UUID, limit int32) (int64, []Call, error) {
	fdb, err := forkdb.From(j.db)
	if err != nil {
		return 0, nil, err
	}
	cursor, err := fdb.GetChatNestedCallCursor(ctx, chatID)
	if err != nil {
		return 0, nil, xerrors.Errorf("read nested call cursor: %w", err)
	}
	rows, err := fdb.ListChatNestedCalls(ctx, forkdb.ListChatNestedCallsParams{ChatID: chatID, LimitCount: limit})
	if err != nil {
		return 0, nil, xerrors.Errorf("list nested calls: %w", err)
	}
	calls := make([]Call, 0, len(rows))
	for _, row := range rows {
		call := Call{
			Key:          keyOf(row),
			ToolID:       row.ToolID,
			RewrittenBy:  row.RewrittenBy,
			State:        forkclitool.EventState(row.State),
			Seq:          row.LastSeq,
			Associations: associations(row),
			Deliveries:   int(row.Deliveries),
			CreatedAt:    row.CreatedAt,
		}
		if row.Input.Valid {
			call.Input = row.Input.RawMessage
		}
		if call.State.Terminal() {
			result := storedResult(row)
			call.Result = &result
			call.FinishedAt = &row.FinishedAt.Time
		}
		calls = append(calls, call)
	}
	return cursor, calls, nil
}

// Events returns the events of a chat after a chat_seq, in order, with the
// chat_seq to read after next.
func (j *Journal) Events(ctx context.Context, chatID uuid.UUID, after int64, limit int32) ([]forkclitool.Event, int64, error) {
	fdb, err := forkdb.From(j.db)
	if err != nil {
		return nil, after, err
	}
	rows, err := fdb.ListChatNestedCallEvents(ctx, forkdb.ListChatNestedCallEventsParams{ChatID: chatID, AfterSeq: after, LimitCount: limit})
	if err != nil {
		return nil, after, xerrors.Errorf("list nested call events: %w", err)
	}
	calls := map[uuid.UUID]forkdb.ChatNestedCall{}
	events := make([]forkclitool.Event, 0, len(rows))
	for _, row := range rows {
		call, ok := calls[row.RequestID]
		if !ok {
			call, err = fdb.GetChatNestedCall(ctx, forkdb.GetChatNestedCallParams{RequestID: row.RequestID, ChatID: chatID})
			if err != nil {
				return nil, after, xerrors.Errorf("read nested call: %w", err)
			}
			calls[row.RequestID] = call
		}
		event := forkclitool.Event{
			Version:     forkclitool.Version,
			Key:         keyOf(call),
			Seq:         row.Seq,
			State:       forkclitool.EventState(row.State),
			At:          row.CreatedAt,
			ToolID:      call.ToolID,
			Attempt:     int(row.Attempt),
			RewrittenBy: call.RewrittenBy,
		}
		if row.AssociationKind != "" {
			event.Association = &forkclitool.Association{Kind: row.AssociationKind, ID: row.AssociationID}
		}
		if row.Error.Valid {
			var cerr forkclitool.Error
			if json.Unmarshal(row.Error.RawMessage, &cerr) == nil {
				event.Error = &cerr
			}
		}
		events = append(events, event)
		after = row.ChatSeq
	}
	return events, after, nil
}

func keyOf(row forkdb.ChatNestedCall) forkclitool.JournalKey {
	return forkclitool.JournalKey{
		OrganizationID:     row.OrganizationID,
		ChatID:             row.ChatID,
		AssistantMessageID: row.AssistantMessageID,
		ProviderCallID:     row.ProviderCallID,
		RequestID:          row.RequestID,
	}
}
