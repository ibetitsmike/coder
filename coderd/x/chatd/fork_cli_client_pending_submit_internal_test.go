package chatd

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/testutil"
)

// submit runs SubmitToolResults on the chat with hooks as the post_tool_use
// trigger and one result for callID.
func (p forkCLICleanupDB) submit(t *testing.T, hooks *chathooks.Trigger, chatID uuid.UUID, callID string) error {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitLong)
	server := &Server{
		db:     p.db,
		pubsub: p.ps,
		logger: slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}),
		hooks:  hooks,
	}
	return server.SubmitToolResults(ctx, SubmitToolResultsOptions{
		ChatID:        chatID,
		UserID:        p.user.ID,
		ModelConfigID: p.model.ID,
		Results:       []codersdk.ToolResult{{ToolCallID: callID, Output: json.RawMessage(`"done"`)}},
	})
}

// allMessages is every live message of the chat, whatever its visibility.
func (p forkCLICleanupDB) allMessages(t *testing.T, chatID uuid.UUID) []database.ChatMessage {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	var ids []int64
	rows, err := p.sqlDB.QueryContext(ctx, "SELECT id FROM chat_messages WHERE chat_id = $1 AND deleted = false ORDER BY id", chatID)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	out := make([]database.ChatMessage, 0, len(ids))
	for _, id := range ids {
		msg, err := p.db.GetChatMessageByID(ctx, id)
		require.NoError(t, err)
		out = append(out, msg)
	}
	return out
}

// requireHookNotice fails unless the chat holds exactly the hook notices
// texts, in order.
func (p forkCLICleanupDB) requireHookNotice(t *testing.T, chatID uuid.UUID, texts ...string) {
	t.Helper()
	var notices []string
	for _, msg := range p.allMessages(t, chatID) {
		parts, err := chatprompt.ParseContent(msg)
		require.NoError(t, err)
		for _, part := range parts {
			if part.Type == codersdk.ChatMessagePartTypeHookNotice {
				notices = append(notices, part.Text)
			}
		}
	}
	require.Equal(t, texts, notices)
}

// forkCLINoticeHooks is a trigger whose consumer answers post_tool_use with
// a user message, the generic hook effect that SubmitToolResults writes.
func forkCLINoticeHooks(t *testing.T) (*chathooks.Trigger, *forkCLIHookConsumer) {
	t.Helper()
	return newForkCLIEventHookTrigger(t, func(event forkCLIHookEvent) (int, string) {
		if event.Type == agenthooks.EventPostToolUse {
			return http.StatusOK, `{"user_message":"notice"}`
		}
		return http.StatusOK, "{}"
	})
}

func requireForkCLIPostToolUse(t *testing.T, consumer *forkCLIHookConsumer, callIDs ...string) {
	t.Helper()
	var got []string
	for _, event := range consumer.recorded() {
		if event.Type == agenthooks.EventPostToolUse {
			got = append(got, event.ToolUseID)
		}
	}
	require.Equal(t, callIDs, got)
}

// requireForkCLIClientPostToolUse fails unless the only post_tool_use
// events are the two of one client call reached through bash: the client
// tool's own hook, then the execute hook, both under callID.
func requireForkCLIClientPostToolUse(t *testing.T, consumer *forkCLIHookConsumer, callID string) []forkCLIHookEvent {
	t.Helper()
	events := forkCLIPostToolUseEvents(consumer)
	var got [][2]string
	for _, event := range events {
		got = append(got, [2]string{event.ToolUseID, event.ToolName})
	}
	require.Equal(t, [][2]string{{callID, "sdk_tool"}, {callID, "execute"}}, got)
	return events
}

// TestForkCLIClientPendingSubmitToolResults routes a submission without an
// assistant message ID on a chat parked on a client pending call to
// submitClientPending, also on a chat that declares a client tool named
// bash. The client tool's post hook and then the execute post hook run once
// each, and the call completes.
// A step whose row or marker is gone or names another call fails with
// ErrForkClientPendingUnavailable before any hook and any write, so the
// generic dynamic post_tool_use hooks never run on it. A dynamic bash call
// with neither still runs its hooks and completes as before.
func TestForkCLIClientPendingSubmitToolResults(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	otherCall := func(p *forkdb.InsertChatClientPendingCallParams) { p.ProviderCallID = "call_else" }
	for name, fixture := range map[string]func(*testing.T) forkCLICancelFixture{
		"Client":      store.cancelFixture,
		"BashDynamic": store.collisionCancelFixture,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := fixture(t)
			before := store.reload(t, c.chat.ID)
			hooks, consumer := forkCLINoticeHooks(t)

			require.NoError(t, store.submit(t, hooks, c.chat.ID, c.call.ToolCallID))

			requireForkCLIClientPostToolUse(t, consumer, c.call.ToolCallID)
			store.requireHookNotice(t, c.chat.ID, "notice", "notice")
			c.requireCompleted(t, store, before, `"done"`, false)
		})
		for dropName, drop := range map[string]func(*testing.T, forkCLICancelFixture){
			"RowDeleted":    func(t *testing.T, c forkCLICancelFixture) { c.store.deleteRow(t, c.pendingParams()) },
			"MarkerDeleted": func(t *testing.T, c forkCLICancelFixture) { c.store.deleteMarker(t, c.pendingParams()) },
			"RowOtherCall": func(t *testing.T, c forkCLICancelFixture) {
				c.store.replaceRow(t, c.store.exactRow(t, c.forkCLIEnterFixture), otherCall)
			},
			"MarkerOtherCall": func(t *testing.T, c forkCLICancelFixture) {
				c.store.replaceMarker(t, c.store.exactRow(t, c.forkCLIEnterFixture), otherCall)
			},
		} {
			t.Run(name+dropName, func(t *testing.T) {
				t.Parallel()
				c := fixture(t)
				drop(t, c)
				want := store.reload(t, c.chat.ID)
				wantPending := store.pendingState(t, c.msg)
				wantMessages := store.allMessages(t, c.chat.ID)
				hooks, consumer := forkCLINoticeHooks(t)

				err := store.submit(t, hooks, c.chat.ID, c.call.ToolCallID)

				require.ErrorIs(t, err, ErrForkClientPendingUnavailable)
				require.NotContains(t, err.Error(), forkCLIPrivateArg)
				requireForkCLIPostToolUse(t, consumer)
				c.requireUnchanged(t, want, wantPending)
				require.Equal(t, wantMessages, store.allMessages(t, c.chat.ID))
			})
		}
	}
	// HiddenLastAssistant is history whose last assistant message is hidden
	// from the step that the results answer, and holds a pending row for
	// another input. The chat is parked on that message, the row does not
	// match it, so nothing runs and nothing is written.
	t.Run("HiddenLastAssistant", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		params := store.exactRow(t, store.collisionCancelFixture(t).forkCLIEnterFixture)
		chat := store.bashDynamicChat(t)
		step := forkCLIBashCall(`{"command":"echo hi"}`)
		store.assistant(t, chat.ID, step)
		hidden := forkCLIBashCall(`{"command":"echo hidden"}`)
		last := store.assistant(t, chat.ID, hidden)
		_, err := store.sqlDB.ExecContext(ctx, "UPDATE chat_messages SET visibility = $1 WHERE id = $2", database.ChatMessageVisibilityModel, last.ID)
		require.NoError(t, err)
		params.ChatID, params.AssistantMessageID, params.ProviderCallID = chat.ID, last.ID, hidden.ToolCallID
		store.insertPending(t, params)
		store.run(t, chat.ID)
		store.force(t, chat.ID, func(p *database.UpdateChatExecutionStateParams) {
			p.Status = database.ChatStatusRequiresAction
			p.RequiresActionDeadlineAt = sql.NullTime{Time: time.Now().Add(time.Hour), Valid: true}
		})
		want := store.reload(t, chat.ID)
		wantMessages := store.allMessages(t, chat.ID)
		hooks, consumer := forkCLINoticeHooks(t)

		err = store.submit(t, hooks, chat.ID, step.ToolCallID)

		require.ErrorIs(t, err, ErrForkClientPendingUnavailable)
		requireForkCLIPostToolUse(t, consumer)
		requireForkCLISameState(t, want, store.reload(t, chat.ID))
		require.Equal(t, wantMessages, store.allMessages(t, chat.ID))
		require.Equal(t, 1, store.rows(t, chat.ID))
		require.Equal(t, 1, store.markers(t, chat.ID))
	})
	t.Run("HistoricalBashDynamic", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		chat := store.bashDynamicChat(t)
		call := forkCLIBashCall(`{"command":"echo hi"}`)
		store.assistant(t, chat.ID, call)
		store.run(t, chat.ID)
		_, err := chatstate.NewChatMachine(store.db, store.ps, chat.ID).Update(ctx, func(tx *chatstate.Tx, _ database.Store, snapshot *chatstate.ChatSnapshot) error {
			_, err := tx.EnterRequiresAction(chatstate.EnterRequiresActionInput{Snapshot: snapshot})
			return err
		})
		require.NoError(t, err)
		hooks, consumer := forkCLINoticeHooks(t)

		require.NoError(t, store.submit(t, hooks, chat.ID, call.ToolCallID))

		requireForkCLIPostToolUse(t, consumer, call.ToolCallID)
		results := store.results(t, chat.ID)
		require.Len(t, results, 1)
		require.Equal(t, call.ToolCallID, results[0].ToolCallID)
		require.Equal(t, forkCLIBashToolName, results[0].ToolName)
		require.False(t, results[0].IsError)
		store.requireHookNotice(t, chat.ID, "notice")
		require.Equal(t, database.ChatStatusRunning, store.reload(t, chat.ID).Status)
		require.Zero(t, store.rows(t, chat.ID))
		require.Zero(t, store.markers(t, chat.ID))
	})
	// OlderStepLeftover keeps a row and a marker on an older, answered step.
	// They do not name the step that the results answer, so the dynamic call
	// of the new step runs its hooks and completes as before.
	t.Run("OlderStepLeftover", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		c := store.leftoverFixture(t)
		call := forkCLIBashCall(`{"command":"echo next"}`)
		store.assistant(t, c.chat.ID, call)
		store.run(t, c.chat.ID)
		_, err := chatstate.NewChatMachine(store.db, store.ps, c.chat.ID).Update(ctx, func(tx *chatstate.Tx, _ database.Store, snapshot *chatstate.ChatSnapshot) error {
			_, err := tx.EnterRequiresAction(chatstate.EnterRequiresActionInput{Snapshot: snapshot})
			return err
		})
		require.NoError(t, err)
		hooks, consumer := forkCLINoticeHooks(t)

		require.NoError(t, store.submit(t, hooks, c.chat.ID, call.ToolCallID))

		requireForkCLIPostToolUse(t, consumer, call.ToolCallID)
		results := store.results(t, c.chat.ID)
		require.Len(t, results, 2)
		require.Equal(t, call.ToolCallID, results[1].ToolCallID)
		store.requireHookNotice(t, c.chat.ID, "notice")
		require.Equal(t, database.ChatStatusRunning, store.reload(t, c.chat.ID).Status)
	})
}
