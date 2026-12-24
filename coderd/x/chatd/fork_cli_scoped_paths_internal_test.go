package chatd

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

// newForkCLIPathTool returns a fake file tool whose input schema the model
// tool of name accepts.
func newForkCLIPathTool(name string) forkCLIFakeTool {
	tool := newForkCLITestTool(name)
	if name == "edit_files" {
		tool.params = map[string]any{"files": map[string]any{"type": "array"}}
		return tool
	}
	tool.params = map[string]any{"path": map[string]any{"type": "string"}}
	return tool
}

// forkCLICancelingSlot admits a call and ends its context, as a script that
// stops right after admission does.
type forkCLICancelingSlot struct{ cancel context.CancelFunc }

func (s forkCLICancelingSlot) admit(ctx context.Context, _ fantasy.ToolCallContent) (forkCLIAdmission, *forkclitool.Error) {
	s.cancel()
	return forkCLIAdmission{ctx: ctx}, nil
}

func (forkCLICancelingSlot) settle(fantasy.ToolResultContent, error) {}

// TestForkCLIDispatchTouchedPathsOverride shows that a hook override A->B
// leaves B as the evidence, as the transcript row of a model call does, so
// the rule scoped to B is the one a later turn would attach.
func TestForkCLIDispatchTouchedPathsOverride(t *testing.T) {
	t.Parallel()
	const (
		original = "/home/coder/proj/a/main.go"
		override = "/home/coder/proj/b/main.go"
	)
	hooks, _ := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
		return http.StatusOK, forkCLIAllowOverride(`{"path":"` + override + `"}`)
	})
	tool := newForkCLIPathTool("read_file")
	d := newForkCLITestDispatcher(t, hooks, tool)
	ctx := testutil.Context(t, testutil.WaitShort)

	outcome := d.Dispatch(ctx, forkCLITestGrant(t, d), forkCLITestCall("read_file", `{"path":"`+original+`"}`))

	require.NoError(t, outcome.Err)
	require.Equal(t, forkclitool.CallCompleted, outcome.Result.Status)
	require.Equal(t, []string{`{"path":"` + override + `"}`}, tool.calls())
	require.Equal(t, []string{override}, outcome.touchedPaths)

	// The model path: the same hooks rewrite the call, and the row it
	// persists holds the rewritten input.
	call := fantasy.ToolCallContent{ToolCallID: "call_model", ToolName: "read_file", Input: `{"path":"` + original + `"}`}
	preflight, err := d.Hooks.PreflightPendingToolCalls(ctx, d.HookChat, []fantasy.ToolCallContent{call})
	require.NoError(t, err)
	rewritten := chathooks.ApplyAdmittedToolCalls([]fantasy.Content{call}, preflight)
	require.Len(t, rewritten, 1)
	modelCall, ok := fantasy.AsContentType[fantasy.ToolCallContent](rewritten[0])
	require.True(t, ok)
	modelTouched := touchedFilePaths([]database.ChatMessage{toolCallMessage(t, map[string]string{"read_file": modelCall.Input})})
	require.Equal(t, modelTouched, outcome.touchedPaths)

	const (
		ruleA = "/home/coder/proj/.cursor/rules/a.mdc"
		ruleB = "/home/coder/proj/.cursor/rules/b.mdc"
	)
	rules := []database.ChatContextResource{
		globRuleResource(t, ruleA, "rule for a", "a/**"),
		globRuleResource(t, ruleB, "rule for b", "b/**"),
	}
	sources := func(touched []string) []string {
		var out []string
		for _, part := range scopedRuleParts(rules, "/home/coder", touched) {
			out = append(out, part.ContextFilePath)
		}
		return out
	}
	require.Equal(t, []string{ruleB}, sources(outcome.touchedPaths))
	require.Equal(t, sources(modelTouched), sources(outcome.touchedPaths))
	require.Equal(t, []string{ruleA}, sources([]string{original}), "the control: the original path selects the other rule")
}

func TestForkCLIDispatchTouchedPaths(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		tool  string
		input string
		want  []string
	}{
		{name: "ReadFile", tool: "read_file", input: `{"path":"/p/a.go"}`, want: []string{"/p/a.go"}},
		{name: "WriteFile", tool: "write_file", input: `{"path":"/p/b.go","content":"package b"}`, want: []string{"/p/b.go"}},
		{
			name:  "EditFilesInOrderDistinct",
			tool:  "edit_files",
			input: `{"files":[{"path":"/p/c.go","edits":[]},{"path":""},{"path":"/p/a.go"},{"path":"/p/c.go"}]}`,
			want:  []string{"/p/c.go", "/p/a.go"},
		},
		{name: "RelativePath", tool: "read_file", input: `{"path":"src/a.go"}`, want: []string{"src/a.go"}},
		{name: "EmptyPath", tool: "read_file", input: `{"path":""}`},
		{name: "NotAFileTool", tool: "todo_read", input: `{"path":"/p/a.go"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tool := newForkCLIPathTool(tt.tool)
			d := newForkCLITestDispatcher(t, nil, tool)

			outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), forkCLITestGrant(t, d), forkCLITestCall(tt.tool, tt.input))

			require.NoError(t, outcome.Err)
			require.Equal(t, forkclitool.CallCompleted, outcome.Result.Status)
			require.Len(t, tool.calls(), 1)
			require.Equal(t, tt.want, outcome.touchedPaths)
			require.Equal(t, tt.want, touchedFilePaths([]database.ChatMessage{toolCallMessage(t, map[string]string{tt.tool: tt.input})}),
				"the model row of the same call reads the same paths")
		})
	}
}

// TestForkCLIDispatchTouchedPathsPlaceholder shows that the evidence keeps
// the placeholder form the model wrote and the transcript row holds, never
// the value the secret answer wrapper substitutes into the run.
func TestForkCLIDispatchTouchedPathsPlaceholder(t *testing.T) {
	t.Parallel()
	const value = "secret-dir-value"
	placeholder := secretPlaceholder("ask")
	inner := newForkCLIPathTool("write_file")
	tool := secretAnswerTool{
		AgentTool:  inner,
		answers:    []forkdb.ChatSecretAnswer{{ToolCallID: "ask", Value: value}},
		substitute: true,
	}
	d := newForkCLITestDispatcher(t, nil, tool)
	input := `{"path":"/home/coder/` + placeholder + `/x.go","content":"x"}`

	outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), forkCLITestGrant(t, d), forkCLITestCall("write_file", input))

	require.NoError(t, outcome.Err)
	require.Equal(t, forkclitool.CallCompleted, outcome.Result.Status)
	require.Equal(t, []string{`{"path":"/home/coder/` + value + `/x.go","content":"x"}`}, inner.calls(), "the control: the run got the value")
	require.Equal(t, []string{"/home/coder/" + placeholder + "/x.go"}, outcome.touchedPaths)
	for _, p := range outcome.touchedPaths {
		require.NotContains(t, p, value)
	}
}

// TestForkCLIDispatchTouchedPathsNone covers calls that leave no evidence:
// a tool of another source that shares a file tool's name, and a call that
// never started. Each case first shows that the same tool leaves evidence
// when its call runs, where it can.
func TestForkCLIDispatchTouchedPathsNone(t *testing.T) {
	t.Parallel()
	const input = `{"path":"/p/a.go"}`

	t.Run("MCPLookalike", func(t *testing.T) {
		t.Parallel()
		tool := forkCLITestMCPTool{forkCLIFakeTool: newForkCLIPathTool("read_file"), serverID: uuid.New()}
		d := newForkCLITestDispatcher(t, nil, tool)

		outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), forkCLITestGrant(t, d), forkCLITestCallID(tool.id(), input))

		require.Equal(t, forkclitool.CallCompleted, outcome.Result.Status)
		require.Len(t, tool.calls(), 1, "the lookalike ran")
		require.Nil(t, outcome.touchedPaths)
	})

	t.Run("WorkspaceMCPLookalike", func(t *testing.T) {
		t.Parallel()
		tool := forkCLITestWorkspaceMCPTool{forkCLIFakeTool: newForkCLIPathTool("edit_files"), server: "ws"}
		d := newForkCLITestDispatcher(t, nil, tool)

		outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), forkCLITestGrant(t, d), forkCLITestCallID(tool.id(), `{"files":[{"path":"/p/a.go"}]}`))

		require.Equal(t, forkclitool.CallCompleted, outcome.Result.Status)
		require.Len(t, tool.calls(), 1, "the lookalike ran")
		require.Nil(t, outcome.touchedPaths)
	})

	t.Run("DynamicLookalike", func(t *testing.T) {
		t.Parallel()
		tool := newForkCLIPathTool("read_file")
		d := newForkCLITestDispatcher(t, nil, tool)
		delete(d.Env.BuiltinToolNames, "read_file")
		d.Env.DynamicToolNames = map[string]bool{"read_file": true}

		outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), forkCLITestGrant(t, d), forkCLITestCallID("dynamic:read_file", input))

		requireForkCLIError(t, outcome, forkclitool.CallError, forkclitool.ErrorUnavailable)
		require.Empty(t, tool.calls())
		require.Nil(t, outcome.touchedPaths)
	})

	t.Run("Denied", func(t *testing.T) {
		t.Parallel()
		hooks, _ := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
			return http.StatusOK, `{"permission":{"decision":"deny","reason":"no"}}`
		})
		tool := newForkCLIPathTool("read_file")
		d := newForkCLITestDispatcher(t, hooks, tool)

		outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), forkCLITestGrant(t, d), forkCLITestCall("read_file", input))

		requireForkCLIError(t, outcome, forkclitool.CallDenied, forkclitool.ErrorDenied)
		require.Empty(t, tool.calls())
		require.Nil(t, outcome.touchedPaths)
	})

	t.Run("InvalidOverride", func(t *testing.T) {
		t.Parallel()
		hooks, _ := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
			return http.StatusOK, forkCLIAllowOverride(`{"path":7}`)
		})
		tool := newForkCLIPathTool("read_file")
		d := newForkCLITestDispatcher(t, hooks, tool)

		outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), forkCLITestGrant(t, d), forkCLITestCall("read_file", input))

		require.Error(t, outcome.Err)
		require.Empty(t, tool.calls())
		require.Nil(t, outcome.touchedPaths)
	})

	for _, invalid := range []string{`not json`, `{"path":7}`} {
		t.Run("Invalid "+invalid, func(t *testing.T) {
			t.Parallel()
			tool := newForkCLIPathTool("read_file")
			d := newForkCLITestDispatcher(t, nil, tool)

			outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), forkCLITestGrant(t, d), forkCLITestCall("read_file", invalid))

			requireForkCLIError(t, outcome, forkclitool.CallError, forkclitool.ErrorInvalidInput)
			require.Empty(t, tool.calls())
			require.Nil(t, outcome.touchedPaths)
		})
	}

	t.Run("PolicyRefusal", func(t *testing.T) {
		t.Parallel()
		tool := newForkCLIPathTool("read_file")
		d := newForkCLITestDispatcher(t, nil, tool)
		d.Classify = func(forkCLIToolIdentity) forkCLIAuthority { return forkCLIAuthorityUnknown }

		outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), forkCLITestGrant(t, d), forkCLITestCall("read_file", input))

		requireForkCLIError(t, outcome, forkclitool.CallError, forkclitool.ErrorUnavailable)
		require.Empty(t, tool.calls())
		require.Nil(t, outcome.touchedPaths)
	})

	t.Run("CanceledBeforeStart", func(t *testing.T) {
		t.Parallel()
		tool := newForkCLIPathTool("read_file")
		d := newForkCLITestDispatcher(t, nil, tool)
		ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitShort))
		cancel()

		outcome := d.Dispatch(ctx, forkCLITestGrant(t, d), forkCLITestCall("read_file", input))

		requireForkCLIError(t, outcome, forkclitool.CallCanceled, forkclitool.ErrorCanceled)
		require.Empty(t, tool.calls())
		require.Nil(t, outcome.touchedPaths)
	})

	// The context ends after the hooks admitted the call and before the
	// handler runs, so ExecuteLocalTools stops before it stamps a start.
	t.Run("CanceledBeforeRun", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitShort))
		tool := newForkCLIPathTool("read_file")
		d := newForkCLITestDispatcher(t, nil, tool)
		schedule := func(fantasy.AgentTool, fantasy.ToolCallContent, bool) forkCLISlot {
			return forkCLICancelingSlot{cancel: cancel}
		}

		outcome := d.dispatch(ctx, forkCLITestGrant(t, d), forkCLITestCall("read_file", input), schedule, nil)

		requireForkCLIError(t, outcome, forkclitool.CallCanceled, forkclitool.ErrorCanceled)
		require.Empty(t, tool.calls())
		require.Nil(t, outcome.Billed)
		require.Nil(t, outcome.touchedPaths)
	})

	t.Run("CanceledAfterStart", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitShort))
		tool := newForkCLIPathTool("read_file")
		tool.run = func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			cancel()
			return fantasy.NewTextResponse("done"), nil
		}
		d := newForkCLITestDispatcher(t, nil, tool)

		outcome := d.Dispatch(ctx, forkCLITestGrant(t, d), forkCLITestCall("read_file", input))

		requireForkCLIError(t, outcome, forkclitool.CallUncertain, forkclitool.ErrorUncertain)
		require.Len(t, tool.calls(), 1)
		require.Equal(t, []string{"/p/a.go"}, outcome.touchedPaths, "a call that started may have touched its file")
	})

	t.Run("Halted", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		tool := forkCLIHaltingTestTool{forkCLISerialTestTool{newForkCLIPathTool("write_file")}}
		tool.run = func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewTextErrorResponse("disk full"), nil
		}
		c := newForkCLITestCoordinator(t, newForkCLITestDispatcher(t, nil, tool), 4)

		failed := c.Call(ctx, forkCLITestCall("write_file", `{"path":"/p/a.go","content":"x"}`))
		requireForkCLIError(t, failed, forkclitool.CallError, forkclitool.ErrorToolFailed)
		require.Equal(t, []string{"/p/a.go"}, failed.touchedPaths, "the control: the failed write started")

		halted := c.Call(ctx, forkCLITestCall("write_file", `{"path":"/p/b.go","content":"x"}`))
		requireForkCLIError(t, halted, forkclitool.CallError, forkclitool.ErrorToolFailed)
		require.Equal(t, forkCLIHaltedText, halted.Result.Error.Message)
		require.Len(t, tool.calls(), 1)
		require.Nil(t, halted.touchedPaths)
	})
}

// TestForkCLIJournalTouchedPaths shows that the evidence stays on the
// server: the result, the logs and the journal events hold none of it, only
// the server-only admission record of the call does, and a journal replay of
// a started call leaves none, since nothing ran again.
func TestForkCLIJournalTouchedPaths(t *testing.T) {
	t.Parallel()
	const (
		original = "/home/coder/proj/original.go"
		override = "/home/coder/proj/override-sentinel-7f3a.go"
	)
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkCLIJournalFixture(t)
	hooks, _ := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
		return http.StatusOK, forkCLIAllowOverride(`{"path":"` + override + `"}`)
	})
	tool := newForkCLIPathTool("read_file")
	d := newForkCLITestDispatcher(t, hooks, tool)
	sink := &forkCLIRedactionSink{}
	d.Logger = slog.Make(sink).Leveled(slog.LevelDebug)
	scope := f.scope(t)
	c := f.coordinator(t, d, scope)
	inv := forkCLITestCall("read_file", `{"path":"`+original+`"}`)

	first := c.Call(ctx, inv)
	require.NoError(t, first.Err)
	require.Equal(t, forkclitool.CallCompleted, first.Result.Status)
	require.Equal(t, []string{override}, first.touchedPaths, "the control: the evidence holds the override")

	replayed := c.Call(ctx, inv)
	require.NoError(t, replayed.Err)
	require.Equal(t, first.Result, replayed.Result)
	require.Nil(t, replayed.touchedPaths)
	require.Len(t, tool.calls(), 1)

	// The hook results carry the hook's own output, the override included,
	// as they do for a model call, so they are left out here.
	for _, outcome := range []forkCLIOutcome{first, replayed} {
		outcome.HookResults = nil
		encoded := forkCLIRedactionJSON(t, outcome)
		require.NotContains(t, encoded, override)
		require.NotContains(t, encoded, "touchedPaths")
		require.NotContains(t, forkCLIRedactionJSON(t, outcome.Result), override)
		require.NotContains(t, forkCLIRedactionErr(outcome.Err), override)
	}
	row, ok := f.row(ctx, t, inv.RequestID)
	require.True(t, ok, "the control: the journal holds the call")
	require.Equal(t, []string{override}, row.TouchedPaths)
	require.NotContains(t, string(row.Input.RawMessage), override, "the journal input is what the CLI sent")
	effective := f.effectiveInput(ctx, t, scope, inv.RequestID)
	require.Equal(t, forkclijournal.InputStored, effective.State)
	require.Contains(t, string(effective.Input), override)
	fdb, err := forkdb.From(f.db)
	require.NoError(t, err)
	events, err := fdb.ListChatNestedCallEvents(ctx, forkdb.ListChatNestedCallEventsParams{ChatID: f.chat.ID, LimitCount: 100})
	require.NoError(t, err)
	require.NotEmpty(t, events)
	encodedEvents, err := json.Marshal(events)
	require.NoError(t, err)
	require.NotContains(t, string(encodedEvents), override)
	logs := strings.Join(sink.recorded(), "\n")
	require.NotEmpty(t, logs, "the control: the dispatcher logged")
	require.NotContains(t, logs, override)
}
