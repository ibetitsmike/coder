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
	Input  json.RawMessage
	Result *forkclitool.CallResult
	// UserResult is the user-only result of a finished call, for the UI.
	// It is nil when the tool set none or the purge cleared it.
	UserResult json.RawMessage
	Deliveries int
	CreatedAt  time.Time
	FinishedAt *time.Time
}

// MaxSnapshotLimit bounds the calls of one snapshot page.
const MaxSnapshotLimit = 200

// Page is the position after which a snapshot page starts: the start time
// and request ID of the last call of the page before. The zero Page is the
// first page.
type Page struct {
	CreatedAt time.Time
	RequestID uuid.UUID
}

// Snapshot returns a page of up to limit calls of a chat, the chat_seq to
// stream events after, and the position of the next page, nil on the last
// page. It reads the cursor before the calls, so an event that commits
// between the two reads can show in both, and a reader drops the copy by its
// seq. An event that commits after the page query shows only in the stream.
// A reader streams after the cursor of its first page: a later page shows
// each call at that cursor or after it, so no call is lost between the pages
// and the stream.
func (j *Journal) Snapshot(ctx context.Context, chatID uuid.UUID, after Page, limit int32) (int64, []Call, *Page, error) {
	if limit <= 0 || limit > MaxSnapshotLimit {
		return 0, nil, nil, xerrors.Errorf("snapshot limit must be between 1 and %d", MaxSnapshotLimit)
	}
	fdb, err := forkdb.From(j.db)
	if err != nil {
		return 0, nil, nil, err
	}
	cursor, err := fdb.GetChatNestedCallCursor(ctx, chatID)
	if err != nil {
		return 0, nil, nil, xerrors.Errorf("read nested call cursor: %w", err)
	}
	rows, err := fdb.ListChatNestedCalls(ctx, forkdb.ListChatNestedCallsParams{
		ChatID: chatID, AfterCreatedAt: after.CreatedAt, AfterRequestID: after.RequestID, LimitCount: limit + 1,
	})
	if err != nil {
		return 0, nil, nil, xerrors.Errorf("list nested calls: %w", err)
	}
	var next *Page
	if len(rows) > int(limit) {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		next = &Page{CreatedAt: last.CreatedAt, RequestID: last.RequestID}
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
			call.UserResult = storedUserResult(row)
			call.FinishedAt = &row.FinishedAt.Time
		}
		calls = append(calls, call)
	}
	return cursor, calls, next, nil
}

// Entry is an event with its position among the events of the chat.
type Entry struct {
	Cursor int64
	forkclitool.Event
}

// Events returns the events of a chat after a chat_seq, in order, with the
// chat_seq to read after next.
func (j *Journal) Events(ctx context.Context, chatID uuid.UUID, after int64, limit int32) ([]Entry, int64, error) {
	fdb, err := forkdb.From(j.db)
	if err != nil {
		return nil, after, err
	}
	rows, err := fdb.ListChatNestedCallEvents(ctx, forkdb.ListChatNestedCallEventsParams{ChatID: chatID, AfterSeq: after, LimitCount: limit})
	if err != nil {
		return nil, after, xerrors.Errorf("list nested call events: %w", err)
	}
	calls := map[uuid.UUID]forkdb.ChatNestedCall{}
	events := make([]Entry, 0, len(rows))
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
		events = append(events, Entry{Cursor: row.ChatSeq, Event: event})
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
