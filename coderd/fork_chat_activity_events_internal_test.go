package coderd

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/db2sdk"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	dbpubsub "github.com/coder/coder/v2/coderd/database/pubsub"
	"github.com/coder/coder/v2/coderd/pubsub"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// TestForkChatActivityEvents checks which events read a family and what the
// owner gets. Each read sends its own event, so a second read for the same
// events breaks the comparison of the next step.
func TestForkChatActivityEvents(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	db, ps, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	clock := quartz.NewMock(t)
	api := &API{ctx: ctx, Experiments: codersdk.Experiments{codersdk.ExperimentForkChatActivity, codersdk.ExperimentForkChatWakeups}, Options: &Options{
		Clock: clock, Pubsub: ps.(dbpubsub.ReportingPubsub), Logger: slogtest.Make(t, nil), Database: db,
	}}

	org, model := dbgen.Organization(t, db, database.Organization{}), dbgen.ChatModelConfig(t, db, database.ChatModelConfig{})
	owner, other := dbgen.User(t, db, database.User{}), dbgen.User(t, db, database.User{})
	var root database.Chat
	newChat := func(owner database.User, parent uuid.UUID, status database.ChatStatus) database.Chat {
		return dbgen.Chat(t, db, database.Chat{
			OrganizationID: org.ID, OwnerID: owner.ID, LastModelConfigID: model.ID, Status: status,
			RootChatID:   uuid.NullUUID{UUID: root.ID, Valid: root.ID != uuid.Nil},
			ParentChatID: uuid.NullUUID{UUID: parent, Valid: parent != uuid.Nil},
		})
	}
	const idle, running = database.ChatStatusWaiting, database.ChatStatusRunning
	root = newChat(owner, uuid.Nil, idle)
	child := newChat(owner, root.ID, idle)
	grandchild := newChat(owner, child.ID, idle)
	// The owner may not read the running chat of another user, and that chat
	// hides the one below it.
	foreign := newChat(other, root.ID, running)
	newChat(owner, foreign.ID, running)
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := sqlDB.ExecContext(ctx, query, args...)
		require.NoError(t, err)
	}
	setStatus := func(chat database.Chat, status database.ChatStatus) {
		exec("UPDATE chats SET status = $2 WHERE id = $1", chat.ID, status)
	}

	payloads := make(chan []byte, 10)
	stop, err := ps.Subscribe(pubsub.ChatWatchEventChannel(owner.ID), func(_ context.Context, payload []byte) { payloads <- payload })
	require.NoError(t, err)
	defer stop()
	event := func(kind codersdk.ChatWatchEventKind, chat database.Chat) codersdk.ChatWatchEvent {
		return codersdk.ChatWatchEvent{Kind: kind, Chat: db2sdk.Chat(chat, nil, nil)}
	}
	status := func(chat database.Chat) codersdk.ChatWatchEvent {
		return event(codersdk.ChatWatchEventKindStatusChange, chat)
	}
	facet := func(chat database.Chat, facet codersdk.ChatWatchForkFacet) codersdk.ChatWatchEvent {
		return codersdk.ChatWatchEvent{Kind: codersdk.ChatWatchEventKindForkChange, ForkChange: &codersdk.ChatWatchForkChange{
			ChatID: chat.ID, RootChatID: root.ID, Facets: []codersdk.ChatWatchForkFacet{facet},
		}}
	}
	// notify hands every event to the three open sockets of the owner.
	notify := func(events ...codersdk.ChatWatchEvent) {
		for _, event := range events {
			for range 3 {
				api.watchForkChatActivity(event)
			}
		}
	}
	type activity = codersdk.ForkChatActivity
	type values = map[uuid.UUID]activity
	var last time.Time
	receive := func() codersdk.ChatWatchForkChange {
		t.Helper()
		var event codersdk.ChatWatchEvent
		require.NoError(t, json.Unmarshal(testutil.RequireReceive(ctx, t, payloads), &event))
		require.Equal(t, codersdk.ChatWatchEventKindForkChange, event.Kind)
		notify(event)
		require.Empty(t, api.forkChatActivity.pending, "an activity event starts no read")
		return *event.ForkChange
	}
	// afterRead returns what the owner gets after the one read of events.
	afterRead := func(events ...codersdk.ChatWatchEvent) values {
		t.Helper()
		notify(events...)
		clock.Advance(forkChatActivityWindow).MustWait(ctx)
		change := receive()
		require.True(t, change.ActivityReadAt.After(last), "a later read has a later time")
		last = *change.ActivityReadAt
		got := values{}
		for _, update := range change.Activity {
			got[update.ChatID] = update.Activity
		}
		return got
	}
	wakeups, questions := codersdk.ChatWatchForkFacetWakeups, codersdk.ChatWatchForkFacetQuestions

	setStatus(grandchild, running)
	busy := activity{ActiveSubagents: 1, Working: true}
	require.Equal(t, values{grandchild.ID: {Active: true}, child.ID: busy, root.ID: busy}, afterRead(status(grandchild)))

	// A command of the grandchild exits. This server has no chat daemon.
	api.forkChatProcessEvents().Poke(grandchild.ID)
	require.Equal(t, values{grandchild.ID: {Active: true}, child.ID: busy, root.ID: busy}, afterRead())

	for _, process := range []string{"a", "b"} {
		exec(`WITH w AS (
			INSERT INTO chat_wakeups (id, chat_id, organization_id, created_by, source, kind, prompt, status, next_run_at, expires_at)
			VALUES (gen_random_uuid(), $1, $2, $3, 'wait_for_events', 'events', 'p', 'active', now(), now()) RETURNING id
		) INSERT INTO chat_wakeup_watches (id, wakeup_id, chat_id, organization_id, kind, ordinal, agent_id, process_id)
		SELECT gen_random_uuid(), id, $1, $2, 'process', 0, gen_random_uuid(), $4 FROM w`, child.ID, org.ID, owner.ID, process)
	}
	require.Equal(t, values{
		child.ID: {ActiveSubagents: 1, BackgroundCommands: 2, Working: true, Active: true}, root.ID: {ActiveSubagents: 2, Working: true},
	}, afterRead(facet(child, wakeups)))

	// A new turn of the root, while the work above goes on.
	require.Equal(t, values{root.ID: {ActiveSubagents: 2, Working: true}}, afterRead(status(root)))
	// Events that change no count.
	notify(event(codersdk.ChatWatchEventKindTitleChange, child), facet(child, codersdk.ChatWatchForkFacetWorkflows))
	require.Empty(t, api.forkChatActivity.pending)

	// The grandchild asks and stops, and the child changes, in one window.
	setStatus(grandchild, idle)
	_, err = fdb.UpsertChatDescendantQuestion(ctx, forkdb.UpsertChatDescendantQuestionParams{ChatID: grandchild.ID, ToolCallID: "c", Questions: json.RawMessage(`[]`)})
	require.NoError(t, err)
	require.Equal(t, values{
		grandchild.ID: {WaitsForAnswer: true}, child.ID: {BackgroundCommands: 2, UnansweredQuestions: 1, Working: true, Active: true},
		root.ID: {ActiveSubagents: 1, UnansweredQuestions: 1, Working: true},
	}, afterRead(facet(grandchild, questions), status(child)))

	// One command was lost, and its wake-up did not deliver that yet.
	exec(`UPDATE chat_wakeup_watches SET fired_payload = '{"lost":{"reason":"r"}}' WHERE process_id = 'a'`)
	require.Equal(t, values{
		child.ID: {BackgroundCommands: 1, UnansweredQuestions: 1, Working: true, Active: true},
		root.ID:  {ActiveSubagents: 1, UnansweredQuestions: 1, Working: true},
	}, afterRead(facet(child, wakeups)))

	// The user answers, and both commands were lost. A failed read sends
	// nothing, so the next event is the one that clears the counts.
	exec("UPDATE chat_descendant_questions SET answered_at = now(), answered_by = 'message'")
	exec(`UPDATE chat_wakeup_watches SET fired_payload = '{"lost":{"reason":"r"}}', delivered_at = now()`)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	api.ctx = canceled
	notify(facet(child, wakeups))
	clock.Advance(forkChatActivityWindow).MustWait(ctx)
	api.ctx = ctx
	require.Equal(t, values{grandchild.ID: {}, child.ID: {}, root.ID: {}}, afterRead(facet(child, wakeups), event(codersdk.ChatWatchEventKindActionRequired, grandchild)))

	// An archived child takes the chats below it out of the counts.
	setStatus(grandchild, running)
	exec("UPDATE chats SET archived = true WHERE id = $1", child.ID)
	require.Equal(t, values{child.ID: {}, root.ID: {}}, afterRead(event(codersdk.ChatWatchEventKindDeleted, child)))

	// Postgres takes at most 8000 bytes in a notification, so many changes
	// come in several events of one read.
	var events []codersdk.ChatWatchEvent
	for range 70 {
		events = append(events, event(codersdk.ChatWatchEventKindCreated, newChat(owner, root.ID, running)))
	}
	got := afterRead(events...)
	for len(got) < 71 {
		change := receive()
		require.Equal(t, root.ID, change.RootChatID)
		require.True(t, change.ActivityReadAt.Equal(last), "the same read")
		for _, update := range change.Activity {
			got[update.ChatID] = update.Activity
		}
	}
	require.Equal(t, activity{ActiveSubagents: 70, Working: true}, got[root.ID])

	exec("UPDATE chats SET archived = true WHERE id = $1", root.ID)
	require.Equal(t, values{root.ID: {}}, afterRead(event(codersdk.ChatWatchEventKindDeleted, root)))
	exec("UPDATE chats SET archived = false WHERE id = $1", root.ID)
	require.Equal(t, values{root.ID: got[root.ID]}, afterRead(event(codersdk.ChatWatchEventKindCreated, root)))

	api.Experiments = nil
	notify(status(grandchild), facet(child, wakeups))
	require.Empty(t, api.forkChatActivity.pending)
}
