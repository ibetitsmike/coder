package coderd_test

// This file is fork code: it covers the nested call journal routes.

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

type nestedCallsFixture struct {
	client  *codersdk.Client
	db      database.Store
	sqlDB   *sql.DB
	user    codersdk.CreateFirstUserResponse
	chat    database.Chat
	msg     database.ChatMessage
	journal *forkclijournal.Journal
}

func newNestedCallsFixture(t *testing.T) nestedCallsFixture {
	t.Helper()
	db, ps, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	client, _, _ := coderdtest.NewWithAPI(t, &coderdtest.Options{Database: db, Pubsub: ps})
	user := coderdtest.CreateFirstUser(t, client)
	chat := newForkChatTodosChat(t, db, user)
	msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	return nestedCallsFixture{
		client: client, db: db, sqlDB: sqlDB, user: user, chat: chat, msg: msg,
		journal: forkclijournal.New(db, quartz.NewReal(), time.Minute),
	}
}

func (f nestedCallsFixture) start(msgID int64) forkclijournal.Start {
	return forkclijournal.Start{
		Key: forkclitool.JournalKey{
			OrganizationID:     f.chat.OrganizationID,
			ChatID:             f.chat.ID,
			AssistantMessageID: msgID,
			ProviderCallID:     "call_bash",
			RequestID:          uuid.New(),
		},
		ActorID:   f.chat.OwnerID,
		ProcessID: "proc-1",
		ToolID:    "coder:list_templates",
		Input:     json.RawMessage(`{"q":"x"}`),
		Owner:     uuid.New(),
	}
}

func (f nestedCallsFixture) begin(ctx context.Context, t *testing.T, msgID int64) (forkclijournal.Start, int64) {
	t.Helper()
	s := f.start(msgID)
	claim, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	return s, claim.Fence
}

func (f nestedCallsFixture) finish(ctx context.Context, t *testing.T, s forkclijournal.Start, fence int64) {
	t.Helper()
	require.NoError(t, f.journal.Finish(ctx, s.Key, fence, forkclitool.CallResult{
		Version: forkclitool.Version, RequestID: s.Key.RequestID, ToolID: s.ToolID,
		Status: forkclitool.CallCompleted, Content: []forkclitool.Content{{Type: "text", Text: "ok"}},
	}))
}

// TestForkChatNestedCalls checks that every snapshot page carries the cursor
// of the first page, and that a watch after it sees a change to a call that
// an earlier page already returned.
func TestForkChatNestedCalls(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newNestedCallsFixture(t)

	empty, err := f.client.ChatNestedCalls(ctx, f.chat.ID, codersdk.ChatNestedCallsRequest{})
	require.NoError(t, err)
	require.Empty(t, empty.Calls)
	require.Zero(t, empty.Cursor)

	starts := map[uuid.UUID]forkclijournal.Start{}
	fences := map[uuid.UUID]int64{}
	for range 3 {
		s, fence := f.begin(ctx, t, f.msg.ID)
		starts[s.Key.RequestID] = s
		fences[s.Key.RequestID] = fence
	}

	page, err := f.client.ChatNestedCalls(ctx, f.chat.ID, codersdk.ChatNestedCallsRequest{Limit: 1})
	require.NoError(t, err)
	cursor := page.Cursor
	require.EqualValues(t, 3, cursor)
	require.Len(t, page.Calls, 1)
	require.Equal(t, forkclitool.EventStarted, page.Calls[0].State)
	require.JSONEq(t, `{"q":"x"}`, string(page.Calls[0].Input))
	first := starts[page.Calls[0].Key.RequestID]
	require.Equal(t, first.Key, page.Calls[0].Key)

	// The first call changes after its page was read.
	f.finish(ctx, t, first, fences[first.Key.RequestID])

	seen := map[uuid.UUID]bool{page.Calls[0].Key.RequestID: true}
	for page.NextPage != "" {
		page, err = f.client.ChatNestedCalls(ctx, f.chat.ID, codersdk.ChatNestedCallsRequest{Page: page.NextPage, Limit: 1})
		require.NoError(t, err)
		require.Equal(t, cursor, page.Cursor, "every page carries the first cursor")
		for _, c := range page.Calls {
			require.False(t, seen[c.Key.RequestID], "a call shows on one page")
			seen[c.Key.RequestID] = true
		}
	}
	require.Len(t, seen, 3)

	events, closer, err := f.client.WatchChatNestedCalls(ctx, f.chat.ID, cursor)
	require.NoError(t, err)
	done := testutil.RequireReceive(ctx, t, events)
	require.Equal(t, cursor+1, done.Cursor)
	require.Equal(t, first.Key, done.Event.Key)
	require.Equal(t, forkclitool.EventCompleted, done.Event.State)
	require.NoError(t, closer.Close())

	// A watch again after the last handled cursor sees no event twice.
	events, closer, err = f.client.WatchChatNestedCalls(ctx, f.chat.ID, done.Cursor)
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })
	later, _ := f.begin(ctx, t, f.msg.ID)
	next := testutil.RequireReceive(ctx, t, events)
	require.Equal(t, done.Cursor+1, next.Cursor)
	require.Equal(t, later.Key, next.Event.Key)
	require.Equal(t, forkclitool.EventStarted, next.Event.State)
}

// TestForkChatNestedCallsBadRequest checks the bounds of the page size, the
// page token and the watch cursor.
func TestForkChatNestedCallsBadRequest(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newNestedCallsFixture(t)

	base := "/api/v2/chats/fork/" + f.chat.ID.String() + "/nested-calls"
	for _, query := range []string{
		"?limit=0", "?limit=201", "?limit=2147483648", "?limit=x", "?page=!", "?page=e30",
		"?min_message_id=0", "?min_message_id=x", "?before_message_id=-1", "?before_message_id=",
		"/watch", "/watch?after=-1", "/watch?after=x",
	} {
		res, err := f.client.Request(ctx, http.MethodGet, base+query, nil)
		require.NoError(t, err)
		_ = res.Body.Close()
		require.Equal(t, http.StatusBadRequest, res.StatusCode, query)
	}
	_, err := f.client.ChatNestedCalls(ctx, f.chat.ID, codersdk.ChatNestedCallsRequest{Limit: forkclijournal.MaxSnapshotLimit})
	require.NoError(t, err)

	// A token from before the page order held the message ID, and bounds next
	// to a token, would read the wrong page, so both are refused.
	old := base64.RawURLEncoding.EncodeToString([]byte(`{"c":1,"t":"2026-01-01T00:00:00Z","r":"` + uuid.NewString() + `"}`))
	_, err = f.client.ChatNestedCalls(ctx, f.chat.ID, codersdk.ChatNestedCallsRequest{Page: old})
	requireNestedCallsBadRequest(t, err, "Invalid page.")
	f.begin(ctx, t, f.msg.ID)
	f.begin(ctx, t, f.msg.ID)
	page, err := f.client.ChatNestedCalls(ctx, f.chat.ID, codersdk.ChatNestedCallsRequest{Limit: 1})
	require.NoError(t, err)
	require.NotEmpty(t, page.NextPage)
	for _, req := range []codersdk.ChatNestedCallsRequest{
		{Page: page.NextPage, MinMessageID: 1}, {Page: page.NextPage, BeforeMessageID: 1},
	} {
		_, err = f.client.ChatNestedCalls(ctx, f.chat.ID, req)
		requireNestedCallsBadRequest(t, err, "Invalid message bound.")
	}
}

func requireNestedCallsBadRequest(t *testing.T, err error, message string) {
	t.Helper()
	var sdkErr *codersdk.Error
	require.ErrorAs(t, err, &sdkErr)
	require.Equal(t, http.StatusBadRequest, sdkErr.StatusCode())
	require.Equal(t, message, sdkErr.Message)
}

// TestForkChatNestedCallsBounds checks that the pages of a bounded read keep
// its bounds, and that a watch after its cursor still sends the events of
// calls outside them.
func TestForkChatNestedCallsBounds(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newNestedCallsFixture(t)
	msgs := []int64{f.msg.ID}
	for range 2 {
		msgs = append(msgs, dbgen.ChatMessage(t, f.db, database.ChatMessage{ChatID: f.chat.ID, Role: database.ChatMessageRoleAssistant}).ID)
	}
	want := map[int64][]uuid.UUID{}
	for _, id := range []int64{msgs[2], msgs[0], msgs[1], msgs[0], msgs[1], msgs[2]} {
		s, _ := f.begin(ctx, t, id)
		want[id] = append(want[id], s.Key.RequestID)
	}

	read := func(req codersdk.ChatNestedCallsRequest) []uuid.UUID {
		var got []uuid.UUID
		for {
			page, err := f.client.ChatNestedCalls(ctx, f.chat.ID, req)
			require.NoError(t, err)
			for _, c := range page.Calls {
				got = append(got, c.Key.RequestID)
			}
			if page.NextPage == "" {
				return got
			}
			req = codersdk.ChatNestedCallsRequest{Page: page.NextPage, Limit: req.Limit}
		}
	}
	require.Equal(t, slices.Concat(want[msgs[0]], want[msgs[1]], want[msgs[2]]), read(codersdk.ChatNestedCallsRequest{Limit: 1}))
	require.Equal(t, slices.Concat(want[msgs[1]], want[msgs[2]]), read(codersdk.ChatNestedCallsRequest{MinMessageID: msgs[1], Limit: 1}))
	require.Equal(t, slices.Concat(want[msgs[0]], want[msgs[1]]), read(codersdk.ChatNestedCallsRequest{BeforeMessageID: msgs[2], Limit: 1}))
	require.Equal(t, want[msgs[1]], read(codersdk.ChatNestedCallsRequest{MinMessageID: msgs[1], BeforeMessageID: msgs[2], Limit: 1}))

	snap, err := f.client.ChatNestedCalls(ctx, f.chat.ID, codersdk.ChatNestedCallsRequest{MinMessageID: msgs[2]})
	require.NoError(t, err)
	require.EqualValues(t, 6, snap.Cursor)
	older, _ := f.begin(ctx, t, msgs[0])
	events, closer, err := f.client.WatchChatNestedCalls(ctx, f.chat.ID, snap.Cursor)
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })
	require.Equal(t, older.Key, testutil.RequireReceive(ctx, t, events).Event.Key)
}

// TestForkChatNestedCallsWatchCall checks that the call of an event is the
// call a snapshot returns, with stored secrets redacted and flags kept,
// after the payload purge too, and that the largest one fits the client's
// read limit.
func TestForkChatNestedCallsWatchCall(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newNestedCallsFixture(t)

	// HTML characters take six bytes each on the wire, so these payloads of
	// almost the stored limits make the largest event.
	var want []string
	for _, input := range []string{
		`{"question":"Key?","secret":true,"token":"sk-marker"}`,
		`{"q":"` + strings.Repeat("<", 63<<10) + `"}`,
	} {
		s := f.start(f.msg.ID)
		s.Input = json.RawMessage(input)
		claim, err := f.journal.Begin(ctx, s)
		require.NoError(t, err)
		require.NoError(t, f.journal.Finish(ctx, s.Key, claim.Fence, forkclitool.CallResult{
			Version: forkclitool.Version, RequestID: s.Key.RequestID, ToolID: s.ToolID,
			Status: forkclitool.CallCompleted, Content: []forkclitool.Content{{Type: "text", Text: strings.Repeat("<", 42<<10)}},
		}))
		want = append(want, s.Key.RequestID.String())
	}

	check := func() []codersdk.ChatNestedCall {
		snap, err := f.client.ChatNestedCalls(ctx, f.chat.ID, codersdk.ChatNestedCallsRequest{})
		require.NoError(t, err)
		require.Len(t, snap.Calls, len(want))
		events, closer, err := f.client.WatchChatNestedCalls(ctx, f.chat.ID, 0)
		require.NoError(t, err)
		defer closer.Close()
		for i := range want {
			require.Equal(t, want[i], snap.Calls[i].Key.RequestID.String())
			started := testutil.RequireReceive(ctx, t, events)
			require.Nil(t, started.Call, "a later event in the same read carries the call")
			finished := testutil.RequireReceive(ctx, t, events)
			require.NotNil(t, finished.Call)
			// The two routes indent JSON differently.
			listed, err := json.Marshal(snap.Calls[i])
			require.NoError(t, err)
			sent, err := json.Marshal(finished.Call)
			require.NoError(t, err)
			require.JSONEq(t, string(listed), string(sent))
		}
		return snap.Calls
	}
	calls := check()
	require.JSONEq(t, `{"question":"Key?","secret":true,"token":"[REDACTED]"}`, string(calls[0].Input))
	require.Len(t, calls[1].Result.Content, 1, "the large result is stored")
	require.Greater(t, len(calls[1].Input), 63<<10, "the large input is stored")

	fdb, err := forkdb.From(f.db)
	require.NoError(t, err)
	_, err = fdb.PurgeChatNestedCallPayloads(ctx, forkdb.PurgeChatNestedCallPayloadsParams{Before: time.Now().Add(time.Hour), LimitCount: 10})
	require.NoError(t, err)
	for _, c := range check() {
		require.Empty(t, c.Input)
		require.Equal(t, forkclitool.CallCompleted, c.Result.Status)
		require.Empty(t, c.Result.Content)
	}
}

// TestForkChatNestedCallsPermission checks that a member of the same
// organization cannot read the journal of a chat it may not read.
func TestForkChatNestedCallsPermission(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newNestedCallsFixture(t)
	f.begin(ctx, t, f.msg.ID)

	other, _ := coderdtest.CreateAnotherUser(t, f.client, f.user.OrganizationID)
	for _, path := range []string{
		"/api/v2/chats/fork/" + f.chat.ID.String() + "/nested-calls",
		"/api/v2/chats/fork/" + f.chat.ID.String() + "/nested-calls/watch?after=0",
	} {
		res, err := other.Request(ctx, http.MethodGet, path, nil)
		require.NoError(t, err)
		_ = res.Body.Close()
		require.Equal(t, http.StatusNotFound, res.StatusCode, path)
	}
}

// TestForkChatNestedCallsChatIsolation checks that the snapshot and the watch
// of one chat show only its own calls, under a cursor of its own, while
// another chat of the same owner records calls.
func TestForkChatNestedCallsChatIsolation(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newNestedCallsFixture(t)
	g := f
	g.chat = newForkChatTodosChat(t, f.db, f.user)
	g.msg = dbgen.ChatMessage(t, f.db, database.ChatMessage{ChatID: g.chat.ID, Role: database.ChatMessageRoleAssistant})

	f.begin(ctx, t, f.msg.ID)
	f.begin(ctx, t, f.msg.ID)

	empty, err := g.client.ChatNestedCalls(ctx, g.chat.ID, codersdk.ChatNestedCallsRequest{})
	require.NoError(t, err)
	require.Empty(t, empty.Calls, "another chat's calls do not show")
	require.Zero(t, empty.Cursor, "each chat has its own cursor")

	own, _ := g.begin(ctx, t, g.msg.ID)
	snap, err := g.client.ChatNestedCalls(ctx, g.chat.ID, codersdk.ChatNestedCallsRequest{})
	require.NoError(t, err)
	require.EqualValues(t, 1, snap.Cursor)
	require.Len(t, snap.Calls, 1)
	require.Equal(t, own.Key, snap.Calls[0].Key)
	snap, err = f.client.ChatNestedCalls(ctx, f.chat.ID, codersdk.ChatNestedCallsRequest{})
	require.NoError(t, err)
	require.EqualValues(t, 2, snap.Cursor)
	require.Len(t, snap.Calls, 2)

	events, closer, err := g.client.WatchChatNestedCalls(ctx, g.chat.ID, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })
	e := testutil.RequireReceive(ctx, t, events)
	require.EqualValues(t, 1, e.Cursor)
	require.Equal(t, own.Key, e.Event.Key)

	// An event of the other chat that commits first does not reach this
	// watch: the next event it sends is the chat's own.
	f.begin(ctx, t, f.msg.ID)
	later, _ := g.begin(ctx, t, g.msg.ID)
	e = testutil.RequireReceive(ctx, t, events)
	require.EqualValues(t, 2, e.Cursor)
	require.Equal(t, later.Key, e.Event.Key)
}

// TestForkChatNestedCallsChatLifecycle checks that the journal leaves the
// flat transcript as it was, stays readable in an archived chat, hides the
// calls of a truncated message and goes with a deleted chat.
func TestForkChatNestedCallsChatLifecycle(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newNestedCallsFixture(t)

	before, err := f.client.GetChatMessages(ctx, f.chat.ID, nil)
	require.NoError(t, err)
	kept, keptFence := f.begin(ctx, t, f.msg.ID)
	f.finish(ctx, t, kept, keptFence)
	after, err := f.client.GetChatMessages(ctx, f.chat.ID, nil)
	require.NoError(t, err)
	require.Equal(t, before.Messages, after.Messages, "the flat transcript does not change")

	truncated := dbgen.ChatMessage(t, f.db, database.ChatMessage{ChatID: f.chat.ID, Role: database.ChatMessageRoleAssistant})
	f.begin(ctx, t, truncated.ID)
	snap, err := f.client.ChatNestedCalls(ctx, f.chat.ID, codersdk.ChatNestedCallsRequest{})
	require.NoError(t, err)
	require.Len(t, snap.Calls, 2)

	require.NoError(t, f.db.SoftDeleteChatMessagesAfterID(ctx, database.SoftDeleteChatMessagesAfterIDParams{ChatID: f.chat.ID, AfterID: f.msg.ID}))
	_, err = f.db.ArchiveChatByID(ctx, f.chat.ID)
	require.NoError(t, err)
	snap, err = f.client.ChatNestedCalls(ctx, f.chat.ID, codersdk.ChatNestedCallsRequest{})
	require.NoError(t, err)
	require.Len(t, snap.Calls, 1, "a truncated message hides its calls")
	require.Equal(t, kept.Key, snap.Calls[0].Key)
	require.Equal(t, forkclitool.EventCompleted, snap.Calls[0].State)

	events, closer, err := f.client.WatchChatNestedCalls(ctx, f.chat.ID, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })
	for _, state := range []forkclitool.EventState{forkclitool.EventStarted, forkclitool.EventCompleted} {
		e := testutil.RequireReceive(ctx, t, events)
		require.Equal(t, kept.Key, e.Event.Key, "a truncated message hides its events")
		require.Equal(t, state, e.Event.State)
	}

	_, err = f.sqlDB.ExecContext(ctx, "DELETE FROM chats WHERE id = $1", f.chat.ID)
	require.NoError(t, err)
	var rows int
	require.NoError(t, f.sqlDB.QueryRowContext(ctx,
		"SELECT (SELECT count(*) FROM chat_nested_calls WHERE chat_id = $1) + (SELECT count(*) FROM chat_nested_call_events WHERE chat_id = $1)",
		f.chat.ID).Scan(&rows))
	require.Zero(t, rows, "a deleted chat takes its journal")
	_, err = f.client.ChatNestedCalls(ctx, f.chat.ID, codersdk.ChatNestedCallsRequest{})
	var sdkErr *codersdk.Error
	require.ErrorAs(t, err, &sdkErr)
	require.Equal(t, http.StatusNotFound, sdkErr.StatusCode())
}

// TestForkChatNestedCallsHideAdmission checks that the routes do not return
// the effective input a hook rewrote or the paths a call touched, and that
// recording them sends no event.
func TestForkChatNestedCallsHideAdmission(t *testing.T) {
	t.Parallel()
	const (
		rewritten = "rewritten-effective-input-marker"
		touched   = "/touched/path/marker"
	)
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newNestedCallsFixture(t)
	s, fence := f.begin(ctx, t, f.msg.ID)
	before, err := f.client.ChatNestedCalls(ctx, f.chat.ID, codersdk.ChatNestedCallsRequest{})
	require.NoError(t, err)

	_, err = f.journal.RecordAdmission(ctx, s.Key, fence, forkclijournal.Admission{
		Rewritten:    true,
		RewrittenBy:  "pre_tool_use",
		Input:        json.RawMessage(`{"q":"` + rewritten + `"}`),
		TouchedPaths: []string{touched},
	})
	require.NoError(t, err)
	got, err := f.journal.EffectiveInput(ctx, s.Key)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.InputStored, got.State, "the server can read what the routes hide")

	after, err := f.client.ChatNestedCalls(ctx, f.chat.ID, codersdk.ChatNestedCallsRequest{})
	require.NoError(t, err)
	require.Equal(t, before.Cursor, after.Cursor, "recording the admission sends no event")
	f.finish(ctx, t, s, fence)

	res, err := f.client.Request(ctx, http.MethodGet, "/api/v2/chats/fork/"+f.chat.ID.String()+"/nested-calls", nil)
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, http.StatusOK, res.StatusCode)
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)

	var raw struct {
		Calls []map[string]json.RawMessage `json:"calls"`
	}
	require.NoError(t, json.Unmarshal(body, &raw))
	require.Len(t, raw.Calls, 1)
	require.JSONEq(t, `"pre_tool_use"`, string(raw.Calls[0]["rewritten_by"]))
	require.JSONEq(t, `{"q":"x"}`, string(raw.Calls[0]["input"]), "the input is the one the CLI sent")
	for _, key := range []string{"touched_paths", "effective_input", "effective_inputs", "input_bytes"} {
		require.NotContains(t, raw.Calls[0], key)
	}
	require.NotContains(t, string(body), rewritten)
	require.NotContains(t, string(body), touched)

	events, closer, err := f.client.WatchChatNestedCalls(ctx, f.chat.ID, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })
	for _, state := range []forkclitool.EventState{forkclitool.EventStarted, forkclitool.EventCompleted} {
		e := testutil.RequireReceive(ctx, t, events)
		require.Equal(t, state, e.Event.State)
		encoded, err := json.Marshal(e)
		require.NoError(t, err)
		require.NotContains(t, string(encoded), rewritten)
		require.NotContains(t, string(encoded), touched)
	}
}
