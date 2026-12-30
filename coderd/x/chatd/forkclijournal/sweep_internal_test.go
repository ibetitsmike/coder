package forkclijournal

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

const sweepInputMarker = "sweep-input-marker"

type sweepFixture struct {
	db    database.Store
	clock *quartz.Mock
	j     *Journal
	chat  database.Chat
	msg   database.ChatMessage
}

func newSweepFixture(t *testing.T) sweepFixture {
	t.Helper()
	db, _ := dbtestutil.NewDB(t)
	clock := quartz.NewMock(t)
	chat := dbgen.Chat(t, db, database.Chat{
		OrganizationID:    dbgen.Organization(t, db, database.Organization{}).ID,
		OwnerID:           dbgen.User(t, db, database.User{}).ID,
		LastModelConfigID: dbgen.ChatModelConfig(t, db, database.ChatModelConfig{}).ID,
	})
	msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	return sweepFixture{db: db, clock: clock, j: New(db, clock, time.Minute), chat: chat, msg: msg}
}

func (f sweepFixture) start(replaySafe bool) Start {
	return Start{
		Key: forkclitool.JournalKey{
			OrganizationID:     f.chat.OrganizationID,
			ChatID:             f.chat.ID,
			AssistantMessageID: f.msg.ID,
			ProviderCallID:     "call_bash",
			RequestID:          uuid.New(),
		},
		ActorID:    f.chat.OwnerID,
		ProcessID:  "proc-1",
		ToolID:     "coder:list_templates",
		Input:      json.RawMessage(`{"q":"` + sweepInputMarker + `"}`),
		ReplaySafe: replaySafe,
		Owner:      uuid.New(),
	}
}

// row returns the call of s, or false when it is gone.
func (f sweepFixture) row(ctx context.Context, t *testing.T, s Start) (forkdb.ChatNestedCall, bool) {
	t.Helper()
	fdb, err := forkdb.From(f.db)
	require.NoError(t, err)
	row, err := fdb.GetChatNestedCall(ctx, forkdb.GetChatNestedCallParams{RequestID: s.Key.RequestID, ChatID: s.Key.ChatID})
	if errors.Is(err, sql.ErrNoRows) {
		return forkdb.ChatNestedCall{}, false
	}
	require.NoError(t, err)
	return row, true
}

// TestSweepStale proves the sweep spares a call that moved on after the
// sweep listed it. The change has to land between the list and the lock,
// so the test calls sweepOne with the stale listed row.
func TestSweepStale(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		replaySafe bool
		change     func(ctx context.Context, t *testing.T, f sweepFixture, s Start, claim Claim)
		check      func(t *testing.T, claim Claim, row forkdb.ChatNestedCall, found bool)
	}{
		{
			name: "Renewed",
			change: func(ctx context.Context, t *testing.T, f sweepFixture, s Start, claim Claim) {
				require.NoError(t, f.j.Renew(ctx, s.Key, claim.Fence))
			},
			check: func(t *testing.T, claim Claim, row forkdb.ChatNestedCall, found bool) {
				require.True(t, found)
				require.False(t, forkclitool.EventState(row.State).Terminal(), "a renewed lease keeps the call")
				require.Equal(t, claim.Fence, row.Fence)
			},
		},
		{
			name: "Finished",
			change: func(ctx context.Context, t *testing.T, f sweepFixture, s Start, claim Claim) {
				require.NoError(t, f.j.Finish(ctx, s.Key, claim.Fence, forkclitool.CallResult{
					Version: forkclitool.Version, RequestID: s.Key.RequestID, ToolID: s.ToolID,
					Status: forkclitool.CallCompleted, Content: []forkclitool.Content{{Type: "text", Text: "done"}},
				}))
			},
			check: func(t *testing.T, _ Claim, row forkdb.ChatNestedCall, found bool) {
				require.True(t, found)
				require.Equal(t, forkclitool.EventCompleted, forkclitool.EventState(row.State), "the outcome stays")
			},
		},
		{
			name:       "TakenOver",
			replaySafe: true,
			change: func(ctx context.Context, t *testing.T, f sweepFixture, s Start, claim Claim) {
				retry, err := f.j.Begin(ctx, s)
				require.NoError(t, err)
				require.Equal(t, Dispatch, retry.Decision)
				require.Greater(t, retry.Fence, claim.Fence)
			},
			check: func(t *testing.T, claim Claim, row forkdb.ChatNestedCall, found bool) {
				require.True(t, found)
				require.False(t, forkclitool.EventState(row.State).Terminal(), "the new owner keeps the call")
				require.Greater(t, row.Fence, claim.Fence)
			},
		},
		{
			name: "ChatDeleted",
			change: func(ctx context.Context, t *testing.T, f sweepFixture, _ Start, _ Claim) {
				_, err := f.db.ArchiveChatByID(ctx, f.chat.ID)
				require.NoError(t, err)
				deleted, err := f.db.DeleteOldChats(ctx, database.DeleteOldChatsParams{BeforeTime: time.Now().Add(time.Hour), LimitCount: 10})
				require.NoError(t, err)
				require.EqualValues(t, 1, deleted)
			},
			check: func(t *testing.T, _ Claim, _ forkdb.ChatNestedCall, found bool) {
				require.False(t, found, "the call went with its chat")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSweepFixture(t)
			ctx := testutil.Context(t, testutil.WaitLong)
			s := f.start(tc.replaySafe)
			claim, err := f.j.Begin(ctx, s)
			require.NoError(t, err)
			f.clock.Advance(3 * time.Minute)
			cutoff := f.clock.Now().Add(-time.Minute)

			fdb, err := forkdb.From(f.db)
			require.NoError(t, err)
			listed, err := fdb.ListChatNestedCallsLeaseExpired(ctx, forkdb.ListChatNestedCallsLeaseExpiredParams{Now: cutoff, RerunBefore: cutoff, LimitCount: 10})
			require.NoError(t, err)
			require.Len(t, listed, 1)
			tc.change(ctx, t, f, s, claim)

			ended, err := f.j.sweepOne(ctx, listed[0], cutoff, f.clock.Now())
			require.NoError(t, err)
			require.False(t, ended)
			row, found := f.row(ctx, t, s)
			tc.check(t, claim, row, found)
		})
	}
}

// sweepFailStore fails the lock of one call, or runs fail for it.
type sweepFailStore struct {
	database.Store
	requestID uuid.UUID
	fail      func(context.Context) error
}

func (s sweepFailStore) InTx(fn func(database.Store) error, opts *database.TxOptions) error {
	return s.Store.InTx(func(tx database.Store) error {
		return fn(sweepFailStore{Store: tx, requestID: s.requestID, fail: s.fail})
	}, opts)
}

func (s sweepFailStore) ForkUnwrap() database.Store { return s.Store }

func (s sweepFailStore) ForkWrap(inner forkdb.Store) forkdb.Store {
	return sweepFailForkStore{Store: inner, requestID: s.requestID, fail: s.fail}
}

type sweepFailForkStore struct {
	forkdb.Store
	requestID uuid.UUID
	fail      func(context.Context) error
}

func (s sweepFailForkStore) GetChatNestedCallForUpdate(ctx context.Context, arg forkdb.GetChatNestedCallForUpdateParams) (forkdb.ChatNestedCall, error) {
	if arg.RequestID == s.requestID {
		return forkdb.ChatNestedCall{}, s.fail(ctx)
	}
	return s.Store.GetChatNestedCallForUpdate(ctx, arg)
}

// TestSweepRowError proves a row that fails is logged once by chat and
// request, without its input, and that the sweep goes on with the next row.
func TestSweepRowError(t *testing.T) {
	t.Parallel()
	f := newSweepFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	failing, next := f.start(false), f.start(false)
	_, err := f.j.Begin(ctx, failing)
	require.NoError(t, err)
	f.clock.Advance(time.Second)
	_, err = f.j.Begin(ctx, next)
	require.NoError(t, err)
	f.clock.Advance(3 * time.Minute)

	boom := xerrors.New("lock failed")
	j := New(sweepFailStore{Store: f.db, requestID: failing.Key.RequestID, fail: func(context.Context) error { return boom }}, f.clock, time.Minute)
	sink := testutil.NewFakeSink(t)
	ended, err := j.Sweep(ctx, sink.Logger(), time.Minute, DefaultRerunGrace, 10)
	require.ErrorIs(t, err, boom)
	require.ErrorContains(t, err, failing.Key.RequestID.String())
	require.Equal(t, 1, ended, "the next row still ends")

	row, _ := f.row(ctx, t, failing)
	require.False(t, forkclitool.EventState(row.State).Terminal())
	row, _ = f.row(ctx, t, next)
	require.Equal(t, forkclitool.EventUncertain, forkclitool.EventState(row.State))

	entries := sink.Entries()
	require.Len(t, entries, 1, "one log for the failing row")
	require.Equal(t, slog.LevelWarn, entries[0].Level)
	fields := map[string]any{}
	for _, field := range entries[0].Fields {
		fields[field.Name] = field.Value
	}
	require.Equal(t, f.chat.ID, fields["chat_id"])
	require.Equal(t, failing.Key.RequestID, fields["request_id"])
	require.NotContains(t, fmt.Sprint(entries[0].Message, entries[0].Fields), sweepInputMarker)
}

// TestSweepContextEnd proves the end of the context stops the sweep at once:
// no later row is touched and nothing is logged.
func TestSweepContextEnd(t *testing.T) {
	t.Parallel()
	f := newSweepFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	first, later := f.start(false), f.start(false)
	_, err := f.j.Begin(ctx, first)
	require.NoError(t, err)
	f.clock.Advance(time.Second)
	_, err = f.j.Begin(ctx, later)
	require.NoError(t, err)
	f.clock.Advance(3 * time.Minute)

	sweepCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	j := New(sweepFailStore{Store: f.db, requestID: first.Key.RequestID, fail: func(ctx context.Context) error {
		cancel()
		return ctx.Err()
	}}, f.clock, time.Minute)
	sink := testutil.NewFakeSink(t)
	ended, err := j.Sweep(sweepCtx, sink.Logger(), time.Minute, DefaultRerunGrace, 10)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, ended)
	require.Empty(t, sink.Entries())
	row, _ := f.row(ctx, t, later)
	require.False(t, forkclitool.EventState(row.State).Terminal(), "the later row waits for the next sweep")
}
