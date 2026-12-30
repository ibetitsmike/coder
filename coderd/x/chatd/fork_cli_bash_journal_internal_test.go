package chatd

import (
	"context"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

// forkCLIScriptJournalHarness is a forkCLIScriptHarness whose turn journals
// its script calls, on a running chat that a task owns.
type forkCLIScriptJournalHarness struct {
	*forkCLIScriptHarness
	db      database.Store
	machine *chatstate.ChatMachine
	input   chatWorkerTaskStartInput
	msg     database.ChatMessage
	ran     *atomic.Int32
}

func newForkCLIScriptJournalHarness(t *testing.T) *forkCLIScriptJournalHarness {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	db, ps := dbtestutil.NewDB(t)
	chat := dbgen.Chat(t, db, database.Chat{
		OrganizationID:    dbgen.Organization(t, db, database.Organization{}).ID,
		OwnerID:           dbgen.User(t, db, database.User{}).ID,
		LastModelConfigID: dbgen.ChatModelConfig(t, db, database.ChatModelConfig{}).ID,
	})
	msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	worker, runner := uuid.New(), uuid.New()
	_, err := db.UpdateChatExecutionState(ctx, database.UpdateChatExecutionStateParams{
		ID:       chat.ID,
		Status:   database.ChatStatusRunning,
		WorkerID: uuid.NullUUID{UUID: worker, Valid: true},
		RunnerID: uuid.NullUUID{UUID: runner, Valid: true},
	})
	require.NoError(t, err)
	_, err = db.IncrementChatGenerationAttempt(ctx, chat.ID)
	require.NoError(t, err)
	chat, err = db.GetChatByID(ctx, chat.ID)
	require.NoError(t, err)

	ran := &atomic.Int32{}
	h := newForkCLIScriptHarness(t, nil, func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		ran.Add(1)
		return fantasy.NewTextResponse("contents"), nil
	})
	h.chat = chat
	h.prepared.Chat = chat
	h.prepared.Messages = []database.ChatMessage{msg}
	h.agent.bridge.chatID = chat.ID
	h.prepared.forkCLI.script.Journal = &forkCLIJournalScope{Store: db}
	return &forkCLIScriptJournalHarness{
		forkCLIScriptHarness: h,
		db:                   db,
		machine:              chatstate.NewChatMachine(db, ps, chat.ID),
		input: chatWorkerTaskStartInput{
			ChatID: chat.ID, WorkerID: worker, RunnerID: runner,
			HistoryVersion: chat.HistoryVersion, GenerationAttempt: chat.GenerationAttempt,
		},
		msg: msg,
		ran: ran,
	}
}

// step starts a generation step of the task on the chat's assistant
// message.
func (h *forkCLIScriptJournalHarness) step(ctx context.Context, calls ...fantasy.ToolCallContent) context.Context {
	decision := generationDecision{localToolCalls: calls, toolCallMessageID: h.msg.ID}
	stepCtx, end := h.s.forkCLIScriptContext(ctx, h.machine, h.input, h.prepared, decision, generationAttempt{number: h.input.GenerationAttempt}, calls)
	h.t.Cleanup(end)
	return stepCtx
}

// nestedCalls is every journal row of the chat.
func (h *forkCLIScriptJournalHarness) nestedCalls(ctx context.Context) []forkdb.ChatNestedCall {
	h.t.Helper()
	store, err := forkdb.From(h.db)
	require.NoError(h.t, err)
	rows, err := store.ListChatNestedCalls(ctx, forkdb.ListChatNestedCallsParams{ChatID: h.chat.ID, LimitCount: 100})
	require.NoError(h.t, err)
	return rows
}

// TestForkCLIScriptJournalReplay runs a bash call again with the same tool
// call ID, as a retry of the step does, on an agent that lost the launch,
// so the script runs again and sends the same call again. The journal
// replays the call: the tool and its hooks do not run again, and the step
// charges nothing for it.
func TestForkCLIScriptJournalReplay(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptJournalHarness(t)
	requestID := uuid.New()
	results := make(chan forkclitool.CallResult, 2)
	h.agent.output = func(context.Context, string, *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
		peer := h.peer(ctx)
		results <- forkCLIBridgeResult[forkclitool.CallResult](t, peer.do(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(requestID, "read_file", `{}`)))
		return workspacesdk.ProcessOutputResponse{Output: "ok", ExitCode: forkCLIScriptExit(0)}, nil
	}
	call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))

	id := uuid.New()
	firstCtx := h.step(ctx, call)
	require.True(t, forkCLIScriptExecuteResult(t, h.run(firstCtx, id, call)).Success)
	first := testutil.RequireReceive(ctx, t, results)
	require.Equal(t, forkclitool.CallCompleted, first.Status)
	require.NotEmpty(t, forkCLIScriptReportOf(firstCtx, t, call.ToolCallID).hookResults)

	h.agent.mu.Lock()
	delete(h.agent.launched, id.String())
	h.agent.mu.Unlock()
	// The server starts no such call again, so this is a first attempt too.
	secondCtx := h.step(ctx, call)
	require.True(t, forkCLIScriptExecuteResult(t, h.run(secondCtx, id, call)).Success)
	second := testutil.RequireReceive(ctx, t, results)
	require.Equal(t, first, second, "the retry replays the recorded outcome")

	report := forkCLIScriptReportOf(secondCtx, t, call.ToolCallID)
	require.NoError(t, report.err)
	require.Empty(t, report.hookResults)
	require.Zero(t, report.uncovered)
	require.EqualValues(t, 1, h.ran.Load(), "the tool ran once")
	require.NoError(t, forkCLIStepFenceError(secondCtx))

	rows := h.nestedCalls(ctx)
	require.Len(t, rows, 1)
	require.Equal(t, requestID, rows[0].RequestID)
	require.Equal(t, call.ToolCallID, rows[0].ProviderCallID)
	require.Equal(t, h.msg.ID, rows[0].AssistantMessageID)
	require.Equal(t, string(forkclitool.EventCompleted), rows[0].State)
}

// TestForkCLIScriptJournalLostFence moves the chat's generation on while a
// script runs. The script's call is refused without running, the process
// is not killed, the step commits nothing, and the next bash call of the
// step starts nothing.
func TestForkCLIScriptJournalLostFence(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptJournalHarness(t)
	frames := make(chan forkclitool.Frame, 1)
	h.agent.output = func(context.Context, string, *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
		peer := h.peer(ctx)
		_, err := h.db.IncrementChatGenerationAttempt(ctx, h.chat.ID)
		require.NoError(t, err)
		peer.send(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "read_file", `{}`))
		// The bridge may answer the call or close the stream first.
		select {
		case frame := <-peer.frames:
			frames <- frame
		case <-peer.status:
		case <-ctx.Done():
		}
		return workspacesdk.ProcessOutputResponse{Output: "partial", Running: true, TimedOut: true}, nil
	}
	call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
	next := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
	next.ToolCallID = "call_next"
	stepCtx := h.step(ctx, call, next)

	h.run(stepCtx, uuid.New(), call)
	select {
	case frame := <-frames:
		result := forkCLIBridgeResult[forkclitool.CallResult](t, frame)
		require.Equal(t, forkclitool.CallCanceled, result.Status)
	default:
	}
	require.Error(t, forkCLIStepFenceError(stepCtx))
	require.Zero(t, h.ran.Load(), "the call did not run")
	require.Empty(t, h.consumer.recorded(), "no hook ran")
	require.Empty(t, h.nestedCalls(ctx))

	resp := h.run(stepCtx, uuid.New(), next)
	require.True(t, resp.IsError, resp.Content)

	h.agent.mu.Lock()
	defer h.agent.mu.Unlock()
	require.Empty(t, h.agent.signals, "the process is not killed")
	require.Len(t, h.agent.launched, 1, "the next bash call started nothing")
}
