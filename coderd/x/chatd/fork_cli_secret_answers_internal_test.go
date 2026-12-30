package chatd

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

const (
	forkCLISecretValue    = "s3cr3t-value-1"
	forkCLISecretReadFile = "read_file"
)

var forkCLISecretAnswer = forkdb.ChatSecretAnswer{ToolCallID: "call_s", Value: forkCLISecretValue}

// forkCLISecretTools are the fake tools of a script turn that holds secret
// answers. Each one answers with the input it got.
type forkCLISecretTools map[string]forkCLIFakeTool

func newForkCLISecretTools() forkCLISecretTools {
	tools := forkCLISecretTools{}
	for _, name := range []string{chattool.ExecuteToolName, forkCLISecretReadFile, chattool.WriteFileToolName, chattool.EditFilesToolName, spawnAgentToolName} {
		tool := newForkCLITestTool(name)
		tool.run = func(_ context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewTextResponse("got " + call.Input), nil
		}
		tools[name] = tool
	}
	return tools
}

// install puts the tools in the turn of h, wrapped as withSecretAnswers
// wraps them for a turn that holds answers.
func (tools forkCLISecretTools) install(t *testing.T, h *forkCLIScriptHarness, answers ...forkdb.ChatSecretAnswer) {
	t.Helper()
	names := make([]string, 0, len(tools))
	for name := range tools {
		names = append(names, name)
	}
	slices.Sort(names)
	wrapped := make([]fantasy.AgentTool, 0, len(tools))
	for _, name := range names {
		wrapped = append(wrapped, secretAnswerTool{
			AgentTool:  tools[name],
			server:     h.s.server,
			chatID:     h.chat.ID,
			answers:    answers,
			substitute: slices.Contains(secretInputTools, name),
		})
	}
	d := newForkCLITestDispatcher(t, nil, wrapped...)
	snap, err := d.snapshot()
	require.NoError(t, err)
	h.prepared.forkCLI.snap = snap
	h.prepared.forkCLI.script.Dispatcher = *d
}

func forkCLICallResultText(result forkclitool.CallResult) string {
	var text strings.Builder
	for _, content := range result.Content {
		_, _ = text.WriteString(content.Text)
		_, _ = text.Write(content.JSON)
	}
	if result.Error != nil {
		_, _ = text.WriteString(string(result.Error.Code) + ": " + result.Error.Message)
	}
	return text.String()
}

// TestForkCLIScriptSecretAnswers runs a script whose calls hold a secret
// answer. Only write_file and edit_files get the value, every other tool
// is refused it, and placeholder text reaches them as it is.
func TestForkCLIScriptSecretAnswers(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	placeholder := secretPlaceholder(forkCLISecretAnswer.ToolCallID)
	number := forkdb.ChatSecretAnswer{ToolCallID: "call_n", Value: "1234567890"}
	h := newForkCLIScriptHarness(t, nil, nil)
	tools := newForkCLISecretTools()
	tools.install(t, h, forkCLISecretAnswer, number)

	calls := []struct {
		name, tool, input string
		// got is the input the tool gets, empty when the call is refused.
		got   string
		error string
		// code is the code of the refusal, invalid_input when empty.
		code forkclitool.ErrorCode
	}{
		{name: "WritePlaceholder", tool: chattool.WriteFileToolName, input: `{"path":"/a","content":"token=` + placeholder + `"}`, got: `{"content":"token=` + forkCLISecretValue + `","path":"/a"}`},
		{name: "WriteClear", tool: chattool.WriteFileToolName, input: `{"path":"/b","content":"token=` + forkCLISecretValue + `"}`, got: `{"content":"token=` + forkCLISecretValue + `","path":"/b"}`},
		{name: "EditClear", tool: chattool.EditFilesToolName, input: `{"files":[{"path":"/c","edits":[{"search":"x","replace":"` + forkCLISecretValue + `"}]}]}`, got: `{"files":[{"edits":[{"replace":"` + forkCLISecretValue + `","search":"x"}],"path":"/c"}]}`},
		{name: "ReadClear", tool: forkCLISecretReadFile, input: `{"path":"/` + forkCLISecretValue + `"}`, error: errForkCLISecretNotTaken.Error()},
		{name: "ExecuteClear", tool: chattool.ExecuteToolName, input: `{"command":"echo ` + forkCLISecretValue + `"}`, error: errForkCLISecretNotTaken.Error()},
		{name: "SpawnClear", tool: spawnAgentToolName, input: `{"prompt":"use ` + forkCLISecretValue + `"}`, error: errForkCLISecretNotTaken.Error()},
		{name: "ReadPlaceholder", tool: forkCLISecretReadFile, input: `{"path":"/` + placeholder + `"}`, got: `{"path":"/` + placeholder + `"}`},
		// Placeholder text passes the secret check, and the catalog then
		// refuses the tools a script cannot call.
		{name: "ExecutePlaceholder", tool: chattool.ExecuteToolName, input: `{"command":"echo ` + placeholder + `"}`, code: forkclitool.ErrorUnavailable, error: "execute cannot be called from a script"},
		{name: "SpawnPlaceholder", tool: spawnAgentToolName, input: `{"prompt":"use ` + placeholder + `"}`, code: forkclitool.ErrorStandalone, error: "spawn_agent must be called on its own, not from a script"},
		{name: "WriteKey", tool: chattool.WriteFileToolName, input: `{"path":"/d","` + forkCLISecretValue + `":"x"}`, error: errForkCLISecretStringOnly.Error()},
		{name: "WriteNumber", tool: chattool.WriteFileToolName, input: `{"path":"/e","mode":1234567890}`, error: errForkCLISecretStringOnly.Error()},
		{name: "WritePlaceholderKey", tool: chattool.WriteFileToolName, input: `{"path":"/f","` + placeholder + `":"x"}`, error: errSecretPlaceholderKey.Error()},
	}
	results := make(chan []forkclitool.CallResult, 1)
	h.agent.output = func(context.Context, string, *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
		peer := h.peer(ctx)
		got := make([]forkclitool.CallResult, 0, len(calls))
		var id uint64
		for _, call := range calls {
			id++
			got = append(got, forkCLIBridgeResult[forkclitool.CallResult](t, peer.do(ctx, id, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), call.tool, call.input))))
		}
		results <- got
		return workspacesdk.ProcessOutputResponse{Output: "printed " + forkCLISecretValue, ExitCode: forkCLIScriptExit(0)}, nil
	}
	call := forkCLIBashCall(forkCLIShellJSON(t, "cat "+placeholder+" | head"))

	result := forkCLIScriptExecuteResult(t, h.run(h.step(ctx, call), uuid.New(), call))
	require.True(t, result.Success)
	require.Equal(t, "printed "+placeholder, result.Output, "the output of the command is scrubbed")
	start := testutil.RequireReceive(ctx, t, h.agent.bridge.starts)
	require.Equal(t, "CODER_SECRET_ANSWER_1='"+forkCLISecretValue+"'; cat \"${CODER_SECRET_ANSWER_1}\" | head", start.Process.Command,
		"the command gets the value as a shell variable")

	got := testutil.RequireReceive(ctx, t, results)
	ran := map[string][]string{}
	for i, call := range calls {
		raw, err := json.Marshal(got[i])
		require.NoError(t, err)
		require.NotContains(t, string(raw), forkCLISecretValue, "%s: the result holds no value", call.name)
		if call.error != "" {
			require.Equal(t, forkclitool.CallError, got[i].Status, call.name)
			require.NotNil(t, got[i].Error, call.name)
			code := call.code
			if code == "" {
				code = forkclitool.ErrorInvalidInput
			}
			require.Equal(t, code, got[i].Error.Code, call.name)
			require.Equal(t, call.error, got[i].Error.Message, call.name)
		} else {
			require.Equal(t, forkclitool.CallCompleted, got[i].Status, "%s: %s", call.name, forkCLICallResultText(got[i]))
		}
		if call.got != "" {
			ran[call.tool] = append(ran[call.tool], call.got)
		}
	}
	for name, tool := range tools {
		require.Equal(t, ran[name], tool.calls(), "the inputs %s got", name)
	}
}

// TestForkCLIScriptSecretAnswersStoreNoFile runs a bash turn whose chat
// holds a secret answer. It stores no chat file: the attach_file of a
// script fails with the withheld note, the attach_file the model sees does
// not run, and the calls of a script run with the file guard on their
// context.
func TestForkCLIScriptSecretAnswersStoreNoFile(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptHarness(t, nil, nil)
	tools := newForkCLISecretTools()
	attach := newForkCLITestTool(attachFileToolName)
	tools[attachFileToolName] = attach
	guarded := make(chan bool, 1)
	read := tools[forkCLISecretReadFile]
	read.run = func(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
		guarded <- forkSecretRecordingWithheld(ctx)
		return fantasy.NewTextResponse("got " + call.Input), nil
	}
	tools[forkCLISecretReadFile] = read
	tools.install(t, h, forkCLISecretAnswer)

	results := make(chan []forkclitool.CallResult, 1)
	h.agent.output = func(context.Context, string, *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
		peer := h.peer(ctx)
		results <- []forkclitool.CallResult{
			forkCLIBridgeResult[forkclitool.CallResult](t, peer.do(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), attachFileToolName, `{"path":"/a"}`))),
			forkCLIBridgeResult[forkclitool.CallResult](t, peer.do(ctx, 2, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), forkCLISecretReadFile, `{"path":"/a"}`))),
		}
		return workspacesdk.ProcessOutputResponse{ExitCode: forkCLIScriptExit(0)}, nil
	}
	call := forkCLIBashCall(forkCLIShellJSON(t, "true"))
	result := forkCLIScriptExecuteResult(t, h.run(h.step(ctx, call), uuid.New(), call))
	require.True(t, result.Success)

	got := testutil.RequireReceive(ctx, t, results)
	require.Equal(t, forkclitool.CallError, got[0].Status, forkCLICallResultText(got[0]))
	require.NotNil(t, got[0].Error)
	require.Equal(t, forkclitool.ErrorToolFailed, got[0].Error.Code)
	require.Equal(t, attachWithheldNote, got[0].Error.Message)
	require.Equal(t, forkclitool.CallCompleted, got[1].Status, forkCLICallResultText(got[1]))
	require.True(t, testutil.RequireReceive(ctx, t, guarded), "a script call runs with the file guard")
	require.Contains(t, forkCLICallResultText(got[1]), recordingWithheldNote)

	projection := buildForkCLICatalog(h.prepared.forkCLI.script.Dispatcher.Env, nil).project()
	var native fantasy.AgentTool
	for _, tool := range projection.Tools {
		if tool.Info().Name == attachFileToolName {
			native = tool
		}
	}
	require.NotNil(t, native, "the model sees attach_file")
	for _, runCtx := range []context.Context{ctx, withSecretScriptRoute(ctx, &secretScriptRoute{answers: []forkdb.ChatSecretAnswer{forkCLISecretAnswer}})} {
		resp, err := native.Run(runCtx, fantasy.ToolCall{ID: "call_a", Name: attachFileToolName, Input: `{"path":"/a"}`})
		require.NoError(t, err)
		require.True(t, resp.IsError)
		require.Equal(t, attachWithheldNote, resp.Content)
	}
	require.Empty(t, attach.calls(), "attach_file never runs")
}

// TestForkCLIScriptSecretAnswersUnbridged runs a script on an agent that
// cannot bridge. The command still gets the value and its output is
// scrubbed.
func TestForkCLIScriptSecretAnswersUnbridged(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	placeholder := secretPlaceholder(forkCLISecretAnswer.ToolCallID)
	h := newForkCLIScriptHarness(t, nil, nil)
	newForkCLISecretTools().install(t, h, forkCLISecretAnswer)
	h.agent.dial = func(int) error { return forkCLIScriptDialStatus(http.StatusNotFound) }
	h.agent.output = func(context.Context, string, *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
		return workspacesdk.ProcessOutputResponse{Output: "printed " + forkCLISecretValue, ExitCode: forkCLIScriptExit(0)}, nil
	}
	call := forkCLIBashCall(forkCLIShellJSON(t, "cat "+placeholder))

	result := forkCLIScriptExecuteResult(t, h.run(h.step(ctx, call), uuid.New(), call))
	require.True(t, result.Success)
	require.Equal(t, "printed "+placeholder, result.Output)
	h.agent.mu.Lock()
	defer h.agent.mu.Unlock()
	require.Len(t, h.agent.starts, 1)
	require.Equal(t, "CODER_SECRET_ANSWER_1='"+forkCLISecretValue+"'; cat \"${CODER_SECRET_ANSWER_1}\"", h.agent.starts[0].Command)
}

// TestForkCLIScriptJournalSecretAnswerReplay replays a script call after
// the chat got a new answer whose value the call's input holds. The call
// is refused or replayed and never runs twice.
func TestForkCLIScriptJournalSecretAnswerReplay(t *testing.T) {
	t.Parallel()
	later := forkdb.ChatSecretAnswer{ToolCallID: "call_later", Value: "later-value-2"}
	for _, tc := range []struct {
		name, tool, input string
		// replayed is true when the replay returns the first outcome, and
		// false when it is refused.
		replayed bool
		message  string
	}{
		{name: "RefusedTool", tool: forkCLISecretReadFile, input: `{"path":"/` + later.Value + `"}`, message: errForkCLISecretNotTaken.Error()},
		{name: "Rebound", tool: chattool.WriteFileToolName, input: `{"path":"/a","content":"` + later.Value + `"}`, message: "request ID is bound to another call"},
		{name: "Placeholder", tool: chattool.WriteFileToolName, input: `{"path":"/a","content":"` + secretPlaceholder(forkCLISecretAnswer.ToolCallID) + `"}`, replayed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			h := newForkCLIScriptJournalHarness(t)
			tools := newForkCLISecretTools()
			tools.install(t, h.forkCLIScriptHarness, forkCLISecretAnswer)
			requestID := uuid.New()
			results := make(chan forkclitool.CallResult, 2)
			h.agent.output = func(context.Context, string, *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
				peer := h.peer(ctx)
				results <- forkCLIBridgeResult[forkclitool.CallResult](t, peer.do(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(requestID, tc.tool, tc.input)))
				return workspacesdk.ProcessOutputResponse{Output: "ok", ExitCode: forkCLIScriptExit(0)}, nil
			}
			call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
			id := uuid.New()

			require.True(t, forkCLIScriptExecuteResult(t, h.run(h.step(ctx, call), id, call)).Success)
			first := testutil.RequireReceive(ctx, t, results)
			require.Equal(t, forkclitool.CallCompleted, first.Status, forkCLICallResultText(first))
			require.Len(t, tools[tc.tool].calls(), 1)

			// The next turn holds the later answer.
			tools.install(t, h.forkCLIScriptHarness, forkCLISecretAnswer, later)
			h.agent.mu.Lock()
			delete(h.agent.launched, id.String())
			h.agent.mu.Unlock()
			require.True(t, forkCLIScriptExecuteResult(t, h.run(h.step(ctx, call), id, call)).Success)
			second := testutil.RequireReceive(ctx, t, results)
			require.Len(t, tools[tc.tool].calls(), 1, "the tool ran once")
			if tc.replayed {
				require.Equal(t, first, second)
				return
			}
			require.Equal(t, forkclitool.CallError, second.Status)
			require.Equal(t, forkclitool.ErrorInvalidInput, second.Error.Code)
			require.Equal(t, tc.message, second.Error.Message)
		})
	}
}

func TestForkCLISecretCallInput(t *testing.T) {
	t.Parallel()
	long := forkdb.ChatSecretAnswer{ToolCallID: "call_long", Value: forkCLISecretValue + "-longer"}
	short := forkdb.ChatSecretAnswer{ToolCallID: "call_short", Value: "short"}
	quoted := forkdb.ChatSecretAnswer{ToolCallID: "call_q", Value: `pa"ss"word`}
	answers := []forkdb.ChatSecretAnswer{forkCLISecretAnswer, long, short, quoted}
	write := "builtin:" + chattool.WriteFileToolName
	read := "builtin:" + forkCLISecretReadFile
	for _, tc := range []struct {
		name, tool, input string
		want              string
		err               error
	}{
		{name: "NoValue", tool: read, input: `{ "path" : "/a" }`, want: `{ "path" : "/a" }`},
		{name: "Short", tool: read, input: `{"path":"short"}`, want: `{"path":"short"}`},
		{name: "Placeholder", tool: read, input: `{"path":"{{secret:call_s}}"}`, want: `{"path":"{{secret:call_s}}"}`},
		{name: "Value", tool: write, input: `{"content":"a ` + forkCLISecretValue + ` b"}`, want: `{"content":"a {{secret:call_s}} b"}`},
		{name: "LongestFirst", tool: write, input: `{"content":"` + long.Value + `"}`, want: `{"content":"{{secret:call_long}}"}`},
		{name: "Quoted", tool: write, input: `{"content":"<` + `pa\"ss\"word` + `>"}`, want: `{"content":"<{{secret:call_q}}>"}`},
		{name: "EscapedForm", tool: write, input: `{"content":"pa\\\"ss\\\"word"}`, err: errForkCLISecretForm},
		{name: "NotTaken", tool: read, input: `{"path":"` + forkCLISecretValue + `"}`, err: errForkCLISecretNotTaken},
		{name: "OtherSource", tool: "mcp:x:" + chattool.WriteFileToolName, input: `{"content":"` + forkCLISecretValue + `"}`, err: errForkCLISecretNotTaken},
		{name: "Key", tool: write, input: `{"` + forkCLISecretValue + `":"x"}`, err: errForkCLISecretStringOnly},
		{name: "PlaceholderKey", tool: write, input: `{"{{secret:call_short}}":"x"}`, err: errSecretPlaceholderKey},
		{name: "PlaceholderKeyNotTaken", tool: read, input: `{"{{secret:call_short}}":"x"}`, want: `{"{{secret:call_short}}":"x"}`},
		{name: "Number", tool: write, input: `{"n":` + "12345678" + `}`, want: `{"n":12345678}`},
		{name: "NotJSON", tool: write, input: forkCLISecretValue, err: errForkCLISecretStringOnly},
		{name: "NotJSONNoValue", tool: write, input: `{"a":`, want: `{"a":`},
		{name: "DuplicateKey", tool: write, input: `{"content":"` + forkCLISecretValue + `","content":"x"}`, err: errForkCLISecretStringOnly},
		{name: "DuplicateKeyNotTaken", tool: read, input: `{"path":"` + forkCLISecretValue + `","path":"/a"}`, err: errForkCLISecretStringOnly},
		{name: "DuplicateKeyReplaced", tool: write, input: `{"content":"` + forkCLISecretValue + `","content":"a ` + forkCLISecretValue + `"}`, want: `{"content":"a {{secret:call_s}}"}`},
		{name: "TrailingData", tool: write, input: `{} "` + forkCLISecretValue + `"`, err: errForkCLISecretStringOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := forkCLISecretCallInput(tc.tool, json.RawMessage(tc.input), answers)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, string(got))
		})
	}

	t.Run("NumberValue", func(t *testing.T) {
		t.Parallel()
		_, err := forkCLISecretCallInput(write, json.RawMessage(`{"n":[1234567890]}`), []forkdb.ChatSecretAnswer{{ToolCallID: "call_n", Value: "1234567890"}})
		require.ErrorIs(t, err, errForkCLISecretStringOnly)
	})
}

func TestSubstituteSecretAnswersJSON(t *testing.T) {
	t.Parallel()
	answers := []forkdb.ChatSecretAnswer{
		{ToolCallID: "call_a", Value: `<"a"&{{secret:call_b}}>`},
		{ToolCallID: "call_b", Value: "b-value"},
	}
	for _, tc := range []struct {
		name, input, want string
		err               error
	}{
		{name: "None", input: `{ "a" : "x" }`, want: `{ "a" : "x" }`},
		{name: "String", input: `{"a":"x {{secret:call_a}} y","b":["{{secret:call_b}}"]}`, want: `{"a":"x <\"a\"&{{secret:call_b}}> y","b":["b-value"]}`},
		{name: "Key", input: `{"{{secret:call_b}}":"x"}`, err: errSecretPlaceholderKey},
		{name: "NotJSON", input: `{{secret:call_b}}`, want: `{{secret:call_b}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := substituteSecretAnswersJSON(tc.input, answers)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestForkCLINameBashInQuestions checks that the secret answer text of
// ask_user_question names bash in a turn that has the CLI.
func TestForkCLINameBashInQuestions(t *testing.T) {
	t.Parallel()
	question := descendantQuestionTool{AgentTool: chattool.NewAskUserQuestionTool(chattool.AskUserQuestionOptions{})}
	other := newForkCLITestTool(forkCLISecretReadFile)
	for name, tools := range map[string][]fantasy.AgentTool{
		"Bare":    {other, question},
		"Wrapped": {other, secretAnswerTool{AgentTool: question}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			named := forkCLINameBashInQuestions(tools)
			require.Contains(t, named[1].Info().Description, "in bash, write_file or edit_files input")
			require.NotContains(t, named[1].Info().Description, "execute")
			require.Contains(t, tools[1].Info().Description, "in execute, write_file or edit_files input", "the turn's tools are unchanged")
			require.Equal(t, other.Info(), named[0].Info())
		})
	}
}
