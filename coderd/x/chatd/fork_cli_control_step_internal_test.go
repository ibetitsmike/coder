package chatd

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

const forkCLIControlCommand = "coder tool " + forkCLIListTemplates + " --query go"

// forkCLIControlScope renews fast, so a busy call is retried soon.
func forkCLIControlScope() *forkCLIJournalScope {
	return &forkCLIJournalScope{RenewEvery: 10 * time.Millisecond, Lease: time.Second}
}

// controlRows is every journal row of the chat.
func (f *forkCLIParkFixture) controlRows(t *testing.T) []forkdb.ChatNestedCall {
	t.Helper()
	rows, err := f.store.fdb.ListChatNestedCalls(f.ctx, forkdb.ListChatNestedCallsParams{ChatID: f.chat.ID, LimitCount: 100})
	require.NoError(t, err)
	return rows
}

// toolParts is every part of type kind in the chat's messages.
func (f *forkCLIParkFixture) toolParts(t *testing.T, kind codersdk.ChatMessagePartType) []codersdk.ChatMessagePart {
	t.Helper()
	var out []codersdk.ChatMessagePart
	for _, msg := range f.store.allMessages(t, f.chat.ID) {
		parts, err := chatprompt.ParseContent(msg)
		require.NoError(t, err)
		for _, part := range parts {
			if part.Type == kind {
				out = append(out, part)
			}
		}
	}
	return out
}

// toolEvents is "<event> <tool>" for every tool hook event, in order.
func (f *forkCLIParkFixture) toolEvents() []string {
	var out []string
	for _, event := range f.consumer.recorded() {
		if event.Type == agenthooks.EventPreToolUse || event.Type == agenthooks.EventPostToolUse {
			out = append(out, string(event.Type)+" "+event.ToolName)
		}
	}
	return out
}

func forkCLIToolEvent(kind agenthooks.EventType, tool string) string {
	return string(kind) + " " + tool
}

var forkCLIControlEvents = []string{
	forkCLIToolEvent(agenthooks.EventPreToolUse, chattool.ExecuteToolName),
	forkCLIToolEvent(agenthooks.EventPreToolUse, forkCLIListTemplates),
	forkCLIToolEvent(agenthooks.EventPostToolUse, forkCLIListTemplates),
	forkCLIToolEvent(agenthooks.EventPostToolUse, chattool.ExecuteToolName),
}

// requireControlRow checks that the chat has one journal row, for the bash
// call of the chat's tool call message, in state.
func (f *forkCLIParkFixture) requireControlRow(t *testing.T, state forkclitool.EventState) {
	t.Helper()
	rows := f.controlRows(t)
	require.Len(t, rows, 1)
	calls := f.toolParts(t, codersdk.ChatMessagePartTypeToolCall)
	require.Len(t, calls, 1)
	row := rows[0]
	require.Equal(t, calls[0].ToolCallID, row.ProviderCallID)
	require.Equal(t, forkCLIControlRequestID(f.chat.ID, row.AssistantMessageID, row.ProviderCallID), row.RequestID)
	require.Equal(t, "builtin:"+forkCLIListTemplates, row.ToolID)
	require.Equal(t, string(state), row.State)
}

// TestForkCLIControlStepBootstrap runs list_templates through bash in a
// chat with no workspace, on a dbauthz store, with the mock model: the step
// runs the bash pre hook, the inner hooks and the bash post hook once each,
// journals the call under its request ID, and the model sees the result.
func TestForkCLIControlStepBootstrap(t *testing.T) {
	t.Parallel()
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		authz:   true,
		control: forkCLIControlScope(),
		steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIControlCommand)},
	})
	f.wait(t, database.ChatStatusWaiting)
	streams := f.streams()
	require.Len(t, streams, 2)
	require.Contains(t, promptLoadRequestText(t, streams[1]), "No templates are available to this chat")
	require.Equal(t, forkCLIControlEvents, f.toolEvents())
	require.Len(t, f.toolParts(t, codersdk.ChatMessagePartTypeToolResult), 1)
	f.requireControlRow(t, forkclitool.EventCompleted)
	require.Zero(t, f.store.rows(t, f.chat.ID))
	require.Zero(t, f.store.markers(t, f.chat.ID))
}

// forkCLIControlIDTool records the tool call ID that its context carries.
type forkCLIControlIDTool struct {
	fantasy.AgentTool
	ids chan uuid.UUID
}

func (t forkCLIControlIDTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	id, _ := workspacesdk.ToolCallIDFromContext(ctx)
	t.ids <- id
	return t.AgentTool.Run(ctx, call)
}

// TestForkCLIControlStepToolCallID runs the bound tool with the tool call
// ID that upstream gives the bash call, so a tool that keys its effect by
// that ID, such as schedule_wakeup, can run from bash.
func TestForkCLIControlStepToolCallID(t *testing.T) {
	t.Parallel()
	ids := make(chan uuid.UUID, 1)
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control: forkCLIControlScope(),
		steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIControlCommand)},
		wrapControl: func(tool fantasy.AgentTool) fantasy.AgentTool {
			if tool.Info().Name != forkCLIListTemplates {
				return tool
			}
			return forkCLIControlIDTool{AgentTool: tool, ids: ids}
		},
	})
	f.wait(t, database.ChatStatusWaiting)
	f.requireControlRow(t, forkclitool.EventCompleted)
	row := f.controlRows(t)[0]
	got := testutil.RequireReceive(f.ctx, t, ids)
	require.Equal(t, chattool.ToolCallID(f.chat.ID, row.AssistantMessageID, row.ProviderCallID), got)
}

// TestForkCLIControlStepRewrite runs the command that the bash pre hook
// left: the inner pre hook sees the rewritten input.
func TestForkCLIControlStepRewrite(t *testing.T) {
	t.Parallel()
	override := forkCLIAllowOverride(forkCLIOverrideCommand(t, "coder tool "+forkCLIListTemplates+" --query b"))
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control: forkCLIControlScope(),
		steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIControlCommand)},
		respondAll: func(event forkCLIHookEvent) (int, string) {
			if event.Type == agenthooks.EventPreToolUse && event.ToolName == chattool.ExecuteToolName {
				return http.StatusOK, override
			}
			return http.StatusOK, "{}"
		},
	})
	f.wait(t, database.ChatStatusWaiting)
	require.Equal(t, forkCLIControlEvents, f.toolEvents())
	pre := f.pre()
	require.Len(t, pre, 2)
	require.JSONEq(t, `{"query":"b"}`, pre[1].Input)
	f.requireControlRow(t, forkclitool.EventCompleted)
}

// TestForkCLIControlStepInnerDeny refuses the call when the bound tool's
// pre hook denies it: list_templates never runs and the chat goes on.
func TestForkCLIControlStepInnerDeny(t *testing.T) {
	t.Parallel()
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control: forkCLIControlScope(),
		steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIControlCommand)},
		respondAll: func(event forkCLIHookEvent) (int, string) {
			if event.Type == agenthooks.EventPreToolUse && event.ToolName == forkCLIListTemplates {
				return http.StatusOK, `{"permission":{"decision":"deny","reason":"no templates for you"}}`
			}
			return http.StatusOK, "{}"
		},
	})
	f.wait(t, database.ChatStatusWaiting)
	streams := f.streams()
	require.Len(t, streams, 2)
	text := promptLoadRequestText(t, streams[1])
	require.Contains(t, text, "no templates for you")
	require.NotContains(t, text, "No templates are available")
	require.NotContains(t, f.toolEvents(), forkCLIToolEvent(agenthooks.EventPostToolUse, forkCLIListTemplates))
}

// TestForkCLIControlStepHookTurnFailure fails the turn when the bound
// tool's post hook cannot be delivered, after the step commits the bash
// result and the journal records the call.
func TestForkCLIControlStepHookTurnFailure(t *testing.T) {
	t.Parallel()
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control: forkCLIControlScope(),
		steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIControlCommand)},
		respondAll: func(event forkCLIHookEvent) (int, string) {
			if event.Type == agenthooks.EventPostToolUse && event.ToolName == forkCLIListTemplates {
				return http.StatusInternalServerError, ""
			}
			return http.StatusOK, "{}"
		},
	})
	chat := f.wait(t, database.ChatStatusError)
	require.Contains(t, string(chat.LastError.RawMessage), "post_tool_use")
	require.Len(t, f.streams(), 1)
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 1)
	require.Contains(t, string(results[0].Result), "the call failed the turn")
	f.requireControlRow(t, forkclitool.EventCompleted)
}

// forkCLIControlFailStore changes the journal inserts and the message
// inserts of the server, in its transactions too. commit, when set, runs
// as a top level transaction is about to commit, and an error it returns
// rolls the transaction back.
type forkCLIControlFailStore struct {
	database.Store
	nested   func(context.Context, forkdb.Store, forkdb.InsertChatNestedCallParams) (forkdb.ChatNestedCall, error)
	messages func() error
	commit   func() error
	inTx     bool
}

func (s forkCLIControlFailStore) InTx(fn func(database.Store) error, opts *database.TxOptions) error {
	return s.Store.InTx(func(tx database.Store) error {
		if err := fn(forkCLIControlFailStore{Store: tx, nested: s.nested, messages: s.messages, inTx: true}); err != nil {
			return err
		}
		if s.commit != nil && !s.inTx {
			return s.commit()
		}
		return nil
	}, opts)
}

func (s forkCLIControlFailStore) InsertChatMessages(ctx context.Context, arg database.InsertChatMessagesParams) ([]database.InsertChatMessagesRow, error) {
	if s.messages != nil {
		if err := s.messages(); err != nil {
			return nil, err
		}
	}
	return s.Store.InsertChatMessages(ctx, arg)
}

func (s forkCLIControlFailStore) ForkUnwrap() database.Store { return s.Store }

func (s forkCLIControlFailStore) ForkWrap(inner forkdb.Store) forkdb.Store {
	return forkCLIControlFailForkStore{Store: inner, nested: s.nested}
}

type forkCLIControlFailForkStore struct {
	forkdb.Store
	nested func(context.Context, forkdb.Store, forkdb.InsertChatNestedCallParams) (forkdb.ChatNestedCall, error)
}

func (s forkCLIControlFailForkStore) InsertChatNestedCall(ctx context.Context, arg forkdb.InsertChatNestedCallParams) (forkdb.ChatNestedCall, error) {
	if s.nested != nil {
		return s.nested(ctx, s.Store, arg)
	}
	return s.Store.InsertChatNestedCall(ctx, arg)
}

// TestForkCLIControlStepBusy waits while another worker holds the call: the
// first claim finds a live lease of another owner and commits nothing, and
// a later claim runs the call once.
func TestForkCLIControlStepBusy(t *testing.T) {
	t.Parallel()
	var held atomic.Bool
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control: forkCLIControlScope(),
		steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIControlCommand)},
		wrap: func(db database.Store) database.Store {
			return forkCLIControlFailStore{Store: db, nested: func(ctx context.Context, tx forkdb.Store, arg forkdb.InsertChatNestedCallParams) (forkdb.ChatNestedCall, error) {
				if !held.CompareAndSwap(false, true) {
					return tx.InsertChatNestedCall(ctx, arg)
				}
				// Another worker's row, which the claim's rollback removes.
				other := arg
				other.LeaseOwner = uuid.NullUUID{UUID: uuid.New(), Valid: true}
				if _, err := tx.InsertChatNestedCall(ctx, other); err != nil {
					return forkdb.ChatNestedCall{}, err
				}
				return forkdb.ChatNestedCall{}, sql.ErrNoRows
			}}
		},
	})
	f.wait(t, database.ChatStatusWaiting)
	require.True(t, held.Load())
	require.Len(t, f.streams(), 2)
	require.Equal(t, forkCLIControlEvents, f.toolEvents())
	require.Len(t, f.toolParts(t, codersdk.ChatMessagePartTypeToolResult), 1)
	f.requireControlRow(t, forkclitool.EventCompleted)
}

// TestForkCLIControlStepFenceLost loses the chat inside the claim's
// transaction, after the claim itself succeeded. The claim rolls back, and
// the step exits as a task that no longer owns the chat: it commits no
// result, leaves no journal row and runs no inner hook.
func TestForkCLIControlStepFenceLost(t *testing.T) {
	t.Parallel()
	var claimed, lost atomic.Bool
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control: forkCLIControlScope(),
		steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIControlCommand)},
		wrap: func(db database.Store) database.Store {
			return forkCLIControlFailStore{
				Store: db,
				nested: func(ctx context.Context, tx forkdb.Store, arg forkdb.InsertChatNestedCallParams) (forkdb.ChatNestedCall, error) {
					row, err := tx.InsertChatNestedCall(ctx, arg)
					if err == nil {
						claimed.Store(true)
					}
					return row, err
				},
				commit: func() error {
					if claimed.CompareAndSwap(true, false) {
						lost.Store(true)
						return errors.Join(errTaskExpectedExit, xerrors.New("chat not owned by task"))
					}
					return nil
				},
			}
		},
	})
	testutil.Eventually(f.ctx, t, func(context.Context) bool { return lost.Load() }, testutil.IntervalFast)
	// The chat stays owned by this worker in the test, so its runner does
	// not go idle. Close waits for the step to return.
	require.NoError(t, f.server.Close())

	chat, err := f.store.db.GetChatByID(f.ctx, f.chat.ID)
	require.NoError(t, err)
	require.Equal(t, database.ChatStatusRunning, chat.Status, string(chat.LastError.RawMessage))
	require.Empty(t, f.toolParts(t, codersdk.ChatMessagePartTypeToolResult))
	require.Empty(t, f.controlRows(t))
	require.Equal(t, forkCLIControlEvents[:1], f.toolEvents())
	require.Len(t, f.streams(), 1)
}

// TestForkCLIControlStepRetry retries a step whose commit failed after the
// call ran, as a new worker would: the retry finds the call in history,
// replays the journal's record under the same request ID with no hook, and
// commits the result once.
func TestForkCLIControlStepRetry(t *testing.T) {
	t.Parallel()
	var armed, failed atomic.Bool
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control: forkCLIControlScope(),
		steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIControlCommand)},
		respondAll: func(event forkCLIHookEvent) (int, string) {
			if event.Type == agenthooks.EventPostToolUse && event.ToolName == chattool.ExecuteToolName {
				armed.Store(true)
			}
			return http.StatusOK, "{}"
		},
		wrap: func(db database.Store) database.Store {
			return forkCLIControlFailStore{Store: db, messages: func() error {
				if armed.CompareAndSwap(true, false) {
					failed.Store(true)
					return xerrors.New("connection reset by peer")
				}
				return nil
			}}
		},
	})
	f.wait(t, database.ChatStatusWaiting)
	require.True(t, failed.Load())
	streams := f.streams()
	require.Len(t, streams, 2)
	require.Contains(t, promptLoadRequestText(t, streams[1]), "No templates are available to this chat")
	require.Equal(t, forkCLIControlEvents, f.toolEvents())
	require.Len(t, f.toolParts(t, codersdk.ChatMessagePartTypeToolResult), 1)
	f.requireControlRow(t, forkclitool.EventCompleted)
}

// TestForkCLIControlStepInterrupt interrupts the chat while the call runs:
// the step commits no result of its own, so the interrupt answers the bash
// call as it answers any local tool call, and the chat does not fail.
func TestForkCLIControlStepInterrupt(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	release := make(chan struct{})
	var once atomic.Bool
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control: forkCLIControlScope(),
		steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIControlCommand)},
		respondAll: func(event forkCLIHookEvent) (int, string) {
			if event.Type == agenthooks.EventPreToolUse && event.ToolName == forkCLIListTemplates && once.CompareAndSwap(false, true) {
				close(started)
				<-release
			}
			return http.StatusOK, "{}"
		},
	})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	select {
	case <-started:
	case <-f.ctx.Done():
		t.Fatal("the inner pre hook never ran")
	}
	chat, err := f.store.db.GetChatByID(f.ctx, f.chat.ID)
	require.NoError(t, err)
	_, _, err = f.server.InterruptChat(f.ctx, chat)
	require.NoError(t, err)
	close(release)
	f.wait(t, database.ChatStatusWaiting)

	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 1)
	require.Contains(t, string(results[0].Result), interruptedToolResultErrorMessage)
	require.Len(t, f.streams(), 1)
	require.NotContains(t, f.toolEvents(), forkCLIToolEvent(agenthooks.EventPostToolUse, chattool.ExecuteToolName))
}

// TestForkCLIControlStepPolicyChange decides the committed call again when
// it runs: a policy that refuses it by then answers it with the refusal,
// with no inner hook and no journal row. The bash hooks run as for any
// refused bash call.
func TestForkCLIControlStepPolicyChange(t *testing.T) {
	t.Parallel()
	var closed atomic.Bool
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control: forkCLIControlScope(),
		steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIControlCommand)},
		respondAll: func(event forkCLIHookEvent) (int, string) {
			if event.Type == agenthooks.EventPreToolUse {
				closed.Store(true)
			}
			return http.StatusOK, "{}"
		},
		admit: func(forkCLIShellInput) error {
			if closed.Load() {
				return xerrors.New("bash is closed now")
			}
			return nil
		},
	})
	f.wait(t, database.ChatStatusWaiting)
	streams := f.streams()
	require.Len(t, streams, 2)
	require.Contains(t, promptLoadRequestText(t, streams[1]), "bash is closed now")
	require.Equal(t, []string{forkCLIControlEvents[0], forkCLIControlEvents[3]}, f.toolEvents())
	require.Empty(t, f.controlRows(t))
}

// TestForkCLIControlStepRefusals refuses a server control action that is
// not alone in its step, before any inner hook and with no journal row. A
// literal call beside it still runs.
func TestForkCLIControlStepRefusals(t *testing.T) {
	t.Parallel()
	const alone = askUserQuestionToolName + " runs on the server, so it must be the only tool call of its step. Call it again alone."
	for _, tc := range []struct {
		name  string
		steps func(t *testing.T) []chattest.AnthropicChunk
		count int
		// rows is the number of journal rows, all completed list_templates
		// calls.
		rows int
	}{{
		name: "TwoControls",
		steps: func(t *testing.T) []chattest.AnthropicChunk {
			return forkCLITwoCallStep(forkCLIBashStep(t, forkCLIPauseAsk), forkCLIBashStep(t, forkCLIPauseAsk))
		},
		count: 2,
	}, {
		name: "ControlBesideLiteral",
		steps: func(t *testing.T) []chattest.AnthropicChunk {
			return forkCLITwoCallStep(forkCLIBashStep(t, forkCLIPauseAsk), forkCLIBashStep(t, forkCLIControlCommand))
		},
		count: 1,
		rows:  1,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newForkCLIParkFixture(t, forkCLIParkOptions{
				control:  forkCLIControlScope(),
				planMode: true,
				steps:    [][]chattest.AnthropicChunk{tc.steps(t)},
			})
			f.wait(t, database.ChatStatusWaiting)
			streams := f.streams()
			require.Len(t, streams, 2)
			text := promptLoadRequestText(t, streams[1])
			require.Equal(t, tc.count, strings.Count(text, alone), text)
			for _, event := range f.toolEvents() {
				require.NotContains(t, event, askUserQuestionToolName)
			}
			rows := f.controlRows(t)
			require.Len(t, rows, tc.rows)
			for _, row := range rows {
				require.Equal(t, "builtin:"+forkCLIListTemplates, row.ToolID)
				require.Equal(t, string(forkclitool.EventCompleted), row.State)
			}
			if tc.rows > 0 {
				require.Contains(t, text, "No templates are available to this chat")
			}
		})
	}
}

// TestForkCLIControlUnsupported refuses a tool that ends the turn after it
// runs, unless it is a pause name, whose bash call ends the turn itself.
func TestForkCLIControlUnsupported(t *testing.T) {
	t.Parallel()
	stop := map[string]struct{}{"stopper": {}}
	for name := range forkCLIControlPauseNames {
		stop[name] = struct{}{}
	}
	prepared := turnEnvironment{StopAfterTools: stop}
	for name := range forkCLIControlPauseNames {
		require.Empty(t, forkCLIControlUnsupported(prepared, name))
	}
	require.Equal(t, "stopper cannot run from bash yet", forkCLIControlUnsupported(prepared, "stopper"))
	require.Empty(t, forkCLIControlUnsupported(prepared, forkCLIListTemplates))
}
