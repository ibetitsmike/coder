package forkdb_test

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/testutil"
)

func TestFireChatProcessWatches(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitShort)

	chat := wakeupTestChat(t, db)
	wakeup := insertEventsWakeup(ctx, t, fdb, chat)
	agentID, otherAgentID := uuid.New(), uuid.New()
	insertWatch := func(ordinal int32, agentID uuid.UUID, processID, spec string) forkdb.ChatWakeupWatch {
		t.Helper()
		watch, err := fdb.InsertChatWakeupWatch(ctx, forkdb.InsertChatWakeupWatchParams{
			ID:        uuid.New(),
			WakeupID:  wakeup.ID,
			Kind:      forkdb.ChatWakeupWatchKindProcess,
			Ordinal:   ordinal,
			AgentID:   uuid.NullUUID{UUID: agentID, Valid: true},
			ProcessID: sql.NullString{String: processID, Valid: true},
			Spec:      json.RawMessage(spec),
			CreatedAt: dbtime.Now(),
		})
		require.NoError(t, err)
		return watch
	}
	exitWatch := insertWatch(0, agentID, "p1", `{}`)
	lineWatch := insertWatch(1, agentID, "p2", `{"output_pattern": "ERR", "output_max_events": 2}`)
	otherAgent := insertWatch(2, otherAgentID, "p1", `{}`)
	get := func(id uuid.UUID) forkdb.ChatWakeupWatch {
		t.Helper()
		watches, err := fdb.ListChatWakeupWatchesByWakeupID(ctx, wakeup.ID)
		require.NoError(t, err)
		for _, watch := range watches {
			if watch.ID == id {
				return watch
			}
		}
		t.Fatalf("watch %s not found", id)
		return forkdb.ChatWakeupWatch{}
	}
	fire := func(arg forkdb.FireChatProcessWatchesParams) []uuid.UUID {
		t.Helper()
		arg.ChatID = chat.ID
		if arg.AgentID == uuid.Nil {
			arg.AgentID = agentID
		}
		chats, err := fdb.FireChatProcessWatches(ctx, arg)
		require.NoError(t, err)
		return chats
	}
	takes := func(processID string, wakeupID uuid.UUID) bool {
		t.Helper()
		ok, err := fdb.ChatProcessWatchTakesLines(ctx, forkdb.ChatProcessWatchTakesLinesParams{
			ChatID: chat.ID, AgentID: agentID, ProcessID: processID,
			WakeupID: uuid.NullUUID{UUID: wakeupID, Valid: wakeupID != uuid.Nil},
		})
		require.NoError(t, err)
		return ok
	}
	t1 := dbtime.Now()
	t2 := t1.Add(time.Minute)

	// Only a watch with an output pattern of a matching wake-up takes lines.
	require.True(t, takes("p2", uuid.Nil))
	require.True(t, takes("p2", wakeup.ID))
	require.False(t, takes("p2", uuid.New()))
	require.False(t, takes("p1", uuid.Nil))

	// Lines fire only a watch with an output pattern.
	require.Empty(t, fire(forkdb.FireChatProcessWatchesParams{ProcessID: "p1", FiredAt: t1, Matched: 1, Lines: "ERR"}))
	require.False(t, get(exitWatch.ID).FiredAt.Valid)

	// Lines add up until a delivery, and the first event keeps its time.
	require.Equal(t, []uuid.UUID{chat.ID}, fire(forkdb.FireChatProcessWatchesParams{ProcessID: "p2", FiredAt: t1, OutputAt: t1, Matched: 2, Lines: "ERR a\nERR b"}))
	first := get(lineWatch.ID)
	require.JSONEq(t, `{"matched": 2, "lines": "ERR a\nERR b"}`, string(first.FiredPayload.RawMessage))
	// A report that the agent sends again changes nothing.
	require.Empty(t, fire(forkdb.FireChatProcessWatchesParams{ProcessID: "p2", FiredAt: t1, OutputAt: t1, Matched: 2, Lines: "ERR a\nERR b"}))
	require.Equal(t, first.FiredPayload, get(lineWatch.ID).FiredPayload)
	require.Equal(t, []uuid.UUID{chat.ID}, fire(forkdb.FireChatProcessWatchesParams{ProcessID: "p2", FiredAt: t2, OutputAt: t2, Matched: 1, Lines: "ERR c"}))
	second := get(lineWatch.ID)
	require.JSONEq(t, `{"matched": 3, "lines": "ERR a\nERR b\nERR c"}`, string(second.FiredPayload.RawMessage))
	require.WithinDuration(t, t1, second.FiredAt.Time, time.Millisecond)

	// An event for another wake-up fires nothing.
	require.Empty(t, fire(forkdb.FireChatProcessWatchesParams{
		ProcessID: "p2", FiredAt: t2, OutputAt: t2.Add(time.Second), Matched: 1, Lines: "ERR d",
		WakeupID: uuid.NullUUID{UUID: uuid.New(), Valid: true},
	}))

	// A delivery of a payload that a later event changed loses.
	_, err := fdb.MarkChatWakeupWatchDelivered(ctx, forkdb.MarkChatWakeupWatchDeliveredParams{
		ID: lineWatch.ID, WakeupID: wakeup.ID, Deliveries: 0, Now: t2, SpecPatch: json.RawMessage(`{}`),
		FiredPayload: first.FiredPayload,
	})
	require.ErrorIs(t, err, sql.ErrNoRows)
	delivered, err := fdb.MarkChatWakeupWatchDelivered(ctx, forkdb.MarkChatWakeupWatchDeliveredParams{
		ID: lineWatch.ID, WakeupID: wakeup.ID, Deliveries: 0, Now: t2, SpecPatch: json.RawMessage(`{}`),
		FiredPayload: second.FiredPayload,
	})
	require.NoError(t, err)
	require.False(t, delivered.FiredAt.Valid)
	require.False(t, delivered.FiredPayload.Valid)
	// A report that the agent sends again after a delivery fires nothing,
	// so it does not count against output_max_events.
	require.Empty(t, fire(forkdb.FireChatProcessWatchesParams{ProcessID: "p2", FiredAt: t2, OutputAt: t2, Matched: 1, Lines: "ERR c"}))
	require.False(t, get(lineWatch.ID).FiredAt.Valid)

	// A watch at its output_max_events takes no more lines.
	limitWatch := insertWatch(3, agentID, "p4", `{"output_pattern": "ERR", "output_max_events": 1}`)
	require.True(t, takes("p4", wakeup.ID))
	require.Equal(t, []uuid.UUID{chat.ID}, fire(forkdb.FireChatProcessWatchesParams{ProcessID: "p4", FiredAt: t1, OutputAt: t1, Matched: 1, Lines: "ERR x"}))
	_, err = fdb.MarkChatWakeupWatchDelivered(ctx, forkdb.MarkChatWakeupWatchDeliveredParams{
		ID: limitWatch.ID, WakeupID: wakeup.ID, Deliveries: 0, Now: t2, SpecPatch: json.RawMessage(`{}`),
		FiredPayload: get(limitWatch.ID).FiredPayload,
	})
	require.NoError(t, err)
	require.False(t, takes("p4", wakeup.ID))
	require.Empty(t, fire(forkdb.FireChatProcessWatchesParams{ProcessID: "p4", FiredAt: t2, OutputAt: t2, Matched: 1, Lines: "ERR y"}))
	require.False(t, get(limitWatch.ID).FiredAt.Valid)

	// An exit fires the watches on its agent only.
	ended, err := forkdb.ChatProcessExitEnded(forkdb.ChatProcessExit{Code: 3, Tail: "bye\n", At: t2})
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{chat.ID}, fire(forkdb.FireChatProcessWatchesParams{ProcessID: "p1", FiredAt: t2, Ended: ended}))
	var fired forkdb.ChatProcessFired
	require.NoError(t, json.Unmarshal(get(exitWatch.ID).FiredPayload.RawMessage, &fired))
	require.NotNil(t, fired.Exit)
	require.Equal(t, 3, fired.Exit.Code)
	require.Equal(t, "bye\n", fired.Exit.Tail)
	require.False(t, get(otherAgent.ID).FiredAt.Valid)

	// A watch takes lines until it ends.
	require.True(t, takes("p2", wakeup.ID))
	// Lines after the exit of a process fire nothing.
	require.Equal(t, []uuid.UUID{chat.ID}, fire(forkdb.FireChatProcessWatchesParams{ProcessID: "p2", FiredAt: t2, Ended: ended}))
	require.Empty(t, fire(forkdb.FireChatProcessWatchesParams{ProcessID: "p2", FiredAt: t2, OutputAt: t2.Add(2 * time.Second), Matched: 1, Lines: "ERR late"}))
	var afterExit forkdb.ChatProcessFired
	require.NoError(t, json.Unmarshal(get(lineWatch.ID).FiredPayload.RawMessage, &afterExit))
	require.NotNil(t, afterExit.Exit)
	require.Zero(t, afterExit.Matched)
	require.False(t, takes("p2", wakeup.ID))

	// The watches of a paused wake-up fire, since the agent drops what
	// coderd acked. Those of a wake-up that ended do not.
	_, err = sqlDB.ExecContext(ctx, "UPDATE chat_wakeups SET status = 'paused', next_run_at = NULL WHERE id = $1", wakeup.ID)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{chat.ID}, fire(forkdb.FireChatProcessWatchesParams{ProcessID: "p1", AgentID: otherAgentID, FiredAt: t2, Ended: ended}))
	require.True(t, get(otherAgent.ID).FiredAt.Valid)

	canceled := insertEventsWakeup(ctx, t, fdb, chat)
	canceledWatch, err := fdb.InsertChatWakeupWatch(ctx, forkdb.InsertChatWakeupWatchParams{
		ID:        uuid.New(),
		WakeupID:  canceled.ID,
		Kind:      forkdb.ChatWakeupWatchKindProcess,
		AgentID:   uuid.NullUUID{UUID: agentID, Valid: true},
		ProcessID: sql.NullString{String: "p3", Valid: true},
		Spec:      json.RawMessage(`{}`),
		CreatedAt: dbtime.Now(),
	})
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(ctx, "UPDATE chat_wakeups SET status = 'canceled', next_run_at = NULL WHERE id = $1", canceled.ID)
	require.NoError(t, err)
	require.Empty(t, fire(forkdb.FireChatProcessWatchesParams{ProcessID: "p3", FiredAt: t2, Ended: ended}))
	watches, err := fdb.ListChatWakeupWatchesByWakeupID(ctx, canceled.ID)
	require.NoError(t, err)
	require.Len(t, watches, 1)
	require.Equal(t, canceledWatch.ID, watches[0].ID)
	require.False(t, watches[0].FiredAt.Valid)
}

// A job sends an exit when its shell exits and another one when its process
// group ends (#861). A watch that no exit ended takes the first one, except
// one that began after the shell exited, which waits for the group. Nothing
// changes an exit that waits for its delivery.
func TestFireChatProcessWatchesShellExit(t *testing.T) {
	t.Parallel()

	db, _ := dbtestutil.NewDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitShort)
	chat := wakeupTestChat(t, db)
	wakeup := insertEventsWakeup(ctx, t, fdb, chat)
	agentID := uuid.New()
	for ordinal, processID := range []string{"job", "job", "gone"} {
		_, err := fdb.InsertChatWakeupWatch(ctx, forkdb.InsertChatWakeupWatchParams{
			ID:        uuid.New(),
			WakeupID:  wakeup.ID,
			Kind:      forkdb.ChatWakeupWatchKindProcess,
			Ordinal:   int32(ordinal), //nolint:gosec // Three watches.
			AgentID:   uuid.NullUUID{UUID: agentID, Valid: true},
			ProcessID: sql.NullString{String: processID, Valid: true},
			Spec:      json.RawMessage([]string{`{}`, `{"output_pattern": "ready", "output_max_events": 10, "shell_exited": true}`, `{}`}[ordinal]),
			CreatedAt: dbtime.Now(),
		})
		require.NoError(t, err)
	}
	payloads := func() [3]string {
		t.Helper()
		watches, err := fdb.ListChatWakeupWatchesByWakeupID(ctx, wakeup.ID)
		require.NoError(t, err)
		require.Len(t, watches, 3)
		var out [3]string
		for _, watch := range watches {
			out[watch.Ordinal] = string(watch.FiredPayload.RawMessage)
		}
		return out
	}
	fire := func(ended pqtype.NullRawMessage, err error) []uuid.UUID {
		t.Helper()
		require.NoError(t, err)
		chats, err := fdb.FireChatProcessWatches(ctx, forkdb.FireChatProcessWatchesParams{
			FiredAt: dbtime.Now(), Ended: ended, ChatID: chat.ID, AgentID: agentID, ProcessID: "job",
		})
		require.NoError(t, err)
		return chats
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	const (
		shell = `{"exit": {"code": 0, "at": "2026-01-02T03:04:05Z", "descendants_running": true}}`
		group = `{"exit": {"code": 0, "at": "2026-01-02T03:05:05Z"}}`
	)

	require.Equal(t, []uuid.UUID{chat.ID}, fire(forkdb.ChatProcessExitEnded(forkdb.ChatProcessExit{At: at, DescendantsRunning: true})))
	got := payloads()
	require.JSONEq(t, shell, got[0])
	require.Empty(t, got[1])

	require.Equal(t, []uuid.UUID{chat.ID}, fire(forkdb.ChatProcessExitEnded(forkdb.ChatProcessExit{At: at.Add(time.Minute)})))
	got = payloads()
	require.JSONEq(t, shell, got[0])
	require.JSONEq(t, group, got[1])

	require.Empty(t, fire(forkdb.ChatProcessLostEnded(forkdb.ChatProcessLost{Reason: "gone", At: at})))
	_, err := fdb.MarkLostChatProcessWatches(ctx, forkdb.MarkLostChatProcessWatchesParams{Now: at, Reason: "stopped", RestartedReason: "restarted"})
	require.NoError(t, err)
	got = payloads()
	require.JSONEq(t, shell, got[0])
	require.JSONEq(t, group, got[1])
	require.Contains(t, got[2], "stopped")
}

func TestMarkChatProcessWatchesReported(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitShort)

	chat := wakeupTestChat(t, db)
	active := insertEventsWakeup(ctx, t, fdb, chat)
	paused := insertEventsWakeup(ctx, t, fdb, chat)
	_, err := sqlDB.ExecContext(ctx, "UPDATE chat_wakeups SET status = 'paused', next_run_at = NULL WHERE id = $1", paused.ID)
	require.NoError(t, err)
	canceled := insertEventsWakeup(ctx, t, fdb, chat)
	_, err = sqlDB.ExecContext(ctx, "UPDATE chat_wakeups SET status = 'canceled', next_run_at = NULL WHERE id = $1", canceled.ID)
	require.NoError(t, err)
	agentID, otherAgentID := uuid.New(), uuid.New()
	insertWatch := func(wakeupID uuid.UUID, ordinal int32, agentID uuid.UUID) forkdb.ChatWakeupWatch {
		t.Helper()
		watch, err := fdb.InsertChatWakeupWatch(ctx, forkdb.InsertChatWakeupWatchParams{
			ID:        uuid.New(),
			WakeupID:  wakeupID,
			Kind:      forkdb.ChatWakeupWatchKindProcess,
			Ordinal:   ordinal,
			AgentID:   uuid.NullUUID{UUID: agentID, Valid: true},
			ProcessID: sql.NullString{String: "p", Valid: true},
			Spec:      json.RawMessage(`{"output_pattern": "ERR"}`),
			CreatedAt: dbtime.Now(),
		})
		require.NoError(t, err)
		return watch
	}
	open := insertWatch(active.ID, 0, agentID)
	exited := insertWatch(active.ID, 1, agentID)
	delivered := insertWatch(active.ID, 2, agentID)
	otherAgent := insertWatch(active.ID, 3, otherAgentID)
	pausedWatch := insertWatch(paused.ID, 0, agentID)
	inactive := insertWatch(canceled.ID, 0, agentID)
	_, err = sqlDB.ExecContext(ctx, `UPDATE chat_wakeup_watches SET fired_at = now(), fired_payload = '{"exit": {"code": 0}}' WHERE id = $1`, exited.ID)
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(ctx, "UPDATE chat_wakeup_watches SET delivered_at = now() WHERE id = $1", delivered.ID)
	require.NoError(t, err)

	reportedAt := dbtime.Now()
	n, err := fdb.MarkChatProcessWatchesReported(ctx, forkdb.MarkChatProcessWatchesReportedParams{AgentID: agentID, ReportedAt: reportedAt})
	require.NoError(t, err)
	require.EqualValues(t, 2, n)

	specs := make(map[uuid.UUID]map[string]any)
	for _, wakeupID := range []uuid.UUID{active.ID, paused.ID, canceled.ID} {
		watches, err := fdb.ListChatWakeupWatchesByWakeupID(ctx, wakeupID)
		require.NoError(t, err)
		for _, watch := range watches {
			var spec map[string]any
			require.NoError(t, json.Unmarshal(watch.Spec, &spec))
			specs[watch.ID] = spec
		}
	}
	require.Equal(t, "ERR", specs[open.ID]["output_pattern"])
	for _, id := range []uuid.UUID{open.ID, pausedWatch.ID} {
		got, err := time.Parse(time.RFC3339Nano, specs[id]["reported_at"].(string))
		require.NoError(t, err)
		require.WithinDuration(t, reportedAt, got, time.Millisecond)
	}
	for _, id := range []uuid.UUID{exited.ID, delivered.ID, otherAgent.ID, inactive.ID} {
		require.NotContains(t, specs[id], "reported_at")
	}
}
