package forkclijournal_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

type fixture struct {
	db      database.Store
	clock   *quartz.Mock
	journal *forkclijournal.Journal
	chat    database.Chat
	msg     database.ChatMessage
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	return newFixtureStatus(t, database.ChatStatusWaiting)
}

// newFixtureStatus returns a fixture whose chat has status.
func newFixtureStatus(t *testing.T, status database.ChatStatus) fixture {
	t.Helper()
	db, _ := dbtestutil.NewDB(t)
	clock := quartz.NewMock(t)
	chat := dbgen.Chat(t, db, database.Chat{
		OrganizationID:    dbgen.Organization(t, db, database.Organization{}).ID,
		OwnerID:           dbgen.User(t, db, database.User{}).ID,
		LastModelConfigID: dbgen.ChatModelConfig(t, db, database.ChatModelConfig{}).ID,
		Status:            status,
	})
	msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	return fixture{db: db, clock: clock, journal: forkclijournal.New(db, clock, time.Minute), chat: chat, msg: msg}
}

func (f fixture) start(input string, replaySafe bool) forkclijournal.Start {
	return forkclijournal.Start{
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
		Input:      json.RawMessage(input),
		ReplaySafe: replaySafe,
		Owner:      uuid.New(),
	}
}

func completed(s forkclijournal.Start, text string) forkclitool.CallResult {
	return forkclitool.CallResult{
		Version: forkclitool.Version, RequestID: s.Key.RequestID, ToolID: s.ToolID,
		Status: forkclitool.CallCompleted, Content: []forkclitool.Content{{Type: "text", Text: text}},
	}
}

// events returns the chat's events and checks that chat_seq has no gap and
// that each call's events follow the contract's transitions.
func (f fixture) events(ctx context.Context, t *testing.T) []forkdb.ChatNestedCallEvent {
	t.Helper()
	fdb, err := forkdb.From(f.db)
	require.NoError(t, err)
	events, err := fdb.ListChatNestedCallEvents(ctx, forkdb.ListChatNestedCallEventsParams{ChatID: f.chat.ID, LimitCount: 1000})
	require.NoError(t, err)
	cursor, err := fdb.GetChatNestedCallCursor(ctx, f.chat.ID)
	require.NoError(t, err)
	require.EqualValues(t, len(events), cursor, "chat_seq has no gap")
	last := map[uuid.UUID]forkdb.ChatNestedCallEvent{}
	for i, e := range events {
		require.EqualValues(t, i+1, e.ChatSeq)
		prev, ok := last[e.RequestID]
		require.Equal(t, prev.Seq+1, e.Seq, "seq grows by one per call")
		var prevState forkclitool.EventState
		if ok {
			prevState = forkclitool.EventState(prev.State)
		}
		require.True(t, forkclitool.ValidTransition(prevState, forkclitool.EventState(e.State)), "%s after %s", e.State, prevState)
		last[e.RequestID] = e
	}
	return events
}

func (f fixture) call(ctx context.Context, t *testing.T, s forkclijournal.Start) forkdb.ChatNestedCall {
	t.Helper()
	fdb, err := forkdb.From(f.db)
	require.NoError(t, err)
	row, err := fdb.GetChatNestedCall(ctx, forkdb.GetChatNestedCallParams{RequestID: s.Key.RequestID, ChatID: s.Key.ChatID})
	require.NoError(t, err)
	return row
}

func states(events []forkdb.ChatNestedCallEvent, requestID uuid.UUID) []forkclitool.EventState {
	var out []forkclitool.EventState
	for _, e := range events {
		if e.RequestID == requestID {
			out = append(out, forkclitool.EventState(e.State))
		}
	}
	return out
}

// TestReplay proves a retry of a finished call returns the recorded result
// without a dispatch, and that the journal leaves the transcript alone.
func TestReplay(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	before, err := f.db.GetChatByID(ctx, f.chat.ID)
	require.NoError(t, err)

	s := f.start(`{"q":1}`, false)
	claim, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.Dispatch, claim.Decision)
	result := completed(s, "two templates")
	require.NoError(t, f.journal.Finish(ctx, s.Key, claim.Fence, result))
	require.NoError(t, f.journal.Finish(ctx, s.Key, claim.Fence, result), "a repeat of the outcome is accepted")
	other := completed(s, "three templates")
	require.ErrorIs(t, f.journal.Finish(ctx, s.Key, claim.Fence, other), forkclijournal.ErrConflict)

	for range 2 {
		claim, err = f.journal.Begin(ctx, s)
		require.NoError(t, err)
		require.Equal(t, forkclijournal.Replay, claim.Decision)
		require.Equal(t, result, claim.Result)
	}
	events := f.events(ctx, t)
	require.Equal(t, []forkclitool.EventState{"started", "completed"}, states(events, s.Key.RequestID))

	after, err := f.db.GetChatByID(ctx, f.chat.ID)
	require.NoError(t, err)
	require.Equal(t, before.HistoryVersion, after.HistoryVersion, "the journal does not change history_version")
	msgs, err := f.db.GetChatMessagesByChatID(ctx, database.GetChatMessagesByChatIDParams{ChatID: f.chat.ID})
	require.NoError(t, err)
	require.Len(t, msgs, 1, "the journal adds no chat message")
}

// TestBeginTx proves a claim in the caller's transaction commits with it
// and leaves nothing when the transaction rolls back.
func TestBeginTx(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	fdb, err := forkdb.From(f.db)
	require.NoError(t, err)

	fenced := xerrors.New("the generation moved")
	s := f.start(`{}`, false)
	err = forkdb.InTx(f.db, func(_ database.Store, tx forkdb.Store) error {
		claim, err := f.journal.BeginTx(ctx, tx, s)
		require.NoError(t, err)
		require.Equal(t, forkclijournal.Dispatch, claim.Decision)
		return fenced
	}, nil)
	require.ErrorIs(t, err, fenced)
	_, err = fdb.GetChatNestedCall(ctx, forkdb.GetChatNestedCallParams{RequestID: s.Key.RequestID, ChatID: s.Key.ChatID})
	require.ErrorIs(t, err, sql.ErrNoRows, "a rolled back claim leaves no row")
	require.Empty(t, states(f.events(ctx, t), s.Key.RequestID))

	var claim forkclijournal.Claim
	err = forkdb.InTx(f.db, func(_ database.Store, tx forkdb.Store) error {
		claim, err = f.journal.BeginTx(ctx, tx, s)
		return err
	}, nil)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.Dispatch, claim.Decision)
	require.Equal(t, string(forkclitool.EventStarted), f.call(ctx, t, s).State)
	require.Equal(t, []forkclitool.EventState{"started"}, states(f.events(ctx, t), s.Key.RequestID))

	_, err = f.journal.Begin(ctx, s)
	require.ErrorIs(t, err, forkclijournal.ErrBusy, "the committed claim holds its lease")
}

// TestBinding proves a request ID binds one immutable call, and that two
// identical calls with their own request IDs are two calls.
func TestBinding(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	s := f.start(`{"q":1}`, true)
	_, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	for name, change := range map[string]func(*forkclijournal.Start){
		"input":         func(s *forkclijournal.Start) { s.Input = json.RawMessage(`{"q":2}`) },
		"tool":          func(s *forkclijournal.Start) { s.ToolID = "coder:delete_workspace" },
		"provider call": func(s *forkclijournal.Start) { s.Key.ProviderCallID = "call_other" },
		"actor":         func(s *forkclijournal.Start) { s.ActorID = uuid.New() },
		"process":       func(s *forkclijournal.Start) { s.ProcessID = "proc-2" },
		"no attach":     func(s *forkclijournal.Start) { s.NoAttach = true },
	} {
		changed := s
		change(&changed)
		_, err := f.journal.Begin(ctx, changed)
		require.ErrorIs(t, err, forkclijournal.ErrBindingMismatch, name)
	}

	twin := s
	twin.Key.RequestID = uuid.New()
	claim, err := f.journal.Begin(ctx, twin)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.Dispatch, claim.Decision, "an identical call is a new call")

	user := dbgen.ChatMessage(t, f.db, database.ChatMessage{ChatID: f.chat.ID, Role: database.ChatMessageRoleUser})
	wrong := f.start(`{}`, true)
	wrong.Key.AssistantMessageID = user.ID
	_, err = f.journal.Begin(ctx, wrong)
	require.ErrorIs(t, err, forkclijournal.ErrNotFound)
	require.Equal(t, forkclitool.ErrorInvalidInput, forkclijournal.CallError(err).Code)
}

// TestCallDigest proves a call without --no-attach keeps the digest it had
// before the flag counted, so rows written before it still bind, and that
// --no-attach makes another call.
func TestCallDigest(t *testing.T) {
	t.Parallel()
	id, input := uuid.New(), json.RawMessage(`{"path":"/a"}`)
	require.Equal(t, forkclijournal.InputDigest(id, input), forkclijournal.CallDigest(id, input, false))
	require.NotEqual(t, forkclijournal.InputDigest(id, input), forkclijournal.CallDigest(id, input, true))

	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	s := f.start(`{"q":1}`, true)
	_, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.InputDigest(s.Key.RequestID, s.Input), f.call(ctx, t, s).InputDigest)
	noAttach := f.start(`{"q":1}`, true)
	noAttach.NoAttach = true
	_, err = f.journal.Begin(ctx, noAttach)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.CallDigest(noAttach.Key.RequestID, noAttach.Input, true), f.call(ctx, t, noAttach).InputDigest)
}

// TestUserResult proves the journal row keeps the user result for the UI,
// that a replay never carries it, that it counts in the outcome digest, and
// that it is the first thing dropped over the storage cap.
func TestUserResult(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	userResult := func(row forkdb.ChatNestedCall) json.RawMessage {
		var kept struct {
			UserResult json.RawMessage `json:"user_result"`
		}
		require.NoError(t, json.Unmarshal(row.Result.RawMessage, &kept))
		return kept.UserResult
	}
	snapshot := func(s forkclijournal.Start) forkclijournal.Call {
		_, calls, _, err := f.journal.Snapshot(ctx, f.chat.ID, forkclijournal.Page{}, forkclijournal.MaxSnapshotLimit)
		require.NoError(t, err)
		for _, c := range calls {
			if c.Key.RequestID == s.Key.RequestID {
				return c
			}
		}
		t.Fatalf("call %s is not in the snapshot", s.Key.RequestID)
		return forkclijournal.Call{}
	}

	s := f.start(`{}`, true)
	claim, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	result := completed(s, "ok")
	ui := json.RawMessage(`{"transcript":"user-only-7f3a"}`)
	require.NoError(t, f.journal.FinishWithUserResult(ctx, s.Key, claim.Fence, result, ui))
	require.NoError(t, f.journal.FinishWithUserResult(ctx, s.Key, claim.Fence, result, ui), "a repeat of the outcome is accepted")
	require.ErrorIs(t, f.journal.FinishWithUserResult(ctx, s.Key, claim.Fence, result, json.RawMessage(`{"transcript":"other"}`)), forkclijournal.ErrConflict)
	require.ErrorIs(t, f.journal.Finish(ctx, s.Key, claim.Fence, result), forkclijournal.ErrConflict, "the user result is part of the outcome")

	require.JSONEq(t, string(ui), string(userResult(f.call(ctx, t, s))))
	require.JSONEq(t, string(ui), string(snapshot(s).UserResult))
	events, _, err := f.journal.Events(ctx, f.chat.ID, 0, 100)
	require.NoError(t, err)
	var carried *forkclijournal.Call
	for _, e := range events {
		if e.Call != nil && e.Call.Key.RequestID == s.Key.RequestID {
			carried = e.Call
		}
	}
	require.NotNil(t, carried, "the last event of the call carries it")
	require.JSONEq(t, string(ui), string(carried.UserResult), "an event call holds what a snapshot holds")
	replay, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.Replay, replay.Decision)
	require.Equal(t, result, replay.Result)
	encoded, err := json.Marshal(replay.Result)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "user-only-7f3a", "a replay never carries the user result")

	// Over the cap the user result goes and the content stays.
	big := f.start(`{}`, true)
	claim, err = f.journal.Begin(ctx, big)
	require.NoError(t, err)
	bigUI, err := json.Marshal(map[string]string{"transcript": strings.Repeat("u", 300<<10)})
	require.NoError(t, err)
	bigResult := completed(big, "kept")
	require.NoError(t, f.journal.FinishWithUserResult(ctx, big.Key, claim.Fence, bigResult, bigUI))
	row := f.call(ctx, t, big)
	require.Nil(t, userResult(row))
	require.Nil(t, snapshot(big).UserResult)
	var stored forkclitool.CallResult
	require.NoError(t, json.Unmarshal(row.Result.RawMessage, &stored))
	require.Equal(t, bigResult.Content, stored.Content)
	require.Empty(t, stored.Notices)
}

// TestTakeover proves a live lease makes a retry busy, that a replay safe
// call is dispatched again after its owner is lost, and that the lost
// owner's late result is fenced out.
func TestTakeover(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	s := f.start(`{"q":1}`, true)
	first, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	_, err = f.journal.Begin(ctx, s)
	require.ErrorIs(t, err, forkclijournal.ErrBusy)
	require.True(t, forkclijournal.CallError(err).Retryable)

	f.clock.Advance(30 * time.Second)
	require.NoError(t, f.journal.Renew(ctx, s.Key, first.Fence))
	f.clock.Advance(45 * time.Second)
	_, err = f.journal.Begin(ctx, s)
	require.ErrorIs(t, err, forkclijournal.ErrBusy, "a renewed lease holds")

	f.clock.Advance(time.Minute)
	second, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.Dispatch, second.Decision)
	require.Equal(t, first.Fence+1, second.Fence)

	require.ErrorIs(t, f.journal.Finish(ctx, s.Key, first.Fence, completed(s, "late")), forkclijournal.ErrFenced)
	require.ErrorIs(t, f.journal.Renew(ctx, s.Key, first.Fence), forkclijournal.ErrFenced)
	require.NoError(t, f.journal.Finish(ctx, s.Key, second.Fence, completed(s, "new owner")))
	claim, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	require.Equal(t, "new owner", claim.Result.Content[0].Text)
}

// TestRelease proves the next claim takes over a released call at once and
// runs it again under a new fence, with no event for the release. A
// release under a lost fence, or of a finished call, changes nothing.
func TestRelease(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	s := f.start(`{"q":1}`, true)
	first, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	require.ErrorIs(t, f.journal.Release(ctx, s.Key, first.Fence+1), forkclijournal.ErrFenced)
	_, err = f.journal.Begin(ctx, s)
	require.ErrorIs(t, err, forkclijournal.ErrBusy, "a release under a lost fence keeps the lease")

	require.NoError(t, f.journal.Release(ctx, s.Key, first.Fence))
	row := f.call(ctx, t, s)
	require.Equal(t, string(forkclitool.EventStarted), row.State)
	require.Equal(t, first.Fence, row.Fence)
	require.False(t, row.LeaseExpiresAt.Time.After(f.clock.Now()))
	second, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.Dispatch, second.Decision)
	require.Equal(t, first.Fence+1, second.Fence)
	require.ErrorIs(t, f.journal.Release(ctx, s.Key, first.Fence), forkclijournal.ErrFenced)

	require.NoError(t, f.journal.Finish(ctx, s.Key, second.Fence, completed(s, "again")))
	require.ErrorIs(t, f.journal.Release(ctx, s.Key, second.Fence), forkclijournal.ErrFenced)
	require.Equal(t, string(forkclitool.EventCompleted), f.call(ctx, t, s).State)
	require.Equal(t, []forkclitool.EventState{"started", "completed"}, states(f.events(ctx, t), s.Key.RequestID))
}

// TestLostEffect proves a lost call that is not replay safe ends uncertain
// and never runs again.
func TestLostEffect(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	unsafe := f.start(`{"name":"ws"}`, false)
	first, err := f.journal.Begin(ctx, unsafe)
	require.NoError(t, err)
	// The worker crashes after the effect and before the result.
	f.clock.Advance(2 * time.Minute)
	for range 2 {
		claim, err := f.journal.Begin(ctx, unsafe)
		require.NoError(t, err)
		require.Equal(t, forkclijournal.Replay, claim.Decision, "an uncertain call never runs again")
		require.Equal(t, forkclitool.CallUncertain, claim.Result.Status)
		require.False(t, claim.Result.Error.Retryable)
	}
	require.ErrorIs(t, f.journal.Finish(ctx, unsafe.Key, first.Fence, completed(unsafe, "late")), forkclijournal.ErrFenced)

	events := f.events(ctx, t)
	require.Equal(t, []forkclitool.EventState{"started", "uncertain"}, states(events, unsafe.Key.RequestID))
}

// TestDeny proves a call refused before it started is recorded once.
func TestDeny(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	s := f.start(`{}`, false)
	cerr := forkclitool.NewError(forkclitool.ErrorDenied, "plan mode")
	result, err := f.journal.Deny(ctx, s, cerr)
	require.NoError(t, err)
	require.Equal(t, forkclitool.CallDenied, result.Status)
	again, err := f.journal.Deny(ctx, s, cerr)
	require.NoError(t, err)
	require.Equal(t, result, again)
	claim, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.Replay, claim.Decision)
	events := f.events(ctx, t)
	require.Equal(t, []forkclitool.EventState{"denied"}, states(events, s.Key.RequestID))
	var cerrGot forkclitool.Error
	require.NoError(t, json.Unmarshal(events[0].Error.RawMessage, &cerrGot))
	require.Equal(t, forkclitool.ErrorDenied, cerrGot.Code)
}

// TestRedaction proves stored payloads drop secrets and stay bounded, while
// the digest of the raw input still binds a retry.
func TestRedaction(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	s := f.start(`{"name":"ws","api_key":"sk-secret"}`, true)
	claim, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	result := completed(s, strings.Repeat("x", 300<<10))
	result.Content = append(result.Content, forkclitool.Content{Type: "json", JSON: json.RawMessage(`{"token":"t-secret"}`)})
	result.Error = forkclitool.NewError(forkclitool.ErrorToolFailed, strings.Repeat("e", 4<<10))
	require.NoError(t, f.journal.Finish(ctx, s.Key, claim.Fence, result))

	_, err = f.journal.Begin(ctx, s)
	require.NoError(t, err, "the raw input still binds the retry")
	row := f.call(ctx, t, s)
	require.NotContains(t, string(row.Input.RawMessage), "sk-secret")
	require.Contains(t, string(row.Input.RawMessage), `"name"`)
	var stored forkclitool.CallResult
	require.NoError(t, json.Unmarshal(row.Result.RawMessage, &stored))
	require.Empty(t, stored.Content, "an oversized result keeps only its status")
	require.Contains(t, stored.Notices[0], "not stored")
	require.Len(t, stored.Error.Message, 1<<10)

	small := f.start(`{}`, true)
	claim, err = f.journal.Begin(ctx, small)
	require.NoError(t, err)
	secret := completed(small, "ok")
	secret.Content = append(secret.Content, forkclitool.Content{Type: "json", JSON: json.RawMessage(`{"token":"t-secret"}`)})
	require.NoError(t, f.journal.Finish(ctx, small.Key, claim.Fence, secret))
	claim, err = f.journal.Begin(ctx, small)
	require.NoError(t, err)
	encoded, err := json.Marshal(claim.Result)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "t-secret")
}

// TestPurgedReplay proves a retry after the payload purge replays the
// recorded outcome, a failure as a failure, without a dispatch and without
// the purged content.
func TestPurgedReplay(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	ok := f.start(`{"q":"sensitive-input"}`, false)
	claim, err := f.journal.Begin(ctx, ok)
	require.NoError(t, err)
	require.NoError(t, f.journal.Finish(ctx, ok.Key, claim.Fence, completed(ok, "sensitive-output")))

	failed := f.start(`{"q":"sensitive-input"}`, false)
	claim, err = f.journal.Begin(ctx, failed)
	require.NoError(t, err)
	failure := forkclitool.CallResult{
		Version: forkclitool.Version, RequestID: failed.Key.RequestID, ToolID: failed.ToolID,
		Status: forkclitool.CallError, Error: forkclitool.NewError(forkclitool.ErrorToolFailed, "sensitive-error"),
	}
	require.NoError(t, f.journal.Finish(ctx, failed.Key, claim.Fence, failure))
	before := f.events(ctx, t)

	fdb, err := forkdb.From(f.db)
	require.NoError(t, err)
	purged, err := fdb.PurgeChatNestedCallPayloads(ctx, forkdb.PurgeChatNestedCallPayloadsParams{
		Before: f.clock.Now().Add(time.Hour), LimitCount: 10,
	})
	require.NoError(t, err)
	require.EqualValues(t, 2, purged)

	for _, tc := range []struct {
		start  forkclijournal.Start
		status forkclitool.CallStatus
	}{{ok, forkclitool.CallCompleted}, {failed, forkclitool.CallError}} {
		for range 2 {
			claim, err := f.journal.Begin(ctx, tc.start)
			require.NoError(t, err)
			require.Equal(t, forkclijournal.Replay, claim.Decision, "a purged call never runs again")
			require.Equal(t, tc.status, claim.Result.Status)
			require.Equal(t, tc.start.Key.RequestID, claim.Result.RequestID)
			require.Equal(t, forkclitool.Version, claim.Result.Version)
			if tc.status == forkclitool.CallError {
				require.NotNil(t, claim.Result.Error)
				require.Equal(t, forkclitool.ErrorToolFailed, claim.Result.Error.Code)
			} else {
				require.Nil(t, claim.Result.Error)
			}
			encoded, err := json.Marshal(claim.Result)
			require.NoError(t, err)
			require.NotContains(t, string(encoded), "sensitive")
		}
		row := f.call(ctx, t, tc.start)
		require.False(t, row.Input.Valid)
		require.NotContains(t, string(row.Result.RawMessage), "sensitive")
	}
	after := f.events(ctx, t)
	require.Len(t, after, len(before), "a replay appends no event")
	for _, e := range after {
		require.NotContains(t, string(e.Error.RawMessage), "sensitive")
	}

	// A kept status that is not a known outcome replays as uncertain, never
	// as a success.
	row := f.call(ctx, t, ok)
	_, err = fdb.UpdateChatNestedCall(ctx, forkdb.UpdateChatNestedCallParams{
		State: row.State, Associations: row.Associations,
		Result:       pqtype.NullRawMessage{RawMessage: json.RawMessage(`{"status":"bogus"}`), Valid: true},
		ResultDigest: row.ResultDigest, NewFence: row.Fence, LeaseOwner: row.LeaseOwner,
		LeaseExpiresAt: row.LeaseExpiresAt, LastSeq: row.LastSeq, Deliveries: row.Deliveries,
		FinishedAt: row.FinishedAt, Now: f.clock.Now(), RequestID: row.RequestID, ChatID: row.ChatID, Fence: row.Fence,
	})
	require.NoError(t, err)
	claim, err = f.journal.Begin(ctx, ok)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.Replay, claim.Decision)
	require.Equal(t, forkclitool.CallUncertain, claim.Result.Status)
	require.Equal(t, forkclitool.ErrorUncertain, claim.Result.Error.Code)
}

// TestConcurrent proves concurrent calls of one chat get distinct, ordered
// chat_seq values, and that a request ID sent twice at once runs once.
func TestConcurrent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	const scripts = 8
	var wg sync.WaitGroup
	dup := f.start(`{}`, true)
	decisions := make(chan error, scripts)
	for i := range scripts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := f.start(`{}`, true)
			if i%2 == 0 {
				s = dup
			}
			claim, err := f.journal.Begin(ctx, s)
			if err == nil {
				err = f.journal.Finish(ctx, s.Key, claim.Fence, completed(s, "ok"))
			}
			if s.Key.RequestID == dup.Key.RequestID {
				decisions <- err
			} else {
				assert.NoError(t, err)
			}
		}()
	}
	wg.Wait()
	close(decisions)
	ran := 0
	for err := range decisions {
		if err == nil {
			ran++
			continue
		}
		require.ErrorIs(t, err, forkclijournal.ErrBusy)
	}
	require.GreaterOrEqual(t, ran, 1)
	events := f.events(ctx, t)
	require.Equal(t, []forkclitool.EventState{"started", "completed"}, states(events, dup.Key.RequestID), "the duplicate ran once")
}
