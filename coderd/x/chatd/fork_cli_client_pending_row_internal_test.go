package chatd

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/database/pubsub"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// forkCLIPrivateArg is in the effective input of every call in these
// tests, so a test can check that no error holds the args.
const forkCLIPrivateArg = "private-arg"

// forkCLIPendingDB is an isolated database with the rows a chat needs.
type forkCLIPendingDB struct {
	db    database.Store
	ps    pubsub.Pubsub
	fdb   forkdb.Store
	user  database.User
	org   database.Organization
	model database.ChatModelConfig
}

func newForkCLIPendingDB(t *testing.T) *forkCLIPendingDB {
	t.Helper()
	db, ps := dbtestutil.NewDB(t)
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	user, org, model := seedInternalChatDeps(t, db)
	return &forkCLIPendingDB{db: db, ps: ps, fdb: fdb, user: user, org: org, model: model}
}

func (p *forkCLIPendingDB) chat(t *testing.T) database.Chat {
	t.Helper()
	return dbgen.Chat(t, p.db, database.Chat{OrganizationID: p.org.ID, OwnerID: p.user.ID, LastModelConfigID: p.model.ID})
}

func (p *forkCLIPendingDB) message(t *testing.T, chatID uuid.UUID, role database.ChatMessageRole, parts ...codersdk.ChatMessagePart) database.ChatMessage {
	t.Helper()
	content, err := chatprompt.MarshalParts(parts)
	require.NoError(t, err)
	return dbgen.ChatMessage(t, p.db, database.ChatMessage{ChatID: chatID, Role: role, Content: content})
}

func (p *forkCLIPendingDB) assistant(t *testing.T, chatID uuid.UUID, calls ...fantasy.ToolCallContent) database.ChatMessage {
	t.Helper()
	parts := make([]codersdk.ChatMessagePart, 0, len(calls))
	for _, call := range calls {
		parts = append(parts, codersdk.ChatMessageToolCall(call.ToolCallID, call.ToolName, json.RawMessage(call.Input)))
	}
	return p.message(t, chatID, database.ChatMessageRoleAssistant, parts...)
}

func (p *forkCLIPendingDB) answer(t *testing.T, chatID uuid.UUID, call fantasy.ToolCallContent) {
	t.Helper()
	p.message(t, chatID, database.ChatMessageRoleTool,
		codersdk.ChatMessageToolResult(call.ToolCallID, call.ToolName, json.RawMessage(`"done"`), false, false))
}

func (p *forkCLIPendingDB) softDelete(t *testing.T, msg database.ChatMessage) {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	require.NoError(t, p.db.SoftDeleteChatMessagesAfterID(ctx, database.SoftDeleteChatMessagesAfterIDParams{ChatID: msg.ChatID, AfterID: msg.ID - 1}))
}

func (p *forkCLIPendingDB) history(t *testing.T, chatID uuid.UUID) []database.ChatMessage {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	messages, err := p.db.GetChatMessagesForPromptByChatID(ctx, chatID)
	require.NoError(t, err)
	return messages
}

// replaceRow deletes the pending row of params and inserts it again as
// mutate changes it.
func (p *forkCLIPendingDB) replaceRow(t *testing.T, params forkdb.InsertChatClientPendingCallParams, mutate func(*forkdb.InsertChatClientPendingCallParams)) {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	deleted, err := p.fdb.DeleteChatClientPendingCall(ctx, forkdb.DeleteChatClientPendingCallParams{
		ChatID: params.ChatID, AssistantMessageID: params.AssistantMessageID, ProviderCallID: params.ProviderCallID,
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted)
	mutate(&params)
	_, err = p.fdb.InsertChatClientPendingCall(ctx, params)
	require.NoError(t, err)
}

// insertPending inserts the pending row of params and its marker, as the
// entry does.
func (p *forkCLIPendingDB) insertPending(t *testing.T, params forkdb.InsertChatClientPendingCallParams) {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	_, err := p.fdb.InsertChatClientPendingCall(ctx, params)
	require.NoError(t, err)
	_, err = p.fdb.InsertChatClientPendingMarker(ctx, forkCLIMarkerParams(params))
	require.NoError(t, err)
}

// marker returns the marker of msg, and false when it holds none.
func (p *forkCLIPendingDB) marker(t *testing.T, msg database.ChatMessage) (forkdb.ChatClientPendingMarker, bool) {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	marker, err := p.fdb.GetChatClientPendingMarker(ctx, forkdb.GetChatClientPendingMarkerParams{ChatID: msg.ChatID, AssistantMessageID: msg.ID})
	if errors.Is(err, sql.ErrNoRows) {
		return forkdb.ChatClientPendingMarker{}, false
	}
	require.NoError(t, err)
	return marker, true
}

// forkCLIPendingState is the row and the marker of an assistant message,
// each with whether it exists.
type forkCLIPendingState struct {
	row       forkdb.ChatClientPendingCall
	hasRow    bool
	marker    forkdb.ChatClientPendingMarker
	hasMarker bool
}

func (p *forkCLIPendingDB) pendingState(t *testing.T, msg database.ChatMessage) forkCLIPendingState {
	t.Helper()
	var s forkCLIPendingState
	s.row, s.hasRow = p.row(t, msg)
	s.marker, s.hasMarker = p.marker(t, msg)
	return s
}

// deleteMarker deletes the marker of params and keeps its row.
func (p *forkCLIPendingDB) deleteMarker(t *testing.T, params forkdb.InsertChatClientPendingCallParams) {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	deleted, err := p.fdb.DeleteChatClientPendingMarker(ctx, forkdb.DeleteChatClientPendingMarkerParams{
		ChatID: params.ChatID, AssistantMessageID: params.AssistantMessageID, ProviderCallID: params.ProviderCallID,
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted)
}

// replaceMarker replaces the marker of params with one that names the
// call as mutate changes it, and keeps the row of params. The insert needs
// a matching row, so it swaps the row for a while.
func (p *forkCLIPendingDB) replaceMarker(t *testing.T, params forkdb.InsertChatClientPendingCallParams, mutate func(*forkdb.InsertChatClientPendingCallParams)) {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	p.deleteMarker(t, params)
	mutated := params
	mutate(&mutated)
	p.replaceRow(t, params, func(r *forkdb.InsertChatClientPendingCallParams) { *r = mutated })
	_, err := p.fdb.InsertChatClientPendingMarker(ctx, forkCLIMarkerParams(mutated))
	require.NoError(t, err)
	p.replaceRow(t, mutated, func(r *forkdb.InsertChatClientPendingCallParams) { *r = params })
}

// deleteRow deletes the row of params and keeps its marker, as dbcrypt
// delete does to the payload.
func (p *forkCLIPendingDB) deleteRow(t *testing.T, params forkdb.InsertChatClientPendingCallParams) {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	deleted, err := p.fdb.DeleteChatClientPendingCall(ctx, forkdb.DeleteChatClientPendingCallParams{
		ChatID: params.ChatID, AssistantMessageID: params.AssistantMessageID, ProviderCallID: params.ProviderCallID,
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted)
}

func forkCLIMarkerParams(params forkdb.InsertChatClientPendingCallParams) forkdb.InsertChatClientPendingMarkerParams {
	return forkdb.InsertChatClientPendingMarkerParams{
		Now: params.Now, ChatID: params.ChatID, AssistantMessageID: params.AssistantMessageID,
		ProviderCallID: params.ProviderCallID, OriginalInputDigest: params.OriginalInputDigest,
	}
}

// forkCLIPersistedCall is the only call of the last step as the store
// returns it.
func forkCLIPersistedCall(t *testing.T, history []database.ChatMessage) fantasy.ToolCallContent {
	t.Helper()
	calls, _, _, err := lastStepToolCalls(history)
	require.NoError(t, err)
	require.Len(t, calls, 1)
	return calls[0]
}

// newForkCLIPendingChatFixture is newForkCLIClientPendingFixture with a
// snapshot of chat.
func newForkCLIPendingChatFixture(t *testing.T, sdk *forkCLISDKTool, respond func(forkCLIHookEvent) (int, string), chat database.Chat) forkCLIPreflightFixture {
	t.Helper()
	f, d := newForkCLIClientPendingFixture(t, sdk, respond)
	d.Env.Chat = chat
	snap, err := d.snapshot()
	require.NoError(t, err)
	f.snap = snap
	return f
}

// forkCLICountingStore counts the reads of a chat's history.
type forkCLICountingStore struct {
	database.Store
	reads *atomic.Int64
}

func (s forkCLICountingStore) GetChatMessagesForPromptByChatID(ctx context.Context, chatID uuid.UUID) ([]database.ChatMessage, error) {
	s.reads.Add(1)
	return s.Store.GetChatMessagesForPromptByChatID(ctx, chatID)
}

// forkCLICountingPendingStore counts the reads of a pending row.
type forkCLICountingPendingStore struct {
	forkdb.Store
	reads *atomic.Int64
}

func (s forkCLICountingPendingStore) GetChatClientPendingCall(ctx context.Context, arg forkdb.GetChatClientPendingCallParams) (forkdb.ChatClientPendingCall, error) {
	s.reads.Add(1)
	return s.Store.GetChatClientPendingCall(ctx, arg)
}

func forkCLIDigest(input string) []byte {
	digest := sha256.Sum256([]byte(input))
	return digest[:]
}

// forkCLIFailingPendingStore fails every read of a pending row, as dbcrypt
// does once the key of the row is deleted.
type forkCLIFailingPendingStore struct {
	forkdb.Store
	err error
}

func (s forkCLIFailingPendingStore) GetChatClientPendingCall(context.Context, forkdb.GetChatClientPendingCallParams) (forkdb.ChatClientPendingCall, error) {
	return forkdb.ChatClientPendingCall{}, s.err
}

// TestForkCLIClientPendingRowRoundTrip binds an admitted client control
// action to the bash call as the store holds it, writes the row, reloads it
// from the store and compares the result with clientPending and with the
// direct dynamic path for the same SDK tool.
func TestForkCLIClientPendingRowRoundTrip(t *testing.T) {
	t.Parallel()
	store := newForkCLIPendingDB(t)
	const want = `{"name":"` + forkCLIPrivateArg + `","count":2}`
	cases := []struct {
		name     string
		command  string
		override string
	}{
		{name: "Inline", command: `coder tool sdk_tool --json '` + want + `'`},
		{name: "JSONRewrite", command: `coder tool sdk_tool --json '{"name":"a","count":1}'`, override: `coder tool sdk_tool --json '` + want + `'`},
		{name: "FlagRewrite", command: `coder tool sdk_tool --name a --count 1`, override: `coder tool sdk_tool --name ` + forkCLIPrivateArg + ` --count 2`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			sdk := newForkCLISDKTool()
			var respond func(forkCLIHookEvent) (int, string)
			if tc.override != "" {
				respond = func(forkCLIHookEvent) (int, string) {
					return http.StatusOK, forkCLIAllowOverride(forkCLIOverrideCommand(t, tc.override))
				}
			}
			chat := store.chat(t)
			f := newForkCLIPendingChatFixture(t, sdk, respond, chat)

			call := forkCLIBashCall(forkCLIShellJSON(t, tc.command))
			msg := store.assistant(t, chat.ID, call)
			history := store.history(t, chat.ID)
			persisted := forkCLIPersistedCall(t, history)
			// jsonb respaces the input, so the store does not return the
			// bytes the model sent.
			require.Equal(t, call.ToolCallID, persisted.ToolCallID)
			require.Equal(t, forkCLIBashToolName, persisted.ToolName)
			require.NotEqual(t, call.Input, persisted.Input)
			require.JSONEq(t, call.Input, persisted.Input)

			plan := f.snap.preflightShell(ctx, f.hooks, forkCLIShellDetached, call)
			require.Equal(t, forkCLIControlClient, plan.Decision.Route)
			inMemory, err := f.snap.clientPending(forkCLIPendingHistory(t, []fantasy.ToolCallContent{call}), call, plan)
			require.NoError(t, err)

			params, err := f.snap.clientPendingRow(ctx, store.db, chat.ID, msg.ID, call, plan, dbtime.Now())
			require.NoError(t, err)
			require.Equal(t, chat.ID, params.ChatID)
			require.Equal(t, msg.ID, params.AssistantMessageID)
			require.Equal(t, call.ToolCallID, params.ProviderCallID)
			require.Equal(t, "sdk_tool", params.ToolName)
			require.Equal(t, inMemory.Args, params.Args)
			require.False(t, params.ArgsKeyID.Valid)
			// The digest is of the input the store returns.
			require.Equal(t, forkCLIDigest(persisted.Input), params.OriginalInputDigest)
			require.NotEqual(t, forkCLIDigest(call.Input), params.OriginalInputDigest)
			store.insertPending(t, params)

			got, err := f.snap.reloadClientPending(ctx, store.fdb, chat.ID, history)
			require.NoError(t, err)
			require.Equal(t, forkCLIClientPendingCall{AssistantMessageID: msg.ID, Client: inMemory, Persisted: persisted}, got)
			// The client runs the dynamic tool, and the history keeps bash.
			require.Equal(t, "sdk_tool", got.Client.ToolName)
			require.Equal(t, forkCLIBashToolName, got.Persisted.ToolName)
			require.Equal(t, got.Client.ToolCallID, got.Persisted.ToolCallID)

			direct := fantasy.ToolCallContent{ToolCallID: "call_direct", ToolName: "sdk_tool", Input: want}
			_, directPending, _, err := unresolvedToolCallsFromHistory(forkCLIPendingHistory(t, []fantasy.ToolCallContent{direct}), f.snap.env.DynamicToolNames)
			require.NoError(t, err)
			require.Len(t, directPending, 1)
			require.Equal(t, directPending[0].ToolName, got.Client.ToolName)
			require.JSONEq(t, directPending[0].Args, got.Client.Args)
			stream := forkCLIStreamCalls(t, got.Client)
			directStream := forkCLIStreamCalls(t, directPending...)
			require.Equal(t, call.ToolCallID, stream[0].ToolCallID)
			require.Equal(t, directStream[0].ToolName, stream[0].ToolName)
			require.Equal(t, sdk.run(t, directStream), sdk.run(t, stream))
			require.Equal(t, []forkCLISDKArgs{{Name: forkCLIPrivateArg, Count: 2}, {Name: forkCLIPrivateArg, Count: 2}}, sdk.recorded())

			// The hooks ran once, in preflightShell. Nothing ran on the
			// server, and the history still holds the local bash call.
			require.Len(t, f.consumer.recorded(), 1)
			requireForkCLINoneRan(t, f.tools)
			local, stillPending, _, err := unresolvedToolCallsFromHistory(store.history(t, chat.ID), f.snap.env.DynamicToolNames)
			require.NoError(t, err)
			require.Empty(t, stillPending)
			require.Equal(t, []fantasy.ToolCallContent{persisted}, local)
		})
	}
}

// TestForkCLIClientPendingRowRejects binds nothing unless the persisted
// history of the chat ends in the call as its only, unanswered tool call
// and the plan admits it as a client control action.
func TestForkCLIClientPendingRowRejects(t *testing.T) {
	t.Parallel()
	store := newForkCLIPendingDB(t)
	const command = `coder tool sdk_tool --json '{"name":"` + forkCLIPrivateArg + `","count":2}'`
	other := fantasy.ToolCallContent{ToolCallID: "call_other", ToolName: "read_file", Input: `{"path":"a"}`}
	type input struct {
		chatID    uuid.UUID
		messageID int64
		call      fantasy.ToolCallContent
		plan      forkCLIShellPlan
	}
	cases := []struct {
		name  string
		setup func(t *testing.T, chat database.Chat, in *input)
	}{
		{name: "NoAssistantMessage", setup: func(t *testing.T, chat database.Chat, _ *input) {
			store.message(t, chat.ID, database.ChatMessageRoleUser, codersdk.ChatMessageText("hi"))
		}},
		{name: "Answered", setup: func(t *testing.T, chat database.Chat, in *input) {
			in.messageID = store.assistant(t, chat.ID, in.call).ID
			store.answer(t, chat.ID, in.call)
		}},
		{name: "WithLocalCall", setup: func(t *testing.T, chat database.Chat, in *input) {
			in.messageID = store.assistant(t, chat.ID, in.call, other).ID
		}},
		{name: "WithAnsweredCall", setup: func(t *testing.T, chat database.Chat, in *input) {
			in.messageID = store.assistant(t, chat.ID, other, in.call).ID
			store.answer(t, chat.ID, other)
		}},
		{name: "LaterStep", setup: func(t *testing.T, chat database.Chat, in *input) {
			store.assistant(t, chat.ID, in.call)
			store.answer(t, chat.ID, in.call)
			in.messageID = store.assistant(t, chat.ID, other).ID
		}},
		{name: "LaterBashStep", setup: func(t *testing.T, chat database.Chat, in *input) {
			store.assistant(t, chat.ID, in.call)
			store.answer(t, chat.ID, in.call)
			in.messageID = store.assistant(t, chat.ID, forkCLIBashCall(in.call.Input)).ID
		}},
		// A later step repeats the command under the same call ID. The
		// plan belongs to the earlier message, so its hook output must not
		// bind to the later one.
		{name: "LaterStepSameCall", setup: func(t *testing.T, chat database.Chat, in *input) {
			in.messageID = store.assistant(t, chat.ID, in.call).ID
			store.answer(t, chat.ID, in.call)
			store.assistant(t, chat.ID, in.call)
			require.Equal(t, in.call.ToolCallID, forkCLIPersistedCall(t, store.history(t, chat.ID)).ToolCallID)
		}},
		{name: "OtherMessageID", setup: func(t *testing.T, chat database.Chat, in *input) {
			in.messageID = store.assistant(t, chat.ID, in.call).ID + 1
		}},
		{name: "Deleted", setup: func(t *testing.T, chat database.Chat, in *input) {
			msg := store.assistant(t, chat.ID, in.call)
			in.messageID = msg.ID
			store.softDelete(t, msg)
		}},
		{name: "OtherPersistedInput", setup: func(t *testing.T, chat database.Chat, in *input) {
			edited := in.call
			edited.Input = forkCLIShellJSON(t, `coder tool sdk_tool --json '{"name":"z","count":9}'`)
			in.messageID = store.assistant(t, chat.ID, edited).ID
		}},
		{name: "OtherPersistedID", setup: func(t *testing.T, chat database.Chat, in *input) {
			moved := in.call
			moved.ToolCallID = "call_else"
			in.messageID = store.assistant(t, chat.ID, moved).ID
		}},
		{name: "OtherChat", setup: func(t *testing.T, chat database.Chat, in *input) {
			in.messageID = store.assistant(t, chat.ID, in.call).ID
			in.chatID = store.chat(t).ID
		}},
		{name: "PlanNotFromPreflight", setup: func(t *testing.T, chat database.Chat, in *input) {
			in.messageID = store.assistant(t, chat.ID, in.call).ID
			in.plan = forkCLIShellPlan{Preflight: in.plan.Preflight, Decision: in.plan.Decision}
		}},
		{name: "PlanForOtherCall", setup: func(t *testing.T, chat database.Chat, in *input) {
			in.messageID = store.assistant(t, chat.ID, in.call).ID
			in.plan.Preflight.Call.ToolCallID = "call_else"
		}},
		{name: "ServerRouteLabel", setup: func(t *testing.T, chat database.Chat, in *input) {
			in.messageID = store.assistant(t, chat.ID, in.call).ID
			in.plan.Decision.Route = forkCLIControlServer
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			chat := store.chat(t)
			f := newForkCLIPendingChatFixture(t, newForkCLISDKTool(), nil, chat)
			call := forkCLIBashCall(forkCLIShellJSON(t, command))
			in := input{chatID: chat.ID, call: call, plan: f.snap.preflightShell(ctx, f.hooks, forkCLIShellDetached, call)}
			require.Equal(t, forkCLIControlClient, in.plan.Decision.Route, "the case must start from an admitted client action")
			tc.setup(t, chat, &in)

			params, err := f.snap.clientPendingRow(ctx, store.db, in.chatID, in.messageID, in.call, in.plan, dbtime.Now())

			require.Error(t, err)
			require.NotContains(t, err.Error(), forkCLIPrivateArg)
			require.Equal(t, forkdb.InsertChatClientPendingCallParams{}, params)
			require.Len(t, f.consumer.recorded(), 1)
			requireForkCLINoneRan(t, f.tools)
		})
	}
}

// TestForkCLIClientPendingReloadRejects rebuilds nothing from a pending row
// unless the row, the persisted call and this turn's tools still agree.
// Every failure is an error without the args, and runs no hook.
func TestForkCLIClientPendingReloadRejects(t *testing.T) {
	t.Parallel()
	store := newForkCLIPendingDB(t)
	const command = `coder tool sdk_tool --json '{"name":"` + forkCLIPrivateArg + `","count":2}'`
	other := fantasy.ToolCallContent{ToolCallID: "call_other", ToolName: "read_file", Input: `{"path":"a"}`}
	type env struct {
		chat   database.Chat
		call   fantasy.ToolCallContent
		msg    database.ChatMessage
		params forkdb.InsertChatClientPendingCallParams
	}
	type input struct {
		snap     *forkCLISnapshot
		fdb      forkdb.Store
		chatID   uuid.UUID
		messages []database.ChatMessage
	}
	cases := []struct {
		name   string
		want   string
		mutate func(t *testing.T, e env, in *input)
	}{
		// The marker is gone and the row is kept.
		{name: "MarkerDeleted", want: "no pending marker", mutate: func(t *testing.T, e env, _ *input) {
			store.deleteMarker(t, e.params)
		}},
		{name: "MarkerOtherProviderCallID", want: "marker is for another call", mutate: func(t *testing.T, e env, _ *input) {
			store.replaceMarker(t, e.params, func(p *forkdb.InsertChatClientPendingCallParams) { p.ProviderCallID = "call_else" })
		}},
		{name: "MarkerModelInputDigest", want: "marker is for another input", mutate: func(t *testing.T, e env, _ *input) {
			store.replaceMarker(t, e.params, func(p *forkdb.InsertChatClientPendingCallParams) {
				p.OriginalInputDigest = forkCLIDigest(e.call.Input)
			})
		}},
		// A row the store no longer holds, as after its key is deleted
		// with dbcrypt delete. The marker survives it.
		{name: "RowDeleted", want: "no pending row", mutate: func(t *testing.T, e env, _ *input) {
			ctx := testutil.Context(t, testutil.WaitShort)
			_, err := store.fdb.DeleteChatClientPendingCall(ctx, forkdb.DeleteChatClientPendingCallParams{
				ChatID: e.chat.ID, AssistantMessageID: e.msg.ID, ProviderCallID: e.call.ToolCallID,
			})
			require.NoError(t, err)
		}},
		// The digest of the input the model sent, before the store
		// respaced it.
		{name: "ModelInputDigest", mutate: func(t *testing.T, e env, _ *input) {
			store.replaceRow(t, e.params, func(p *forkdb.InsertChatClientPendingCallParams) {
				p.OriginalInputDigest = forkCLIDigest(e.call.Input)
			})
		}},
		{name: "OtherProviderCallID", mutate: func(t *testing.T, e env, _ *input) {
			store.replaceRow(t, e.params, func(p *forkdb.InsertChatClientPendingCallParams) { p.ProviderCallID = "call_else" })
		}},
		{name: "Answered", mutate: func(t *testing.T, e env, in *input) {
			store.answer(t, e.chat.ID, e.call)
			in.messages = store.history(t, e.chat.ID)
		}},
		{name: "LaterStep", mutate: func(t *testing.T, e env, in *input) {
			store.answer(t, e.chat.ID, e.call)
			store.assistant(t, e.chat.ID, forkCLIBashCall(e.call.Input))
			in.messages = store.history(t, e.chat.ID)
		}},
		{name: "MessageDeleted", mutate: func(t *testing.T, e env, in *input) {
			store.softDelete(t, e.msg)
			in.messages = store.history(t, e.chat.ID)
		}},
		// A history read before the message was deleted.
		{name: "StaleHistory", mutate: func(t *testing.T, e env, _ *input) {
			store.softDelete(t, e.msg)
		}},
		// A hand-made row for a step that also holds a local call.
		{name: "MixedBatch", mutate: func(t *testing.T, e env, in *input) {
			store.answer(t, e.chat.ID, e.call)
			next := forkCLIBashCall(e.call.Input)
			mixed := store.assistant(t, e.chat.ID, next, other)
			in.messages = store.history(t, e.chat.ID)
			calls, _, _, err := lastStepToolCalls(in.messages)
			require.NoError(t, err)
			require.Len(t, calls, 2)
			params := e.params
			params.AssistantMessageID, params.ProviderCallID = mixed.ID, next.ToolCallID
			params.OriginalInputDigest = forkCLIDigest(calls[0].Input)
			store.insertPending(t, params)
		}},
		// The history check refuses it before the store is read.
		{name: "OtherChatMessages", mutate: func(t *testing.T, _ env, in *input) {
			in.chatID = store.chat(t).ID
			_, _, err := forkCLIClientPendingOriginal(in.chatID, in.messages)
			require.ErrorContains(t, err, "another chat")
		}},
		// Another chat that holds the same call has no row.
		{name: "OtherChat", mutate: func(t *testing.T, e env, in *input) {
			otherChat := store.chat(t)
			store.assistant(t, otherChat.ID, e.call)
			in.chatID, in.messages = otherChat.ID, store.history(t, otherChat.ID)
		}},
		// An edit deletes the message and persists a new one with the same
		// call ID and another input. A row with the digest of the old input
		// does not serve it.
		{name: "EditedCall", mutate: func(t *testing.T, e env, in *input) {
			store.softDelete(t, e.msg)
			edited := e.call
			edited.Input = forkCLIShellJSON(t, `coder tool sdk_tool --json '{"name":"z","count":9}'`)
			msg := store.assistant(t, e.chat.ID, edited)
			params := e.params
			params.AssistantMessageID = msg.ID
			store.insertPending(t, params)
			in.messages = store.history(t, e.chat.ID)
		}},
		{name: "ToolNotInTurn", mutate: func(t *testing.T, e env, in *input) {
			in.snap = newForkCLIPreflightFixture(t, nil, func(d *forkCLIDispatcher) { d.Env.Chat = e.chat }).snap
		}},
		{name: "LocalToolRow", mutate: func(t *testing.T, e env, _ *input) {
			store.replaceRow(t, e.params, func(p *forkdb.InsertChatClientPendingCallParams) { p.ToolName = "read_file" })
		}},
		{name: "ServerToolRow", mutate: func(t *testing.T, e env, _ *input) {
			store.replaceRow(t, e.params, func(p *forkdb.InsertChatClientPendingCallParams) { p.ToolName = "create_workspace" })
		}},
		{name: "UnknownToolRow", mutate: func(t *testing.T, e env, _ *input) {
			store.replaceRow(t, e.params, func(p *forkdb.InsertChatClientPendingCallParams) { p.ToolName = "gone" })
		}},
		// An encrypted row read without dbcrypt returns the ciphertext.
		{name: "CiphertextRow", mutate: func(t *testing.T, e env, _ *input) {
			ctx := testutil.Context(t, testutil.WaitShort)
			digest := "key-" + uuid.NewString()
			require.NoError(t, store.db.InsertDBCryptKey(ctx, database.InsertDBCryptKeyParams{Number: 1, ActiveKeyDigest: digest, Test: "test"}))
			store.replaceRow(t, e.params, func(p *forkdb.InsertChatClientPendingCallParams) {
				p.Args = base64.StdEncoding.EncodeToString([]byte(p.Args))
				p.ArgsKeyID = sql.NullString{String: digest, Valid: true}
			})
		}},
		// dbcrypt fails the read of a row whose key is gone.
		{name: "DecryptFails", mutate: func(_ *testing.T, _ env, in *input) {
			in.fdb = forkCLIFailingPendingStore{Store: store.fdb, err: xerrors.New("decrypt failed")}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			chat := store.chat(t)
			f := newForkCLIPendingChatFixture(t, newForkCLISDKTool(), nil, chat)
			call := forkCLIBashCall(forkCLIShellJSON(t, command))
			msg := store.assistant(t, chat.ID, call)
			plan := f.snap.preflightShell(ctx, f.hooks, forkCLIShellDetached, call)
			params, err := f.snap.clientPendingRow(ctx, store.db, chat.ID, msg.ID, call, plan, dbtime.Now())
			require.NoError(t, err)
			store.insertPending(t, params)
			in := input{snap: f.snap, fdb: store.fdb, chatID: chat.ID, messages: store.history(t, chat.ID)}
			_, err = in.snap.reloadClientPending(ctx, in.fdb, in.chatID, in.messages)
			require.NoError(t, err, "the case must start from a row that reloads")

			tc.mutate(t, env{chat: chat, call: call, msg: msg, params: params}, &in)
			got, err := in.snap.reloadClientPending(ctx, in.fdb, in.chatID, in.messages)

			require.Error(t, err)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
			}
			require.NotContains(t, err.Error(), forkCLIPrivateArg)
			require.Equal(t, forkCLIClientPendingCall{}, got)
			require.Len(t, f.consumer.recorded(), 1)
			requireForkCLINoneRan(t, f.tools)
		})
	}
}

// TestForkCLIClientPendingForeignSnapshot binds and reloads nothing under a
// snapshot of another chat or of no chat, even when both chats hold the same
// bash call under the same ID and offer the same dynamic tools. The refusal
// comes before any read of the store.
func TestForkCLIClientPendingForeignSnapshot(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	store := newForkCLIPendingDB(t)
	const command = `coder tool sdk_tool --json '{"name":"` + forkCLIPrivateArg + `","count":2}'`
	call := forkCLIBashCall(forkCLIShellJSON(t, command))
	chatA, chatB := store.chat(t), store.chat(t)
	msgA := store.assistant(t, chatA.ID, call)
	msgB := store.assistant(t, chatB.ID, call)
	historyA, historyB := store.history(t, chatA.ID), store.history(t, chatB.ID)
	require.Equal(t, forkCLIPersistedCall(t, historyA), forkCLIPersistedCall(t, historyB))

	sdk := newForkCLISDKTool()
	// The three snapshots come from one dispatcher and differ only in the
	// chat, so they share one catalog and one policy digest. Each has its own
	// hooks.
	base, d := newForkCLIClientPendingFixture(t, sdk, nil)
	bind := func(chat database.Chat) forkCLIPreflightFixture {
		d.Env.Chat = chat
		snap, err := d.snapshot()
		require.NoError(t, err)
		trigger, consumer := newForkCLIHookTrigger(t, nil)
		return forkCLIPreflightFixture{snap: snap, tools: base.tools, hooks: newForkCLIShellHooks(trigger), consumer: consumer}
	}
	a, b, none := bind(chatA), bind(chatB), bind(database.Chat{})
	require.Equal(t, uuid.Nil, none.snap.env.Chat.ID)
	require.Equal(t, a.snap.digest, b.snap.digest)
	require.Equal(t, a.snap.digest, none.snap.digest)
	require.Equal(t, a.snap.catalog, b.snap.catalog)
	t.Cleanup(func() {
		// The hooks ran once per snapshot, in preflightShell, and no tool
		// ran.
		for _, f := range []forkCLIPreflightFixture{a, b, none} {
			require.Len(t, f.consumer.recorded(), 1)
		}
		requireForkCLINoneRan(t, base.tools)
		require.Empty(t, base.consumer.recorded())
	})

	// Each chat binds and reloads its own row under its own snapshot.
	plans := map[uuid.UUID]forkCLIShellPlan{}
	for _, own := range []struct {
		f       forkCLIPreflightFixture
		chat    database.Chat
		msg     database.ChatMessage
		history []database.ChatMessage
	}{{a, chatA, msgA, historyA}, {b, chatB, msgB, historyB}} {
		plan := own.f.snap.preflightShell(ctx, own.f.hooks, forkCLIShellDetached, call)
		require.Equal(t, forkCLIControlClient, plan.Decision.Route)
		plans[own.chat.ID] = plan
		params, err := own.f.snap.clientPendingRow(ctx, store.db, own.chat.ID, own.msg.ID, call, plan, dbtime.Now())
		require.NoError(t, err)
		store.insertPending(t, params)
		_, err = own.f.snap.reloadClientPending(ctx, store.fdb, own.chat.ID, own.history)
		require.NoError(t, err)
	}
	nonePlan := none.snap.preflightShell(ctx, none.hooks, forkCLIShellDetached, call)
	require.Equal(t, forkCLIControlClient, nonePlan.Decision.Route)

	cases := []struct {
		name    string
		f       forkCLIPreflightFixture
		plan    forkCLIShellPlan
		chatID  uuid.UUID
		msgID   int64
		history []database.ChatMessage
	}{
		{name: "ChatAOnChatB", f: a, plan: plans[chatA.ID], chatID: chatB.ID, msgID: msgB.ID, history: historyB},
		{name: "ChatBOnChatA", f: b, plan: plans[chatB.ID], chatID: chatA.ID, msgID: msgA.ID, history: historyA},
		{name: "NoChatOnChatB", f: none, plan: nonePlan, chatID: chatB.ID, msgID: msgB.ID, history: historyB},
		{name: "NoChatOnZeroID", f: none, plan: nonePlan, chatID: uuid.Nil, msgID: msgB.ID, history: historyB},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			var reads, rowReads atomic.Int64
			db := forkCLICountingStore{Store: store.db, reads: &reads}
			fdb := forkCLICountingPendingStore{Store: store.fdb, reads: &rowReads}

			params, err := tc.f.snap.clientPendingRow(ctx, db, tc.chatID, tc.msgID, call, tc.plan, dbtime.Now())
			require.Error(t, err)
			require.NotContains(t, err.Error(), forkCLIPrivateArg)
			require.Equal(t, forkdb.InsertChatClientPendingCallParams{}, params)

			got, err := tc.f.snap.reloadClientPending(ctx, fdb, tc.chatID, tc.history)
			require.Error(t, err)
			require.NotContains(t, err.Error(), forkCLIPrivateArg)
			require.Equal(t, forkCLIClientPendingCall{}, got)

			// The snapshot's chat is checked before the store is read.
			require.Zero(t, reads.Load())
			require.Zero(t, rowReads.Load())
		})
	}
}

// TestForkCLISameJSON compares JSON values as the store may rewrite them.
func TestForkCLISameJSON(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		a, b string
		same bool
	}{
		{name: "Spacing", a: `{"b":1,"a":"x"}`, b: `{"a": "x", "b": 1}`, same: true},
		{name: "Escape", a: `{"a":"\u0041"}`, b: `{"a":"A"}`, same: true},
		{name: "OtherValue", a: `{"a":"x"}`, b: `{"a":"y"}`},
		{name: "ExtraKey", a: `{"a":"x"}`, b: `{"a":"x","b":1}`},
		{name: "NumberRewrite", a: `{"a":1e2}`, b: `{"a":100}`},
		{name: "TrailingData", a: `{"a":"x"}{}`, b: `{"a":"x"}`},
		{name: "Invalid", a: `{"a":`, b: `{"a":`},
		{name: "Empty", a: ``, b: ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.same, forkCLISameJSON(tc.a, tc.b))
			require.Equal(t, tc.same, forkCLISameJSON(tc.b, tc.a))
		})
	}
}
