package chatd

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"charm.land/fantasy"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

type forkCLISDKArgs struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// forkCLISDKTool is a client tool built with codersdk.NewDynamicTool, the
// way an SDK client declares one. Its handler records the arguments it
// parsed, so a test can run the client side of a pending call.
type forkCLISDKTool struct {
	tool codersdk.DynamicTool
	mu   sync.Mutex
	args []forkCLISDKArgs
}

func newForkCLISDKTool() *forkCLISDKTool {
	s := &forkCLISDKTool{}
	s.tool = codersdk.NewDynamicTool("sdk_tool", "a client tool",
		func(_ context.Context, args forkCLISDKArgs, _ codersdk.DynamicToolCall) (codersdk.DynamicToolResponse, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.args = append(s.args, args)
			return codersdk.DynamicToolResponse{Content: "ok"}, nil
		})
	return s
}

// run runs the client side of each call the way the SDK does: it gets the
// stream's tool call and hands the handler the same three fields.
func (s *forkCLISDKTool) run(t *testing.T, calls []codersdk.ChatStreamToolCall) []forkCLISDKArgs {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	start := len(s.recorded())
	for _, call := range calls {
		require.Equal(t, s.tool.Name, call.ToolName)
		response, err := s.tool.Handler(ctx, codersdk.DynamicToolCall(call))
		require.NoError(t, err)
		require.False(t, response.IsError, response.Content)
	}
	return s.recorded()[start:]
}

func (s *forkCLISDKTool) recorded() []forkCLISDKArgs {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]forkCLISDKArgs(nil), s.args...)
}

// newForkCLIClientPendingFixture is the preflight fixture with the SDK
// tool added through appendDynamicTools, as a turn adds a chat's dynamic
// tools. It also returns the dispatcher, which takes another snapshot of
// the same tools.
func newForkCLIClientPendingFixture(t *testing.T, sdk *forkCLISDKTool, respond func(forkCLIHookEvent) (int, string)) (forkCLIPreflightFixture, *forkCLIDispatcher) {
	t.Helper()
	var dispatcher *forkCLIDispatcher
	f := newForkCLIPreflightFixture(t, respond, func(d *forkCLIDispatcher) {
		dispatcher = d
		raw, err := json.Marshal([]codersdk.DynamicTool{sdk.tool})
		require.NoError(t, err)
		tools, names, err := appendDynamicTools(context.Background(), slogtest.Make(t, nil), d.Env.Tools,
			pqtype.NullRawMessage{RawMessage: raw, Valid: true}, database.NullChatPlanMode{}, database.NullChatMode{}, nil)
		require.NoError(t, err)
		require.Equal(t, map[string]bool{"sdk_tool": true}, names)
		d.Env.Tools = tools
		d.Env.DynamicToolNames["sdk_tool"] = true
	})
	return f, dispatcher
}

// forkCLIPendingHistory is an assistant message with calls, followed by a
// tool message that answers the IDs in answered.
func forkCLIPendingHistory(t *testing.T, calls []fantasy.ToolCallContent, answered ...string) []database.ChatMessage {
	t.Helper()
	row := func(role database.ChatMessageRole, id int64, parts []codersdk.ChatMessagePart) database.ChatMessage {
		content, err := chatprompt.MarshalParts(parts)
		require.NoError(t, err)
		return database.ChatMessage{ID: id, Role: role, Content: content, ContentVersion: chatprompt.CurrentContentVersion}
	}
	parts := make([]codersdk.ChatMessagePart, 0, len(calls))
	names := make(map[string]string, len(calls))
	for _, call := range calls {
		parts = append(parts, codersdk.ChatMessageToolCall(call.ToolCallID, call.ToolName, json.RawMessage(call.Input)))
		names[call.ToolCallID] = call.ToolName
	}
	messages := []database.ChatMessage{row(database.ChatMessageRoleAssistant, 1, parts)}
	if len(answered) > 0 {
		results := make([]codersdk.ChatMessagePart, 0, len(answered))
		for _, id := range answered {
			results = append(results, codersdk.ChatMessageToolResult(id, names[id], json.RawMessage(`"done"`), false, false))
		}
		messages = append(messages, row(database.ChatMessageRoleTool, 2, results))
	}
	return messages
}

// forkCLIStreamCalls converts pending calls the way actionRequiredFromHistory
// does, through the JSON the stream sends.
func forkCLIStreamCalls(t *testing.T, pending ...pendingDynamicToolCall) []codersdk.ChatStreamToolCall {
	t.Helper()
	event := codersdk.ChatStreamActionRequired{}
	for _, call := range pending {
		event.ToolCalls = append(event.ToolCalls, codersdk.ChatStreamToolCall{
			ToolCallID: call.ToolCallID, ToolName: call.ToolName, Args: call.Args,
		})
	}
	raw, err := json.Marshal(event)
	require.NoError(t, err)
	var decoded codersdk.ChatStreamActionRequired
	require.NoError(t, json.Unmarshal(raw, &decoded))
	return decoded.ToolCalls
}

func forkCLIOverrideCommand(t *testing.T, command string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"command": command})
	require.NoError(t, err)
	return string(raw)
}

// TestForkCLIClientPendingParity projects an admitted client control action
// and compares it with the direct dynamic path for the same SDK tool: the
// pending call the history gives for a direct call, the stream's tool call
// and what the SDK handler parses. A rewrite changes the arguments, and
// the projection carries the rewritten arguments and no part of the bash
// input.
func TestForkCLIClientPendingParity(t *testing.T) {
	t.Parallel()
	const want = `{"name":"b","count":2}`
	cases := []struct {
		name     string
		command  string
		override string
	}{
		{name: "Inline", command: `coder tool sdk_tool --json '` + want + `'`},
		{name: "JSONRewrite", command: `coder tool sdk_tool --json '{"name":"a","count":1}'`, override: `coder tool sdk_tool --json '` + want + `'`},
		{name: "FlagRewrite", command: `coder tool sdk_tool --name a --count 1`, override: `coder tool sdk_tool --name b --count 2`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitShort)
			sdk := newForkCLISDKTool()
			var respond func(forkCLIHookEvent) (int, string)
			if tc.override != "" {
				respond = func(forkCLIHookEvent) (int, string) {
					return http.StatusOK, forkCLIAllowOverride(forkCLIOverrideCommand(t, tc.override))
				}
			}
			f, _ := newForkCLIClientPendingFixture(t, sdk, respond)
			dynamicNames := f.snap.env.DynamicToolNames

			direct := fantasy.ToolCallContent{ToolCallID: "call_direct", ToolName: "sdk_tool", Input: want}
			_, directPending, _, err := unresolvedToolCallsFromHistory(forkCLIPendingHistory(t, []fantasy.ToolCallContent{direct}), dynamicNames)
			require.NoError(t, err)
			require.Len(t, directPending, 1)

			call := forkCLIBashCall(forkCLIShellJSON(t, tc.command))
			history := forkCLIPendingHistory(t, []fantasy.ToolCallContent{call})
			plan := f.snap.preflightShell(ctx, f.hooks, forkCLIShellDetached, call)
			require.Nil(t, plan.Preflight.Result)
			require.NoError(t, plan.Preflight.Err)
			require.Equal(t, forkCLIControlClient, plan.Decision.Route)

			pending, err := f.snap.clientPending(history, call, plan)
			require.NoError(t, err)
			// The hooks ran once, in preflightShell, and not again.
			require.Len(t, f.consumer.recorded(), 1)
			require.Equal(t, call.ToolCallID, pending.ToolCallID)
			require.Equal(t, directPending[0].ToolName, pending.ToolName)
			require.JSONEq(t, directPending[0].Args, pending.Args)

			// The arguments are the tool's own object, never the bash input.
			var keys map[string]json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(pending.Args), &keys))
			require.Len(t, keys, 2)
			require.Contains(t, keys, "name")
			require.Contains(t, keys, "count")
			require.NotContains(t, pending.Args, "coder tool")
			require.NotContains(t, pending.Args, "command")
			require.NotContains(t, pending.Args, "description")
			require.NotEqual(t, call.Input, pending.Args)

			stream := forkCLIStreamCalls(t, pending)
			directStream := forkCLIStreamCalls(t, directPending...)
			require.Equal(t, directStream[0].ToolName, stream[0].ToolName)
			require.Equal(t, call.ToolCallID, stream[0].ToolCallID)
			require.Equal(t, sdk.run(t, directStream), sdk.run(t, stream))
			require.Equal(t, []forkCLISDKArgs{{Name: "b", Count: 2}, {Name: "b", Count: 2}}, sdk.recorded())

			// Nothing ran on the server, and the history is unchanged: it
			// still holds the bash call, which the core derivation sees as a
			// local call and not as a pending dynamic call.
			requireForkCLINoneRan(t, f.tools)
			local, stillPending, _, err := unresolvedToolCallsFromHistory(history, dynamicNames)
			require.NoError(t, err)
			require.Empty(t, stillPending)
			require.Len(t, local, 1)
			require.Equal(t, call.ToolCallID, local[0].ToolCallID)
			require.Equal(t, forkCLIBashToolName, local[0].ToolName)
			require.Equal(t, call.Input, local[0].Input)
		})
	}
}

// TestForkCLIClientPendingRejects projects nothing unless the bash call is
// the only, unanswered call of the last step and its preflight admitted it
// as a client control action of this turn.
func TestForkCLIClientPendingRejects(t *testing.T) {
	t.Parallel()
	const command = `coder tool sdk_tool --json '{"name":"b","count":2}'`
	type input struct {
		dispatcher *forkCLIDispatcher
		snap       *forkCLISnapshot
		history    []database.ChatMessage
		call       fantasy.ToolCallContent
		plan       forkCLIShellPlan
	}
	other := fantasy.ToolCallContent{ToolCallID: "call_other", ToolName: "read_file", Input: `{"path":"a"}`}
	sibling := fantasy.ToolCallContent{ToolCallID: "call_sibling", ToolName: "sdk_tool", Input: `{"name":"c","count":3}`}
	rewrite := forkCLIAllowOverride(forkCLIOverrideCommand(t, `coder tool sdk_tool --json '{"name":"z","count":9}'`))
	cases := []struct {
		name     string
		command  string
		shell    forkCLIShellState
		respond  func(forkCLIHookEvent) (int, string)
		canceled bool
		mutate   func(t *testing.T, in *input)
	}{
		{name: "WithLocalCall", mutate: func(t *testing.T, in *input) {
			in.history = forkCLIPendingHistory(t, []fantasy.ToolCallContent{in.call, other})
		}},
		{name: "WithDynamicCall", mutate: func(t *testing.T, in *input) {
			in.history = forkCLIPendingHistory(t, []fantasy.ToolCallContent{in.call, sibling})
		}},
		// A batch is mixed before its answered calls are dropped.
		{name: "WithAnsweredCall", mutate: func(t *testing.T, in *input) {
			in.history = forkCLIPendingHistory(t, []fantasy.ToolCallContent{other, in.call}, other.ToolCallID)
		}},
		{name: "Answered", mutate: func(t *testing.T, in *input) {
			in.history = forkCLIPendingHistory(t, []fantasy.ToolCallContent{in.call}, in.call.ToolCallID)
		}},
		{name: "NoHistory", mutate: func(_ *testing.T, in *input) { in.history = nil }},
		{name: "LaterStep", mutate: func(t *testing.T, in *input) {
			in.history = append(forkCLIPendingHistory(t, []fantasy.ToolCallContent{in.call}, in.call.ToolCallID),
				forkCLIPendingHistory(t, []fantasy.ToolCallContent{other})...)
		}},
		{name: "OtherID", mutate: func(_ *testing.T, in *input) { in.call.ToolCallID = "call_else" }},
		{name: "EmptyID", mutate: func(t *testing.T, in *input) {
			in.call.ToolCallID, in.plan.Preflight.Call.ToolCallID = "", ""
			in.history = forkCLIPendingHistory(t, []fantasy.ToolCallContent{in.call})
		}},
		{name: "OtherInput", mutate: func(t *testing.T, in *input) {
			in.call.Input = forkCLIShellJSON(t, `coder tool sdk_tool --json '{"name":"z","count":9}'`)
		}},
		// The same ID with another original command, in the history and
		// in the call, must not take the plan of the first command.
		{name: "SameIDOtherOriginal", mutate: func(t *testing.T, in *input) {
			in.call.Input = forkCLIShellJSON(t, `coder tool sdk_tool --json '{"name":"z","count":9}'`)
			in.history = forkCLIPendingHistory(t, []fantasy.ToolCallContent{in.call})
		}},
		// Nor may a call whose original input is the rewritten input of
		// the plan.
		{name: "SameIDRewrittenAsOriginal", respond: func(forkCLIHookEvent) (int, string) {
			return http.StatusOK, rewrite
		}, mutate: func(t *testing.T, in *input) {
			require.NotEqual(t, in.call.Input, in.plan.Preflight.Call.Input)
			in.call.Input = in.plan.Preflight.Call.Input
			in.history = forkCLIPendingHistory(t, []fantasy.ToolCallContent{in.call})
		}},
		// The plan's original call keeps its ID when the rest moves to
		// another one.
		{name: "SameInputOtherID", mutate: func(t *testing.T, in *input) {
			in.call.ToolCallID, in.plan.Preflight.Call.ToolCallID = "call_else", "call_else"
			in.history = forkCLIPendingHistory(t, []fantasy.ToolCallContent{in.call})
		}},
		// Another snapshot of the same tools did not make the plan.
		{name: "OtherSnapshot", mutate: func(t *testing.T, in *input) {
			snap, err := in.dispatcher.snapshot()
			require.NoError(t, err)
			require.Equal(t, in.snap.digest, snap.digest)
			in.snap = snap
		}},
		{name: "PlanNotFromPreflight", mutate: func(_ *testing.T, in *input) {
			in.plan = forkCLIShellPlan{Preflight: in.plan.Preflight, Decision: in.plan.Decision}
		}},
		{name: "PlanForOtherCall", mutate: func(_ *testing.T, in *input) { in.plan.Preflight.Call.ToolCallID = "call_else" }},
		{name: "NotBash", mutate: func(t *testing.T, in *input) {
			in.call.ToolName = "execute"
			in.plan.Preflight.Call.ToolName = "execute"
			in.history = forkCLIPendingHistory(t, []fantasy.ToolCallContent{in.call})
		}},
		{name: "ServerRoute", command: "coder tool create_workspace"},
		{name: "Bootstrap", command: "coder tool list_templates"},
		{name: "Discovery", command: "coder tool list"},
		{name: "Script", command: "ls", shell: forkCLIShellReady},
		{name: "ToolHelp", command: "coder tool sdk_tool --help"},
		{name: "Background", command: command + " &"},
		{name: "Denied", respond: func(forkCLIHookEvent) (int, string) {
			return http.StatusOK, `{"permission":{"decision":"deny","reason":"no"}}`
		}},
		{name: "HookFailed", respond: func(forkCLIHookEvent) (int, string) { return http.StatusInternalServerError, "" }},
		{name: "RewriteToServer", respond: func(forkCLIHookEvent) (int, string) {
			return http.StatusOK, forkCLIAllowOverride(`{"command":"coder tool create_workspace"}`)
		}},
		{name: "Canceled", canceled: true},
		{name: "ForgedEntry", mutate: func(t *testing.T, in *input) {
			i, refusal := in.snap.bind("builtin:read_file")
			require.Nil(t, refusal)
			in.plan.Decision.Entry = in.snap.catalog.Entries[i]
		}},
		{name: "ForgedServerControl", mutate: func(t *testing.T, in *input) {
			i, refusal := in.snap.bind("builtin:create_workspace")
			require.Nil(t, refusal)
			in.plan.Decision.Entry = in.snap.catalog.Entries[i]
		}},
		{name: "ForgedName", mutate: func(_ *testing.T, in *input) { in.plan.Decision.Entry.Name = "client_tool" }},
		{name: "UnknownEntry", mutate: func(_ *testing.T, in *input) { in.plan.Decision.Entry.ID = "dynamic:gone" }},
		{name: "ServerRouteLabel", mutate: func(_ *testing.T, in *input) { in.plan.Decision.Route = forkCLIControlServer }},
		{name: "DiscoveryKind", mutate: func(_ *testing.T, in *input) { in.plan.Decision.Kind = forkCLIForegroundDiscovery }},
		{name: "BootstrapKind", mutate: func(_ *testing.T, in *input) { in.plan.Decision.Kind = forkCLIForegroundBootstrap }},
		{name: "Refusal", mutate: func(_ *testing.T, in *input) {
			in.plan.Decision.Refusal = forkCLIRejectForeground(nil).Refusal
		}},
		{name: "PreflightResult", mutate: func(_ *testing.T, in *input) {
			in.plan.Preflight.Result = forkCLIShellRefusal(in.call, "no")
		}},
		{name: "NullInput", mutate: func(_ *testing.T, in *input) { in.plan.Decision.Input = json.RawMessage(`null`) }},
		{name: "ArrayInput", mutate: func(_ *testing.T, in *input) { in.plan.Decision.Input = json.RawMessage(`[1]`) }},
		{name: "EmptyInput", mutate: func(_ *testing.T, in *input) { in.plan.Decision.Input = nil }},
		{name: "InvalidInput", mutate: func(_ *testing.T, in *input) { in.plan.Decision.Input = json.RawMessage(`{"name":`) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitShort))
			defer cancel()
			if tc.canceled {
				cancel()
			}
			f, dispatcher := newForkCLIClientPendingFixture(t, newForkCLISDKTool(), tc.respond)
			cmd := command
			if tc.command != "" {
				cmd = tc.command
			}
			shell := forkCLIShellDetached
			if tc.shell != "" {
				shell = tc.shell
			}
			call := forkCLIBashCall(forkCLIShellJSON(t, cmd))
			in := input{dispatcher: dispatcher, snap: f.snap, call: call, plan: f.snap.preflightShell(ctx, f.hooks, shell, call)}
			in.history = forkCLIPendingHistory(t, []fantasy.ToolCallContent{call})
			if tc.mutate != nil {
				require.Equal(t, forkCLIControlClient, in.plan.Decision.Route, "the case must start from an admitted client action")
				tc.mutate(t, &in)
			}

			pending, err := in.snap.clientPending(in.history, in.call, in.plan)

			require.Error(t, err)
			require.Equal(t, pendingDynamicToolCall{}, pending)
			requireForkCLINoneRan(t, f.tools)
		})
	}
}
