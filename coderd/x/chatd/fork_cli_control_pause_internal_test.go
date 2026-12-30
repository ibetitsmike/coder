package chatd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// forkCLIPauseStore counts the journal reads of the store and fails them
// with err when it is set.
type forkCLIPauseStore struct {
	database.Store
	reads *atomic.Int32
	err   error
}

func newForkCLIPauseStore(db database.Store, err error) forkCLIPauseStore {
	return forkCLIPauseStore{Store: db, reads: &atomic.Int32{}, err: err}
}

func (s forkCLIPauseStore) ForkUnwrap() database.Store { return s.Store }

func (s forkCLIPauseStore) ForkWrap(inner forkdb.Store) forkdb.Store {
	return forkCLIPauseForkStore{Store: inner, reads: s.reads, err: s.err}
}

type forkCLIPauseForkStore struct {
	forkdb.Store
	reads *atomic.Int32
	err   error
}

func (s forkCLIPauseForkStore) GetChatNestedCall(ctx context.Context, arg forkdb.GetChatNestedCallParams) (forkdb.ChatNestedCall, error) {
	s.reads.Add(1)
	if s.err != nil {
		return forkdb.ChatNestedCall{}, s.err
	}
	return s.Store.GetChatNestedCall(ctx, arg)
}

// forkCLIPauseRow is a history row with parts.
func forkCLIPauseRow(t *testing.T, id int64, role database.ChatMessageRole, parts ...codersdk.ChatMessagePart) database.ChatMessage {
	t.Helper()
	content, err := chatprompt.MarshalParts(parts)
	require.NoError(t, err)
	return database.ChatMessage{
		ID:             id,
		Role:           role,
		Visibility:     database.ChatMessageVisibilityBoth,
		Content:        content,
		ContentVersion: chatprompt.CurrentContentVersion,
	}
}

func forkCLIPauseCall(t *testing.T, id, command string) codersdk.ChatMessagePart {
	t.Helper()
	return codersdk.ChatMessageToolCall(id, forkCLIBashToolName, json.RawMessage(forkCLIShellJSON(t, command)))
}

func forkCLIPauseResult(id string, isError bool) codersdk.ChatMessagePart {
	return codersdk.ChatMessageToolResult(id, forkCLIBashToolName, json.RawMessage(`"ok"`), isError, false)
}

// forkCLIPauseTurn is a turn of chat whose assistant row msgID ran command
// through the bash call call_bash.
func forkCLIPauseTurn(t *testing.T, msgID int64, command string) []database.ChatMessage {
	t.Helper()
	return []database.ChatMessage{
		forkCLIPauseRow(t, msgID-1, database.ChatMessageRoleUser, codersdk.ChatMessageText("hi")),
		forkCLIPauseRow(t, msgID, database.ChatMessageRoleAssistant, forkCLIPauseCall(t, "call_bash", command)),
		forkCLIPauseRow(t, msgID+1, database.ChatMessageRoleTool, forkCLIPauseResult("call_bash", false)),
	}
}

// forkCLIPauseJournal records a final control action of name for the bash
// call callID of the assistant row msgID.
func forkCLIPauseJournal(ctx context.Context, t *testing.T, db database.Store, chat database.Chat, msgID int64, callID, toolID, state, result string, input json.RawMessage) {
	t.Helper()
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	requestID := forkCLIControlRequestID(chat.ID, msgID, callID)
	now := time.Now()
	_, err = fdb.InsertChatNestedCall(ctx, forkdb.InsertChatNestedCallParams{
		RequestID:          requestID,
		ProviderCallID:     callID,
		ActorID:            chat.OwnerID,
		ToolID:             toolID,
		InputDigest:        forkclijournal.InputDigest(requestID, input),
		Input:              pqtype.NullRawMessage{RawMessage: input, Valid: true},
		Result:             pqtype.NullRawMessage{RawMessage: json.RawMessage(result), Valid: true},
		ResultDigest:       forkclijournal.InputDigest(requestID, json.RawMessage(result)),
		State:              state,
		Now:                now,
		FinishedAt:         sql.NullTime{Time: now, Valid: true},
		ChatID:             chat.ID,
		OrganizationID:     chat.OrganizationID,
		AssistantMessageID: msgID,
	})
	require.NoError(t, err)
}

// forkCLIPauseRewrite records, through the journal, a final control action
// of the builtin name for the bash call callID of the assistant row msgID
// that a pre tool use hook rewrote from requested to effective.
func forkCLIPauseRewrite(ctx context.Context, t *testing.T, db database.Store, chat database.Chat, msgID int64, callID, name string, requested, effective json.RawMessage) {
	t.Helper()
	j := forkclijournal.New(db, quartz.NewReal(), 0)
	key := forkclitool.JournalKey{
		OrganizationID:     chat.OrganizationID,
		ChatID:             chat.ID,
		AssistantMessageID: msgID,
		ProviderCallID:     callID,
		RequestID:          forkCLIControlRequestID(chat.ID, msgID, callID),
	}
	claim, err := j.Begin(ctx, forkclijournal.Start{
		Key:     key,
		ActorID: chat.OwnerID,
		ToolID:  forkCLIControlPauseToolID(name),
		Input:   requested,
		Owner:   uuid.New(),
	})
	require.NoError(t, err)
	require.Equal(t, forkclijournal.Dispatch, claim.Decision)
	_, err = j.RecordAdmission(ctx, key, claim.Fence, forkclijournal.Admission{Rewritten: true, RewrittenBy: "pre_tool_use", Input: effective})
	require.NoError(t, err)
	require.NoError(t, j.Finish(ctx, key, claim.Fence, forkclitool.CallResult{Status: forkclitool.CallCompleted}))
}

type forkCLIPauseMessage struct {
	role  database.ChatMessageRole
	parts []codersdk.ChatMessagePart
}

// forkCLIPauseInsert inserts msgs into chat and returns their IDs.
func forkCLIPauseInsert(ctx context.Context, t *testing.T, db database.Store, chat database.Chat, msgs ...forkCLIPauseMessage) []int64 {
	t.Helper()
	params := database.InsertChatMessagesParams{ChatID: chat.ID}
	for _, msg := range msgs {
		content, err := chatprompt.MarshalParts(msg.parts)
		require.NoError(t, err)
		params.CreatedBy = append(params.CreatedBy, chat.OwnerID)
		params.ModelConfigID = append(params.ModelConfigID, chat.LastModelConfigID)
		params.ReasoningEffort = append(params.ReasoningEffort, "")
		params.Role = append(params.Role, msg.role)
		params.Content = append(params.Content, string(content.RawMessage))
		params.ContentVersion = append(params.ContentVersion, chatprompt.CurrentContentVersion)
		params.Visibility = append(params.Visibility, database.ChatMessageVisibilityBoth)
		params.InputTokens = append(params.InputTokens, 0)
		params.OutputTokens = append(params.OutputTokens, 0)
		params.TotalTokens = append(params.TotalTokens, 0)
		params.ReasoningTokens = append(params.ReasoningTokens, 0)
		params.CacheCreationTokens = append(params.CacheCreationTokens, 0)
		params.CacheReadTokens = append(params.CacheReadTokens, 0)
		params.ContextLimit = append(params.ContextLimit, 0)
		params.Compressed = append(params.Compressed, false)
		params.RuntimeMs = append(params.RuntimeMs, 0)
	}
	rows, err := db.InsertChatMessages(ctx, params)
	require.NoError(t, err)
	ids := make([]int64, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	return ids
}

const forkCLIPauseAsk = `coder tool ask_user_question --json '{"questions":[{"header":"h","question":"q?","options":[{"label":"a"},{"label":"b"}]}]}'`

// TestForkCLIControlPausePlanMode asks the question of a plan mode chat
// through bash: the control action runs the real ask_user_question and
// the turn ends after it, as the tool's own call would end it.
func TestForkCLIControlPausePlanMode(t *testing.T) {
	t.Parallel()
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control:  forkCLIControlScope(),
		planMode: true,
		steps:    [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIPauseAsk)},
	})
	f.wait(t, database.ChatStatusWaiting)
	require.Len(t, f.streams(), 1, "the turn ends after the question")
	rows := f.controlRows(t)
	require.Len(t, rows, 1)
	require.Equal(t, forkCLIControlPauseToolID(askUserQuestionToolName), rows[0].ToolID)
	require.Equal(t, string(forkclitool.EventCompleted), rows[0].State)
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 1)
	require.False(t, results[0].IsError)
}

// forkCLIPausePlanConn is a workspace whose plan file has content.
type forkCLIPausePlanConn struct {
	forkCLIParityConn
}

func (c *forkCLIPausePlanConn) ReadFile(_ context.Context, path string, _, _ int64) (io.ReadCloser, string, error) {
	c.record("read " + path)
	return io.NopCloser(strings.NewReader("# Plan\n\nShip it.\n")), "text/markdown", nil
}

// TestForkCLIControlPauseProposePlan proposes the plan of a plan mode chat
// through bash: the control action runs the real propose_plan, which reads
// the chat's plan file, and the turn ends after it.
func TestForkCLIControlPauseProposePlan(t *testing.T) {
	t.Parallel()
	conn := &forkCLIPausePlanConn{}
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control:  forkCLIControlScope(),
		planMode: true,
		conn:     conn,
		steps:    [][]chattest.AnthropicChunk{forkCLIBashStep(t, `coder tool propose_plan --json '{"path":""}'`)},
	})
	f.wait(t, database.ChatStatusWaiting)
	require.Len(t, f.streams(), 1, "the turn ends after the plan")
	rows := f.controlRows(t)
	require.Len(t, rows, 1)
	require.Equal(t, forkCLIControlPauseToolID("propose_plan"), rows[0].ToolID)
	require.Equal(t, string(forkclitool.EventCompleted), rows[0].State)
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 1)
	require.False(t, results[0].IsError, string(results[0].Result))
	require.Contains(t, strings.Join(conn.recorded(), "\n"), "read "+forkCLIParityHome)
}

// forkCLIPauseWebpush records the bodies of the server's web pushes.
type forkCLIPauseWebpush struct {
	mu     sync.Mutex
	bodies []string
}

func (d *forkCLIPauseWebpush) Dispatch(_ context.Context, _ uuid.UUID, msg codersdk.WebpushMessage) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.bodies = append(d.bodies, msg.Body)
	return nil
}

func (*forkCLIPauseWebpush) Test(context.Context, codersdk.WebpushSubscription) error { return nil }

func (*forkCLIPauseWebpush) PublicKey() string { return "test-vapid-public-key" }

func (d *forkCLIPauseWebpush) sent() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.bodies...)
}

// TestForkCLIControlPauseAsyncPush asks the async question of a UI chat
// through bash: the server pushes the question, as the tool's own call
// does, and the turn goes on.
func TestForkCLIControlPauseAsyncPush(t *testing.T) {
	t.Parallel()
	push := &forkCLIPauseWebpush{}
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control:    forkCLIControlScope(),
		clientType: database.ChatClientTypeUi,
		webpush:    push,
		steps:      [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIPauseAsk)},
	})
	f.wait(t, database.ChatStatusWaiting)
	require.Len(t, f.streams(), 2, "an async question does not end the turn")
	testutil.Eventually(f.ctx, t, func(context.Context) bool {
		for _, body := range push.sent() {
			if body == "Question: q?" {
				return true
			}
		}
		return false
	}, testutil.IntervalFast)
}

// TestForkCLIControlPauses reads only bash calls whose persisted command is
// one literal call of a wanted name and whose result is not an error.
func TestForkCLIControlPauses(t *testing.T) {
	t.Parallel()
	wanted := map[string]struct{}{askUserQuestionToolName: {}}
	assistant := func(parts ...codersdk.ChatMessagePart) database.ChatMessage {
		return forkCLIPauseRow(t, 10, database.ChatMessageRoleAssistant, parts...)
	}
	tool := func(parts ...codersdk.ChatMessagePart) database.ChatMessage {
		return forkCLIPauseRow(t, 11, database.ChatMessageRoleTool, parts...)
	}
	ask := `coder tool ask_user_question --question hi`
	for _, tt := range []struct {
		name string
		rows []database.ChatMessage
	}{
		{name: "Script", rows: []database.ChatMessage{
			assistant(forkCLIPauseCall(t, "a", "if true; then "+ask+"; fi")), tool(forkCLIPauseResult("a", false)),
		}},
		{name: "Compound", rows: []database.ChatMessage{
			assistant(forkCLIPauseCall(t, "a", ask+" && echo ok")), tool(forkCLIPauseResult("a", false)),
		}},
		{name: "Help", rows: []database.ChatMessage{
			assistant(forkCLIPauseCall(t, "a", "coder tool --help")), tool(forkCLIPauseResult("a", false)),
		}},
		{name: "OtherName", rows: []database.ChatMessage{
			assistant(forkCLIPauseCall(t, "a", "coder tool propose_plan --path p")), tool(forkCLIPauseResult("a", false)),
		}},
		{name: "ErrorResult", rows: []database.ChatMessage{
			assistant(forkCLIPauseCall(t, "a", ask)), tool(forkCLIPauseResult("a", true)),
		}},
		{name: "ProviderExecuted", rows: func() []database.ChatMessage {
			result := forkCLIPauseResult("a", false)
			result.ProviderExecuted = true
			return []database.ChatMessage{assistant(forkCLIPauseCall(t, "a", ask)), tool(result)}
		}()},
		{name: "Hidden", rows: func() []database.ChatMessage {
			row := tool(forkCLIPauseResult("a", false))
			row.Compressed = true
			return []database.ChatMessage{assistant(forkCLIPauseCall(t, "a", ask)), row}
		}()},
		{name: "ResultInAssistantRow", rows: []database.ChatMessage{
			assistant(forkCLIPauseCall(t, "a", ask), forkCLIPauseResult("a", false)),
		}},
		{name: "NoResult", rows: []database.ChatMessage{assistant(forkCLIPauseCall(t, "a", ask))}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Empty(t, forkCLIControlPauses(forkCLIControlVisibleRows(tt.rows), wanted))
		})
	}

	t.Run("Matches", func(t *testing.T) {
		t.Parallel()
		pauses := forkCLIControlPauses([]database.ChatMessage{
			assistant(forkCLIPauseCall(t, "a", ask)), tool(forkCLIPauseResult("a", false)),
		}, wanted)
		require.Len(t, pauses, 1)
		require.Equal(t, int64(10), pauses[0].messageID)
		require.Equal(t, "a", pauses[0].callID)
		require.Equal(t, askUserQuestionToolName, pauses[0].invocation.Tool)
		require.Equal(t, 1, pauses[0].row)
		require.Equal(t, 0, pauses[0].part)
	})
	t.Run("SkipsRowsWithoutBashUnparsed", func(t *testing.T) {
		t.Parallel()
		// The escaped name decodes to bash, so a parse would find the
		// pause. Its raw bytes lack the marker, so the row is not parsed.
		escape := func(row database.ChatMessage) database.ChatMessage {
			raw := bytes.ReplaceAll(row.Content.RawMessage, forkCLIControlBashMarker, []byte(`"b\u0061sh"`))
			require.NotEqual(t, row.Content.RawMessage, json.RawMessage(raw))
			row.Content.RawMessage = raw
			return row
		}
		call := escape(assistant(forkCLIPauseCall(t, "a", ask)))
		result := escape(tool(forkCLIPauseResult("a", false)))
		parts, err := chatprompt.ParseContent(result)
		require.NoError(t, err)
		require.Equal(t, forkCLIBashToolName, parts[0].ToolName)
		require.Empty(t, forkCLIControlPauses([]database.ChatMessage{call, tool(forkCLIPauseResult("a", false))}, wanted))
		require.Empty(t, forkCLIControlPauses([]database.ChatMessage{assistant(forkCLIPauseCall(t, "a", ask)), result}, wanted))

		// An unparsable row without the marker is skipped, and the
		// rows around it still pair.
		junk := forkCLIPauseRow(t, 12, database.ChatMessageRoleTool)
		junk.Content.RawMessage = json.RawMessage(`{` + strings.Repeat("x", 1<<20))
		pauses := forkCLIControlPauses([]database.ChatMessage{
			assistant(forkCLIPauseCall(t, "a", ask)), junk, tool(forkCLIPauseResult("a", false)),
		}, wanted)
		require.Len(t, pauses, 1)
		require.Equal(t, 2, pauses[0].row)
	})
	t.Run("HiddenKeptUnfiltered", func(t *testing.T) {
		t.Parallel()
		row := tool(forkCLIPauseResult("a", false))
		row.Deleted = true
		require.Len(t, forkCLIControlPauses([]database.ChatMessage{assistant(forkCLIPauseCall(t, "a", ask)), row}, wanted), 1)
	})
	t.Run("DuplicateCallIDs", func(t *testing.T) {
		t.Parallel()
		// The first call is not a pause and the second is. Each result
		// pairs with its own call in order.
		pauses := forkCLIControlPauses([]database.ChatMessage{
			assistant(forkCLIPauseCall(t, "a", "echo hi"), forkCLIPauseCall(t, "a", ask)),
			tool(forkCLIPauseResult("a", false), forkCLIPauseResult("a", false)),
		}, wanted)
		require.Len(t, pauses, 1)
		require.Equal(t, 1, pauses[0].part)
		pauses = forkCLIControlPauses([]database.ChatMessage{
			assistant(forkCLIPauseCall(t, "a", ask), forkCLIPauseCall(t, "a", "echo hi")),
			tool(forkCLIPauseResult("a", true), forkCLIPauseResult("a", false)),
		}, wanted)
		require.Empty(t, pauses, "the error result is the pause's")
	})
}

// TestForkCLIControlPaused gates a pause on the journal row of a control
// action that ran and completed the builtin the command names.
func TestForkCLIControlPaused(t *testing.T) {
	t.Parallel()
	ask := `coder tool ask_user_question --question hi`
	wanted := map[string]struct{}{askUserQuestionToolName: {}}

	t.Run("Ran", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		c := newForkCLIControlFixture(t, nil)
		pauses := forkCLIControlPauses(forkCLIPauseTurn(t, c.f.msg.ID, ask), wanted)
		require.Len(t, pauses, 1)

		_, ok, err := forkCLIControlPaused(ctx, c.f.db, c.f.chat.ID, pauses, nil)
		require.NoError(t, err)
		require.False(t, ok, "no row before the call runs")

		out := c.d.control(ctx, c.call(t, ask))
		require.NoError(t, out.Err)
		require.Equal(t, forkclitool.CallCompleted, out.Result.Status)
		got, ok, err := forkCLIControlPaused(ctx, c.f.db, c.f.chat.ID, pauses, nil)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, pauses[0], got)

		_, ok, err = forkCLIControlPaused(ctx, c.f.db, uuid.New(), pauses, nil)
		require.NoError(t, err)
		require.False(t, ok, "the row is the chat's")

		// A purge keeps the status of the result.
		c.f.purge(ctx, t, c.requestID())
		_, ok, err = forkCLIControlPaused(ctx, c.f.db, c.f.chat.ID, pauses, nil)
		require.NoError(t, err)
		require.True(t, ok)
	})
	t.Run("NoPausesNoQuery", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		db, _ := dbtestutil.NewDB(t)
		store := newForkCLIPauseStore(db, xerrors.New("boom"))
		_, ok, err := forkCLIControlPaused(ctx, store, uuid.New(), nil, nil)
		require.NoError(t, err)
		require.False(t, ok)
		require.Zero(t, store.reads.Load())
	})
	t.Run("StoreError", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		db, _ := dbtestutil.NewDB(t)
		store := newForkCLIPauseStore(db, xerrors.New("boom"))
		pauses := forkCLIControlPauses(forkCLIPauseTurn(t, 10, ask), wanted)
		_, _, err := forkCLIControlPaused(ctx, store, uuid.New(), pauses, nil)
		require.ErrorContains(t, err, "boom")
	})
	t.Run("Rows", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		completed := `{"status":"completed","content":[]}`
		askID := forkCLIControlPauseToolID(askUserQuestionToolName)
		for _, tt := range []struct {
			name, toolID, state, result string
			want                        bool
		}{
			{name: "Completed", toolID: askID, state: string(forkclitool.EventCompleted), result: completed, want: true},
			{name: "OtherTool", toolID: forkCLIControlPauseToolID("propose_plan"), state: string(forkclitool.EventCompleted), result: completed},
			{name: "NotBuiltin", toolID: "mcp:x:" + askUserQuestionToolName, state: string(forkclitool.EventCompleted), result: completed},
			{name: "Denied", toolID: askID, state: string(forkclitool.EventDenied), result: completed},
			{name: "FailedResult", toolID: askID, state: string(forkclitool.EventCompleted), result: `{"status":"failed"}`},
		} {
			msg := dbgen.ChatMessage(t, f.db, database.ChatMessage{ChatID: f.chat.ID, Role: database.ChatMessageRoleAssistant})
			forkCLIPauseJournal(ctx, t, f.db, f.chat, msg.ID, "call_bash", tt.toolID, tt.state, tt.result, json.RawMessage(`{}`))
			pauses := forkCLIControlPauses(forkCLIPauseTurn(t, msg.ID, ask), wanted)
			_, ok, err := forkCLIControlPaused(ctx, f.db, f.chat.ID, pauses, nil)
			require.NoError(t, err, tt.name)
			require.Equal(t, tt.want, ok, tt.name)
		}
	})
}

// TestForkCLIControlPauseDecide ends the turn after a bash call that ran
// a stop-after tool as a control action. The decision reads the journal
// only, so a worker that takes the chat over decides the same, and the
// builtin name, not the catalog, gates the stop.
func TestForkCLIControlPauseDecide(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	ask := `coder tool ask_user_question --question hi`
	c := newForkCLIControlFixture(t, nil)
	turn := forkCLIPauseTurn(t, c.f.msg.ID, ask)
	decide := func(t *testing.T, db database.Store, messages []database.ChatMessage, stopAfter ...string) (generationDecision, error) {
		t.Helper()
		stop := map[string]struct{}{}
		for _, name := range stopAfter {
			stop[name] = struct{}{}
		}
		// A server that holds no state of the turn, as a new worker.
		return (&Server{db: db}).forkDecideGenerationAction(ctx, generationDecisionInput{
			chat:           c.f.chat,
			messages:       messages,
			stopAfterTools: stop,
			maxSteps:       10,
		})
	}

	got, err := decide(t, c.f.db, turn, askUserQuestionToolName)
	require.NoError(t, err)
	require.Equal(t, generationActionGenerateAssistant, got.kind, "no control action ran")

	out := c.d.control(ctx, c.call(t, ask))
	require.NoError(t, out.Err)
	require.Equal(t, forkclitool.CallCompleted, out.Result.Status)

	got, err = decide(t, c.f.db, turn, askUserQuestionToolName)
	require.NoError(t, err)
	require.Equal(t, generationDecision{kind: generationActionFinishTurn, finishReason: generationFinishReasonStopAfterTool}, got)

	// The tool left the catalog. The name still stops the turn.
	for i, tool := range c.d.Env.Tools {
		if tool.Info().Name == askUserQuestionToolName {
			c.d.Env.Tools = append(c.d.Env.Tools[:i:i], c.d.Env.Tools[i+1:]...)
			break
		}
	}
	got, err = decide(t, c.f.db, turn, askUserQuestionToolName, "propose_plan")
	require.NoError(t, err)
	require.Equal(t, generationFinishReasonStopAfterTool, got.finishReason)

	store := newForkCLIPauseStore(c.f.db, nil)
	got, err = decide(t, store, turn)
	require.NoError(t, err)
	require.Equal(t, generationActionGenerateAssistant, got.kind, "ask_user_question is not a stop-after tool of this turn")
	require.Zero(t, store.reads.Load())

	// An ordinary bash call costs no query.
	got, err = decide(t, store, forkCLIPauseTurn(t, c.f.msg.ID, forkCLIControlCommand), askUserQuestionToolName)
	require.NoError(t, err)
	require.Equal(t, generationActionGenerateAssistant, got.kind)
	require.Zero(t, store.reads.Load())

	// The journal read fails the decision, which retries it.
	_, err = decide(t, newForkCLIPauseStore(c.f.db, xerrors.New("boom")), turn, askUserQuestionToolName)
	require.ErrorContains(t, err, "boom")

	// A turn after the question does not hold it.
	later := append(append([]database.ChatMessage(nil), turn...),
		forkCLIPauseRow(t, c.f.msg.ID+2, database.ChatMessageRoleUser, codersdk.ChatMessageText("answer")))
	got, err = decide(t, store, later, askUserQuestionToolName)
	require.NoError(t, err)
	require.NotEqual(t, generationFinishReasonStopAfterTool, got.finishReason)
	require.Zero(t, store.reads.Load())
}

// TestForkCLIControlPauseNewContext counts a bash call that ran new_context
// as the window's request for a new one.
func TestForkCLIControlPauseNewContext(t *testing.T) {
	t.Parallel()
	command := `coder tool new_context --json '{}'`

	t.Run("Requested", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		c := newForkCLIControlFixture(t, nil, newContextToolName)
		turn := forkCLIPauseTurn(t, c.f.msg.ID, command)
		server := &Server{db: c.f.db}
		requested, err := server.forkNewContextRequested(ctx, c.f.chat.ID, turn)
		require.NoError(t, err)
		require.False(t, requested)

		out := c.d.control(ctx, c.call(t, command))
		require.NoError(t, out.Err)
		require.Equal(t, forkclitool.CallCompleted, out.Result.Status)
		requested, err = server.forkNewContextRequested(ctx, c.f.chat.ID, turn)
		require.NoError(t, err)
		require.True(t, requested)

		_, err = (&Server{db: newForkCLIPauseStore(c.f.db, xerrors.New("boom"))}).forkNewContextRequested(ctx, c.f.chat.ID, turn)
		require.ErrorContains(t, err, "boom")
	})
	t.Run("RequestDue", func(t *testing.T) {
		t.Parallel()
		db, ps := dbtestutil.NewDB(t)
		ctx := chatdTestContext(t)
		user, org, model := seedInternalChatDeps(t, db)
		setForkTokenBudget(t, db, org.ID, codersdk.ForkTokenBudgetStrategyTokenBudget, codersdk.ForkTokenBudgetFallbackNewWindow)
		budget, ok := newTokenBudget(model.ContextLimit, model.CompressionThreshold)
		require.True(t, ok)
		chat := dbgen.Chat(t, db, database.Chat{OrganizationID: org.ID, OwnerID: user.ID, LastModelConfigID: model.ID})
		ids := forkCLIPauseInsert(ctx, t, db, chat,
			forkCLIPauseMessage{role: database.ChatMessageRoleAssistant, parts: []codersdk.ChatMessagePart{forkCLIPauseCall(t, "call_bash", command)}},
		)
		// rows is a window whose last step, the bash call, prompted last
		// tokens, with tail after its steps.
		rows := func(last int64, tail ...database.ChatMessage) []database.ChatMessage {
			call := forkCLIPauseRow(t, ids[0], database.ChatMessageRoleAssistant, forkCLIPauseCall(t, "call_bash", command))
			call.InputTokens = sql.NullInt64{Int64: last, Valid: true}
			return append([]database.ChatMessage{
				tokenBudgetRow(t, database.ChatMessageRoleUser, database.ChatMessageVisibilityBoth, 0, codersdk.ChatMessageText("hi")),
				tokenBudgetRow(t, database.ChatMessageRoleAssistant, database.ChatMessageVisibilityBoth, 100, codersdk.ChatMessageText("ok")),
				call,
				forkCLIPauseRow(t, ids[0]+1, database.ChatMessageRoleTool, forkCLIPauseResult("call_bash", false)),
			}, tail...)
		}
		direct := func(isError bool) database.ChatMessage {
			return tokenBudgetRow(t, database.ChatMessageRoleTool, database.ChatMessageVisibilityBoth, 0,
				codersdk.ChatMessageToolResult("call", newContextToolName, json.RawMessage(`{}`), isError, false))
		}
		experiments := withInternalTestServerExperiments(codersdk.Experiments{codersdk.ExperimentForkTokenBudget})
		server := newInternalTestServer(t, db, ps, experiments)
		due := func(rows []database.ChatMessage) bool {
			t.Helper()
			_, ok, err := server.tokenBudgetMessage(ctx, chat, rows)
			require.NoError(t, err)
			return ok
		}
		require.True(t, due(rows(budget.final)))
		require.True(t, due(rows(budget.final, direct(true))), "a refused new_context leaves the request due")
		require.False(t, due(rows(budget.final, direct(false))))

		// The journal is read only when a request is due.
		failing := newForkCLIPauseStore(db, xerrors.New("boom"))
		broken := newInternalTestServer(t, failing, ps, experiments)
		_, ok, err := broken.tokenBudgetMessage(ctx, chat, rows(budget.handoff-1))
		require.NoError(t, err)
		require.False(t, ok)
		require.Zero(t, failing.reads.Load())
		_, _, err = broken.tokenBudgetMessage(ctx, chat, rows(budget.final))
		require.ErrorContains(t, err, "boom")

		forkCLIPauseJournal(ctx, t, db, chat, ids[0], "call_bash", forkCLIControlPauseToolID(newContextToolName),
			string(forkclitool.EventCompleted), `{"status":"completed"}`, json.RawMessage(`{}`))
		require.False(t, due(rows(budget.final)), "a bash call that ran new_context drops the request")
	})
	t.Run("Rollover", func(t *testing.T) {
		t.Parallel()
		db, ps := dbtestutil.NewDB(t)
		ctx := chatdTestContext(t)
		user, org, model := seedInternalChatDeps(t, db)
		chat := dbgen.Chat(t, db, database.Chat{OrganizationID: org.ID, OwnerID: user.ID, LastModelConfigID: model.ID})
		ids := forkCLIPauseInsert(ctx, t, db, chat,
			forkCLIPauseMessage{role: database.ChatMessageRoleAssistant, parts: []codersdk.ChatMessagePart{forkCLIPauseCall(t, "call_bash", command)}},
			forkCLIPauseMessage{role: database.ChatMessageRoleTool, parts: []codersdk.ChatMessagePart{forkCLIPauseResult("call_bash", false)}},
		)
		forkCLIPauseJournal(ctx, t, db, chat, ids[0], "call_bash", forkCLIControlPauseToolID(newContextToolName),
			string(forkclitool.EventCompleted), `{"status":"completed"}`, json.RawMessage(`{}`))
		opts := chatloop.GenerateCompactionOptions{Source: chatloop.CompactionSourceAutomatic, ToolCallID: "call-1", ToolName: "chat_summarized"}

		server := newInternalTestServer(t, db, ps,
			withInternalTestServerExperiments(codersdk.Experiments{codersdk.ExperimentForkTokenBudget}))
		result, err := server.contextWindowRollover(ctx, chat, opts)
		require.NoError(t, err)
		require.Equal(t, chatloop.ContextWindowTriggerNewContext, result.ContextWindow.Trigger)

		// A failed read only loses the label.
		failing := newInternalTestServer(t, newForkCLIPauseStore(db, xerrors.New("boom")), ps,
			withInternalTestServerExperiments(codersdk.Experiments{codersdk.ExperimentForkTokenBudget}))
		result, err = failing.contextWindowRollover(ctx, chat, opts)
		require.NoError(t, err)
		require.Equal(t, chatloop.ContextWindowTriggerContextLimit, result.ContextWindow.Trigger)
	})
}

// TestForkCLIControlPauseNewContextLive runs new_context from bash in a
// token budget chat whose notes changed: the next step starts the next
// window from the notes, with no summary, as the tool's own call would.
func TestForkCLIControlPauseNewContextLive(t *testing.T) {
	t.Parallel()
	ready := make(chan struct{})
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control:     forkCLIControlScope(),
		experiments: codersdk.Experiments{codersdk.ExperimentForkTokenBudget},
		seed: func(db database.Store, org database.Organization, _ database.ChatModelConfig) {
			setForkTokenBudget(t, db, org.ID, codersdk.ForkTokenBudgetStrategyTokenBudget, codersdk.ForkTokenBudgetFallbackNewWindow)
		},
		onStream: func(i int) {
			if i == 0 {
				<-ready
			}
		},
		steps: [][]chattest.AnthropicChunk{forkCLIBashStep(t, `coder tool new_context --json '{}'`)},
	})
	_, err := f.store.fdb.WriteChatNote(f.ctx, forkdb.WriteChatNoteParams{
		ChatID: f.chat.ID, Path: chatCheckpointNotePath, Content: "goal: finish", MaxNotes: 10,
	})
	require.NoError(t, err)
	close(ready)
	f.wait(t, database.ChatStatusWaiting)

	rows := f.controlRows(t)
	require.Len(t, rows, 1)
	require.Equal(t, forkCLIControlPauseToolID(newContextToolName), rows[0].ToolID)
	require.Equal(t, string(forkclitool.EventCompleted), rows[0].State)
	streams := f.streams()
	require.Len(t, streams, 2)
	next, err := json.Marshal(streams[1].Messages)
	require.NoError(t, err)
	require.Contains(t, string(next), `\u003ccontext_window id=\"w:2\"\u003e`)
	require.Contains(t, string(next), "Read "+chatCheckpointNotePath)
	require.NotContains(t, string(next), "The following is a summary")
	var window *chatloop.ContextWindowBoundary
	for _, part := range f.toolParts(t, codersdk.ChatMessagePartTypeToolResult) {
		if part.ToolName != "chat_summarized" {
			continue
		}
		var got struct {
			ContextWindow *chatloop.ContextWindowBoundary `json:"context_window"`
		}
		require.NoError(t, json.Unmarshal(part.Result, &got))
		window = got.ContextWindow
	}
	require.Equal(t, &chatloop.ContextWindowBoundary{ID: "w:2", Trigger: chatloop.ContextWindowTriggerNewContext}, window)
}

// TestForkCLIControlPauseSecret runs ask_user_question from bash with a
// secret answer placeholder: the tool gets the placeholder, and the secret
// reaches neither the bash result, the journal nor a hook.
func TestForkCLIControlPauseSecret(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	const secret = "hunter2-secret"
	c := newForkCLIControlFixture(t, nil)
	inner := c.tool(askUserQuestionToolName)
	inner.run = func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		return fantasy.NewTextResponse("asked with " + secret), nil
	}
	for i, tool := range c.d.Env.Tools {
		if tool.Info().Name == askUserQuestionToolName {
			c.d.Env.Tools[i] = secretAnswerTool{
				AgentTool: inner,
				answers:   []forkdb.ChatSecretAnswer{{ToolCallID: "ask", Value: secret}},
			}
		}
	}
	out := c.d.control(ctx, c.call(t, `coder tool ask_user_question --question '`+secretPlaceholder("ask")+`'`))
	require.NoError(t, out.Err)
	require.Equal(t, forkclitool.CallCompleted, out.Result.Status)
	require.Equal(t, []string{`{"question":"` + secretPlaceholder("ask") + `"}`}, inner.calls())
	for _, content := range out.Result.Content {
		require.NotContains(t, content.Text, secret)
	}
	require.NotContains(t, c.f.stored(ctx, t), secret)
	events := c.consumer.recorded()
	require.NotEmpty(t, events)
	for _, event := range events {
		require.NotContains(t, event.Input, secret)
		require.NotContains(t, event.Response, secret)
		require.NotContains(t, event.Error, secret)
	}
}

// TestForkCLIControlPauseWorkflowReport reads the value of a workflow
// report that a bash call ran: the input the step's schema makes of the
// persisted command, when the journal recorded its digest.
func TestForkCLIControlPauseWorkflowReport(t *testing.T) {
	t.Parallel()
	schema := json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`)
	report := func(answer string) string { return `coder tool workflow_report --answer ` + answer }
	toolID := forkCLIControlPauseToolID(workflowReportToolName)
	completed := string(forkclitool.EventCompleted)

	type fixture struct {
		f    *forkWorkflowFixture
		ctx  context.Context
		step database.Chat
	}
	setup := func(t *testing.T) fixture {
		t.Helper()
		f := newForkWorkflowFixture(t)
		ctx := chatdTestContext(t)
		runID := uuid.New()
		step, _, err := createWorkflowStepChat(ctx, f.server, f.parent(ctx, t), f.model.ID, runID,
			workflowStepID(runID, "k", 0), stepSpec{Prompt: "answer", Schema: schema})
		require.NoError(t, err)
		return fixture{f: f, ctx: ctx, step: step}
	}
	bash := func(t *testing.T, x fixture, answer string, ran bool, input string) {
		t.Helper()
		ids := forkCLIPauseInsert(x.ctx, t, x.f.db, x.step,
			forkCLIPauseMessage{role: database.ChatMessageRoleAssistant, parts: []codersdk.ChatMessagePart{forkCLIPauseCall(t, "call_bash", report(answer))}},
			forkCLIPauseMessage{role: database.ChatMessageRoleTool, parts: []codersdk.ChatMessagePart{forkCLIPauseResult("call_bash", false)}},
		)
		if ran {
			forkCLIPauseJournal(x.ctx, t, x.f.db, x.step, ids[0], "call_bash", toolID, completed, `{"status":"completed"}`, json.RawMessage(input))
		}
	}
	direct := func(t *testing.T, x fixture, args string) {
		t.Helper()
		forkCLIPauseInsert(x.ctx, t, x.f.db, x.step,
			forkCLIPauseMessage{role: database.ChatMessageRoleAssistant, parts: []codersdk.ChatMessagePart{
				codersdk.ChatMessageToolCall("call_direct", workflowReportToolName, json.RawMessage(args)),
			}},
			forkCLIPauseMessage{role: database.ChatMessageRoleTool, parts: []codersdk.ChatMessagePart{
				codersdk.ChatMessageToolResult("call_direct", workflowReportToolName, json.RawMessage(`"done"`), false, false),
			}},
		)
	}
	value := func(t *testing.T, x fixture, chatID uuid.UUID) json.RawMessage {
		t.Helper()
		got, _, err := workflowStepReport(x.ctx, x.f.db, chatID)
		require.NoError(t, err)
		return got
	}
	// rewritten runs the report of answer from bash with the input a hook
	// rewrote to effective.
	rewritten := func(t *testing.T, x fixture, answer string, effective json.RawMessage) {
		t.Helper()
		ids := forkCLIPauseInsert(x.ctx, t, x.f.db, x.step,
			forkCLIPauseMessage{role: database.ChatMessageRoleAssistant, parts: []codersdk.ChatMessagePart{forkCLIPauseCall(t, "call_bash", report(answer))}},
			forkCLIPauseMessage{role: database.ChatMessageRoleTool, parts: []codersdk.ChatMessagePart{forkCLIPauseResult("call_bash", false)}},
		)
		forkCLIPauseRewrite(x.ctx, t, x.f.db, x.step, ids[0], "call_bash", workflowReportToolName,
			json.RawMessage(`{"answer":"`+answer+`"}`), effective)
	}
	unavailable := func(t *testing.T, x fixture) {
		t.Helper()
		got, _, err := workflowStepReport(x.ctx, x.f.db, x.step.ID)
		require.ErrorIs(t, err, errForkCLIWorkflowReportUnavailable)
		require.Nil(t, got)
	}
	oversized := json.RawMessage(`{"answer":"` + strings.Repeat("x", forkdb.MaxChatNestedCallEffectiveInputBytes) + `"}`)

	t.Run("Ran", func(t *testing.T) {
		t.Parallel()
		x := setup(t)
		bash(t, x, "yes", true, `{"answer":"yes"}`)
		require.JSONEq(t, `{"answer":"yes"}`, string(value(t, x, x.step.ID)))
	})
	t.Run("NotRan", func(t *testing.T) {
		t.Parallel()
		x := setup(t)
		bash(t, x, "yes", false, "")
		require.Nil(t, value(t, x, x.step.ID))
	})
	t.Run("DigestMismatch", func(t *testing.T) {
		t.Parallel()
		x := setup(t)
		bash(t, x, "yes", true, `{"answer":"no"}`)
		require.Nil(t, value(t, x, x.step.ID))
	})
	t.Run("NotAStep", func(t *testing.T) {
		t.Parallel()
		x := setup(t)
		chat := x.f.parent(x.ctx, t)
		ids := forkCLIPauseInsert(x.ctx, t, x.f.db, chat,
			forkCLIPauseMessage{role: database.ChatMessageRoleAssistant, parts: []codersdk.ChatMessagePart{forkCLIPauseCall(t, "call_bash", report("yes"))}},
			forkCLIPauseMessage{role: database.ChatMessageRoleTool, parts: []codersdk.ChatMessagePart{forkCLIPauseResult("call_bash", false)}},
		)
		forkCLIPauseJournal(x.ctx, t, x.f.db, chat, ids[0], "call_bash", toolID, completed, `{"status":"completed"}`, json.RawMessage(`{"answer":"yes"}`))
		require.Nil(t, value(t, x, chat.ID))
	})
	t.Run("LaterDirectWins", func(t *testing.T) {
		t.Parallel()
		x := setup(t)
		bash(t, x, "yes", true, `{"answer":"yes"}`)
		direct(t, x, `{"answer":"direct"}`)
		require.JSONEq(t, `{"answer":"direct"}`, string(value(t, x, x.step.ID)))
	})
	t.Run("LaterBashWins", func(t *testing.T) {
		t.Parallel()
		x := setup(t)
		direct(t, x, `{"answer":"direct"}`)
		bash(t, x, "yes", true, `{"answer":"yes"}`)
		require.JSONEq(t, `{"answer":"yes"}`, string(value(t, x, x.step.ID)))
	})
	t.Run("DuplicateCallIDs", func(t *testing.T) {
		t.Parallel()
		x := setup(t)
		// Two bash calls share an ID in one step. The second ran the
		// report, so its value counts, keyed by the same request ID.
		ids := forkCLIPauseInsert(x.ctx, t, x.f.db, x.step,
			forkCLIPauseMessage{role: database.ChatMessageRoleAssistant, parts: []codersdk.ChatMessagePart{
				forkCLIPauseCall(t, "call_bash", "echo hi"),
				forkCLIPauseCall(t, "call_bash", report("yes")),
			}},
			forkCLIPauseMessage{role: database.ChatMessageRoleTool, parts: []codersdk.ChatMessagePart{
				forkCLIPauseResult("call_bash", false),
				forkCLIPauseResult("call_bash", false),
			}},
		)
		forkCLIPauseJournal(x.ctx, t, x.f.db, x.step, ids[0], "call_bash", toolID, completed, `{"status":"completed"}`, json.RawMessage(`{"answer":"yes"}`))
		require.JSONEq(t, `{"answer":"yes"}`, string(value(t, x, x.step.ID)))
	})
	t.Run("RewriteStored", func(t *testing.T) {
		t.Parallel()
		x := setup(t)
		rewritten(t, x, "yes", json.RawMessage(`{"answer":"hooked"}`))
		require.JSONEq(t, `{"answer":"hooked"}`, string(value(t, x, x.step.ID)))
	})
	t.Run("RewriteOversized", func(t *testing.T) {
		t.Parallel()
		x := setup(t)
		// The earlier direct report is not the value: the latest report
		// ran with an input only its length is known of.
		direct(t, x, `{"answer":"direct"}`)
		rewritten(t, x, "yes", oversized)
		unavailable(t, x)
	})
	t.Run("RewritePurged", func(t *testing.T) {
		t.Parallel()
		x := setup(t)
		direct(t, x, `{"answer":"direct"}`)
		rewritten(t, x, "yes", json.RawMessage(`{"answer":"hooked"}`))
		fdb, err := forkdb.From(x.f.db)
		require.NoError(t, err)
		purged, err := fdb.PurgeChatNestedCallPayloads(x.ctx, forkdb.PurgeChatNestedCallPayloadsParams{Before: time.Now().Add(time.Hour), LimitCount: 100})
		require.NoError(t, err)
		require.EqualValues(t, 1, purged)
		unavailable(t, x)
	})
	t.Run("ScanFailsUnavailable", func(t *testing.T) {
		t.Parallel()
		x := setup(t)
		rewritten(t, x, "yes", oversized)
		run := &workflowRun{
			p:      x.f.server,
			id:     uuid.New(),
			parent: x.f.parent(x.ctx, t),
			seen:   map[string]int{},
			done:   make(chan struct{}),
		}
		step := &workflowStep{id: uuid.New(), chatID: x.step.ID, status: stepStatusRunning}
		require.NoError(t, run.scanJournaledStepHistory(x.ctx, step))
		run.mu.Lock()
		defer run.mu.Unlock()
		require.Equal(t, stepStatusFailed, step.status)
		require.Contains(t, step.err, "not available")
		require.False(t, step.historyPending)
		require.Nil(t, step.value)
	})
}

// TestForkCLIControlPauseWorkflowReportLive runs workflow_report from bash
// in the child of a live workflow step: the run takes the value, the child
// ends, and the child's history yields the same value to a resume.
func TestForkCLIControlPauseWorkflowReportLive(t *testing.T) {
	t.Parallel()
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control:     forkCLIControlScope(),
		experiments: codersdk.Experiments{codersdk.ExperimentForkWorkflows},
		steps: [][]chattest.AnthropicChunk{
			chattest.AnthropicTextChunks("ready"),
			forkCLIBashStep(t, `coder tool workflow_report --answer yes`),
		},
	})
	parent := f.wait(t, database.ChatStatusWaiting)
	run, err := f.server.startWorkflowRun(f.ctx, parent, f.store.model.ID, runWorkflowArgs{
		Script: `def main(args):
    return agent("Answer.", title = "answer", schema = {"type": "object", "properties": {"answer": {"type": "string"}}, "required": ["answer"]})
`,
	}, uuid.New())
	require.NoError(t, err)
	res := testutil.RequireReceive(f.ctx, t, awaitRegistered(f.ctx, t, run))
	require.Equal(t, workflowStatusCompleted, res.Status, res.Error)
	require.JSONEq(t, `{"answer":"yes"}`, string(res.Result))
	require.Len(t, res.Steps, 1)

	childID := uuid.MustParse(res.Steps[0].ChatID)
	testutil.Eventually(f.ctx, t, func(ctx context.Context) bool {
		child, err := f.store.db.GetChatByID(ctx, childID)
		return err == nil && child.Status == database.ChatStatusWaiting
	}, testutil.IntervalFast)
	require.NoError(t, WaitUntilIdleForTest(f.ctx, f.server))
	rows, err := f.store.fdb.ListChatNestedCalls(f.ctx, forkdb.ListChatNestedCallsParams{ChatID: childID, LimitCount: 100})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, forkCLIControlPauseToolID(workflowReportToolName), rows[0].ToolID)
	require.Equal(t, string(forkclitool.EventCompleted), rows[0].State)
	got, _, err := workflowStepReport(f.ctx, f.store.db, childID)
	require.NoError(t, err)
	require.JSONEq(t, `{"answer":"yes"}`, string(got))
}
