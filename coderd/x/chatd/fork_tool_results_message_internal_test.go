package chatd

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/testutil"
)

const forkToolResultsTool = "browser"

func forkToolResultsCall(id string) fantasy.ToolCallContent {
	return fantasy.ToolCallContent{ToolCallID: id, ToolName: forkToolResultsTool, Input: `{"url":"https://example.com"}`}
}

// forkToolResultsChat is a chat that declares a plain dynamic tool.
func (p forkCLICleanupDB) forkToolResultsChat(t *testing.T) database.Chat {
	t.Helper()
	return p.bashDynamicChat(t, codersdk.DynamicTool{Name: forkToolResultsTool, InputSchema: json.RawMessage(`{"type":"object"}`)})
}

// forkParkDynamic makes the chat wait for the results of its last step.
func (p forkCLICleanupDB) forkParkDynamic(t *testing.T, chatID uuid.UUID) {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	p.run(t, chatID)
	_, err := chatstate.NewChatMachine(p.db, p.ps, chatID).Update(ctx, func(tx *chatstate.Tx, _ database.Store, snapshot *chatstate.ChatSnapshot) error {
		_, err := tx.EnterRequiresAction(chatstate.EnterRequiresActionInput{Snapshot: snapshot})
		return err
	})
	require.NoError(t, err)
}

// forkSubmitFor is submit with the assistant message the results name.
func (p forkCLICleanupDB) forkSubmitFor(t *testing.T, hooks *chathooks.Trigger, chatID uuid.UUID, callID string, messageID *int64) error {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitLong)
	server := &Server{
		db:     p.db,
		pubsub: p.ps,
		logger: slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}),
		hooks:  hooks,
	}
	return server.SubmitToolResults(ctx, SubmitToolResultsOptions{
		ChatID:             chatID,
		UserID:             p.user.ID,
		ModelConfigID:      p.model.ID,
		Results:            []codersdk.ToolResult{{ToolCallID: callID, Output: json.RawMessage(`"done"`)}},
		AssistantMessageID: messageID,
	})
}

// forkActionRequired is the action_required event that a new stream of the
// chat sends, for a client that holds the history up to afterMessageID.
func (p forkCLICleanupDB) forkActionRequired(t *testing.T, chatID uuid.UUID, afterMessageID int64) codersdk.ChatStreamActionRequired {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	chat := p.reload(t, chatID)
	loop := newStreamLoop(chat, p.db, slogtest.Make(t, nil), afterMessageID, 0)
	snapshot, err := loop.loadDBSnapshot(ctx)
	require.NoError(t, err)
	for _, event := range loop.applyDBSnapshot(snapshot) {
		if event.Type == codersdk.ChatStreamEventTypeActionRequired {
			require.NotNil(t, event.ActionRequired)
			return *event.ActionRequired
		}
	}
	require.FailNow(t, "no action_required event")
	return codersdk.ChatStreamActionRequired{}
}

func (p forkCLICleanupDB) requireForkAnswered(t *testing.T, chatID uuid.UUID, n int, callID string) {
	t.Helper()
	results := p.results(t, chatID)
	require.Len(t, results, n)
	require.Equal(t, callID, results[n-1].ToolCallID)
	require.Equal(t, forkToolResultsTool, results[n-1].ToolName)
	require.Equal(t, database.ChatStatusRunning, p.reload(t, chatID).Status)
}

// TestForkToolResultsMessage covers the assistant message that a tool
// results submission may name. A submission that names the step the results
// answer completes. One that names another message fails with
// ErrToolResultsMessageMismatch before any hook and any write, in the read
// snapshot and again under the chat lock. Without the name nothing changes.
func TestForkToolResultsMessage(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)

	t.Run("Match", func(t *testing.T) {
		t.Parallel()
		for name, withHooks := range map[string]bool{"HooksOn": true, "HooksOff": false} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				chat := store.forkToolResultsChat(t)
				call := forkToolResultsCall(uuid.NewString())
				step := store.assistant(t, chat.ID, call)
				store.forkParkDynamic(t, chat.ID)
				var hooks *chathooks.Trigger
				var consumer *forkCLIHookConsumer
				if withHooks {
					hooks, consumer = forkCLINoticeHooks(t)
				}
				event := store.forkActionRequired(t, chat.ID, 0)
				require.Equal(t, step.ID, event.AssistantMessageID)

				require.NoError(t, store.forkSubmitFor(t, hooks, chat.ID, call.ToolCallID, &event.AssistantMessageID))

				store.requireForkAnswered(t, chat.ID, 1, call.ToolCallID)
				if withHooks {
					requireForkCLIPostToolUse(t, consumer, call.ToolCallID)
					store.requireHookNotice(t, chat.ID, "notice")
				}
			})
		}
	})

	// Mismatch names a message that is not the step. Nothing runs and
	// nothing is written, and the right submission still completes.
	t.Run("Mismatch", func(t *testing.T) {
		t.Parallel()
		for name, withHooks := range map[string]bool{"HooksOn": true, "HooksOff": false} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				chat := store.forkToolResultsChat(t)
				call := forkToolResultsCall(uuid.NewString())
				step := store.assistant(t, chat.ID, call)
				store.forkParkDynamic(t, chat.ID)
				var hooks *chathooks.Trigger
				consumer := &forkCLIHookConsumer{}
				if withHooks {
					hooks, consumer = forkCLINoticeHooks(t)
				}
				want := store.reload(t, chat.ID)
				wantMessages := store.allMessages(t, chat.ID)

				for _, id := range []int64{step.ID - 1, step.ID + 1, 0, -1} {
					err := store.forkSubmitFor(t, hooks, chat.ID, call.ToolCallID, &id)
					require.ErrorIs(t, err, chatstate.ErrToolResultsMessageMismatch)
				}

				requireForkCLIPostToolUse(t, consumer)
				requireForkCLISameState(t, want, store.reload(t, chat.ID))
				require.Equal(t, wantMessages, store.allMessages(t, chat.ID))

				require.NoError(t, store.forkSubmitFor(t, hooks, chat.ID, call.ToolCallID, &step.ID))
				store.requireForkAnswered(t, chat.ID, 1, call.ToolCallID)
			})
		}
	})

	// ReusedProviderCallID is a provider that repeats a call ID on the next
	// step. A late submission for the first step names it and is refused.
	// Without the name it answers the newer step, the gap old clients keep.
	t.Run("ReusedProviderCallID", func(t *testing.T) {
		t.Parallel()
		for name, named := range map[string]bool{"Named": true, "Absent": false} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				chat := store.forkToolResultsChat(t)
				call := forkToolResultsCall("call_reused")
				first := store.assistant(t, chat.ID, call)
				store.answer(t, chat.ID, call)
				store.assistant(t, chat.ID, call)
				store.forkParkDynamic(t, chat.ID)
				hooks, consumer := forkCLINoticeHooks(t)
				var stale *int64
				if named {
					stale = &first.ID
				}
				wantMessages := store.allMessages(t, chat.ID)

				err := store.forkSubmitFor(t, hooks, chat.ID, call.ToolCallID, stale)

				if named {
					require.ErrorIs(t, err, chatstate.ErrToolResultsMessageMismatch)
					requireForkCLIPostToolUse(t, consumer)
					require.Equal(t, wantMessages, store.allMessages(t, chat.ID))
					require.Equal(t, database.ChatStatusRequiresAction, store.reload(t, chat.ID).Status)
					return
				}
				require.NoError(t, err)
				requireForkCLIPostToolUse(t, consumer, call.ToolCallID)
				store.requireForkAnswered(t, chat.ID, 2, call.ToolCallID)
			})
		}
	})

	// StepChangesBeforeLock moves the chat to a new step while the hooks of
	// the read snapshot run. The check under the lock refuses the write.
	t.Run("StepChangesBeforeLock", func(t *testing.T) {
		t.Parallel()
		chat := store.forkToolResultsChat(t)
		call := forkToolResultsCall(uuid.NewString())
		step := store.assistant(t, chat.ID, call)
		store.forkParkDynamic(t, chat.ID)
		entered, release := make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		hooks, consumer := newForkCLIEventHookTrigger(t, func(event forkCLIHookEvent) (int, string) {
			if event.Type == agenthooks.EventPostToolUse {
				close(entered)
				<-release
			}
			return http.StatusOK, "{}"
		})
		t.Cleanup(unblock)
		done := make(chan error, 1)
		go func() { done <- store.forkSubmitFor(t, hooks, chat.ID, call.ToolCallID, &step.ID) }()
		testutil.TryReceive(testutil.Context(t, testutil.WaitShort), t, entered)
		store.assistant(t, chat.ID, forkToolResultsCall(call.ToolCallID))
		want := store.reload(t, chat.ID)
		wantMessages := store.allMessages(t, chat.ID)
		unblock()

		err := testutil.TryReceive(testutil.Context(t, testutil.WaitLong), t, done)

		require.ErrorIs(t, err, chatstate.ErrToolResultsMessageMismatch)
		requireForkCLIPostToolUse(t, consumer, call.ToolCallID)
		requireForkCLISameState(t, want, store.reload(t, chat.ID))
		require.Equal(t, wantMessages, store.allMessages(t, chat.ID))
	})

	// HiddenLastAssistant is the latent case of a last assistant message
	// that only the model sees. The event names the last visible step, so a
	// submission with that name is refused before any hook and any write.
	t.Run("HiddenLastAssistant", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		chat := store.forkToolResultsChat(t)
		call := forkToolResultsCall(uuid.NewString())
		step := store.assistant(t, chat.ID, call)
		hidden := store.assistant(t, chat.ID, forkToolResultsCall(uuid.NewString()))
		_, err := store.sqlDB.ExecContext(ctx, "UPDATE chat_messages SET visibility = $1 WHERE id = $2", database.ChatMessageVisibilityModel, hidden.ID)
		require.NoError(t, err)
		store.run(t, chat.ID)
		store.force(t, chat.ID, func(p *database.UpdateChatExecutionStateParams) {
			p.Status = database.ChatStatusRequiresAction
			p.RequiresActionDeadlineAt = sql.NullTime{Time: time.Now().Add(time.Hour), Valid: true}
		})
		event := store.forkActionRequired(t, chat.ID, 0)
		require.Equal(t, step.ID, event.AssistantMessageID)
		want := store.reload(t, chat.ID)
		wantMessages := store.allMessages(t, chat.ID)
		hooks, consumer := forkCLINoticeHooks(t)

		err = store.forkSubmitFor(t, hooks, chat.ID, call.ToolCallID, &event.AssistantMessageID)

		require.ErrorIs(t, err, chatstate.ErrToolResultsMessageMismatch)
		requireForkCLIPostToolUse(t, consumer)
		requireForkCLISameState(t, want, store.reload(t, chat.ID))
		require.Equal(t, wantMessages, store.allMessages(t, chat.ID))
	})

	t.Run("Absent", func(t *testing.T) {
		t.Parallel()
		chat := store.forkToolResultsChat(t)
		call := forkToolResultsCall(uuid.NewString())
		store.assistant(t, chat.ID, call)
		store.forkParkDynamic(t, chat.ID)
		hooks, consumer := forkCLINoticeHooks(t)

		require.NoError(t, store.forkSubmitFor(t, hooks, chat.ID, call.ToolCallID, nil))

		requireForkCLIPostToolUse(t, consumer, call.ToolCallID)
		store.requireForkAnswered(t, chat.ID, 1, call.ToolCallID)
	})

	// EventAfterReconnect opens a new stream on the parked chat, as a client
	// that reconnects does, with and without the history it holds.
	t.Run("EventAfterReconnect", func(t *testing.T) {
		t.Parallel()
		chat := store.forkToolResultsChat(t)
		call := forkToolResultsCall(uuid.NewString())
		step := store.assistant(t, chat.ID, call)
		store.forkParkDynamic(t, chat.ID)

		first := store.forkActionRequired(t, chat.ID, 0)
		require.Equal(t, step.ID, first.AssistantMessageID)
		require.Len(t, first.ToolCalls, 1)
		require.Equal(t, call.ToolCallID, first.ToolCalls[0].ToolCallID)
		require.Equal(t, first, store.forkActionRequired(t, chat.ID, 0))
		require.Equal(t, first, store.forkActionRequired(t, chat.ID, step.ID))

		raw, err := json.Marshal(first)
		require.NoError(t, err)
		var decoded map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &decoded))
		require.Equal(t, fmt.Sprint(step.ID), string(decoded["assistant_message_id"]))
	})
}

// TestForkActionRequiredWithMessage names the message only when the event
// lists calls.
func TestForkActionRequiredWithMessage(t *testing.T) {
	t.Parallel()
	calls := []codersdk.ChatStreamToolCall{{ToolCallID: "call-1", ToolName: forkToolResultsTool}}
	require.Equal(t, int64(7), forkActionRequiredWithMessage(calls, 7).AssistantMessageID)

	empty := forkActionRequiredWithMessage(nil, 7)
	require.Zero(t, empty.AssistantMessageID)
	raw, err := json.Marshal(empty)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "assistant_message_id")
	require.Contains(t, string(raw), `"tool_calls":[]`)
}
