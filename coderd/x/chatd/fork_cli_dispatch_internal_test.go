package chatd

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/agenthooks/dispatch"
	"github.com/coder/coder/v2/coderd/x/chatd/chaterror"
	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatd/mcpclient"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

type forkCLIFakeTool struct {
	name        string
	description string
	params      map[string]any
	required    []string
	inputs      *[]string
	mu          *sync.Mutex
	run         func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error)
}

func newForkCLITestTool(name string) forkCLIFakeTool {
	return forkCLIFakeTool{name: name, inputs: &[]string{}, mu: &sync.Mutex{}}
}

func (t forkCLIFakeTool) Info() fantasy.ToolInfo {
	return fantasy.ToolInfo{Name: t.name, Description: t.description, Parameters: t.params, Required: t.required}
}

func (t forkCLIFakeTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	t.mu.Lock()
	*t.inputs = append(*t.inputs, call.Input)
	t.mu.Unlock()
	if t.run != nil {
		return t.run(ctx, call)
	}
	return fantasy.NewTextResponse("ran " + t.name), nil
}

func (t forkCLIFakeTool) calls() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), *t.inputs...)
}

func (forkCLIFakeTool) ProviderOptions() fantasy.ProviderOptions     { return nil }
func (forkCLIFakeTool) SetProviderOptions(_ fantasy.ProviderOptions) {}

// forkCLITestMCPTool is a synthetic org MCP tool. The server listed it as
// original, or as its model-facing name when original is empty.
type forkCLITestMCPTool struct {
	forkCLIFakeTool
	serverID uuid.UUID
	original string
}

func (t forkCLITestMCPTool) MCPServerConfigID() uuid.UUID { return t.serverID }

func (t forkCLITestMCPTool) ForkOriginalName() string {
	if t.original != "" {
		return t.original
	}
	return t.name
}

// forkCLITestWorkspaceMCPTool is a synthetic workspace MCP tool. It routes
// by its model-facing name.
type forkCLITestWorkspaceMCPTool struct {
	forkCLIFakeTool
	server string
}

func (t forkCLITestWorkspaceMCPTool) ServerName() string { return t.server }

func (t forkCLITestWorkspaceMCPTool) ForkRoutingName() string { return t.name }

// forkCLITestIsBuiltin reports whether a test tool stands for a builtin:
// a tool of no MCP source.
func forkCLITestIsBuiltin(tool fantasy.AgentTool) bool {
	if _, isMCP := tool.(mcpclient.MCPToolIdentifier); isMCP {
		return false
	}
	_, isWorkspaceMCP := tool.(interface{ ForkRoutingName() string })
	return !isWorkspaceMCP
}

type forkCLIHookEvent struct {
	Type      agenthooks.EventType
	ToolUseID string
	ToolName  string
	Input     string
	Response  string
	Error     string
	OwnerID   uuid.UUID
}

type forkCLIHookConsumer struct {
	mu     sync.Mutex
	events []forkCLIHookEvent
}

func (c *forkCLIHookConsumer) recorded() []forkCLIHookEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]forkCLIHookEvent(nil), c.events...)
}

// newForkCLIHookTrigger returns a trigger whose consumer records each event.
// respond returns the pre_tool_use response body; a negative status fails
// the dispatch.
func newForkCLIHookTrigger(t *testing.T, respond func(forkCLIHookEvent) (int, string)) (*chathooks.Trigger, *forkCLIHookConsumer) {
	t.Helper()
	return newForkCLIEventHookTrigger(t, func(event forkCLIHookEvent) (int, string) {
		if respond == nil || event.Type != agenthooks.EventPreToolUse {
			return http.StatusOK, "{}"
		}
		return respond(event)
	})
}

// newForkCLIEventHookTrigger is newForkCLIHookTrigger with respond called for
// every event.
func newForkCLIEventHookTrigger(t *testing.T, respond func(forkCLIHookEvent) (int, string)) (*chathooks.Trigger, *forkCLIHookConsumer) {
	t.Helper()
	return newForkCLITimedHookTrigger(t, testutil.WaitShort, respond)
}

// newForkCLITimedHookTrigger is newForkCLIEventHookTrigger with timeout as
// the hook dispatch timeout.
func newForkCLITimedHookTrigger(t *testing.T, timeout time.Duration, respond func(forkCLIHookEvent) (int, string)) (*chathooks.Trigger, *forkCLIHookConsumer) {
	t.Helper()
	consumer := &forkCLIHookConsumer{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if !assertNoError(t, err) {
			return
		}
		var req agenthooks.Request
		if !assertNoError(t, json.Unmarshal(body, &req)) {
			return
		}
		event := forkCLIHookEvent{Type: req.Type, OwnerID: req.Meta.OwnerID}
		switch req.Type {
		case agenthooks.EventPreToolUse:
			var data agenthooks.PreToolUseData
			_ = json.Unmarshal(req.Data, &data)
			event.ToolUseID, event.ToolName, event.Input = data.ToolUseID, data.ToolName, string(data.ToolInput)
		case agenthooks.EventPostToolUse:
			var data agenthooks.PostToolUseData
			_ = json.Unmarshal(req.Data, &data)
			event.ToolUseID, event.ToolName = data.ToolUseID, data.ToolName
			event.Response, event.Error = string(data.ToolResponse), data.ToolError
		}
		consumer.mu.Lock()
		consumer.events = append(consumer.events, event)
		consumer.mu.Unlock()
		status, response := respond(event)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(response))
	}))
	t.Cleanup(server.Close)
	return chathooks.NewTrigger(dispatch.New(
		slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}),
		server.Client(),
		server.URL,
		false,
		"test-hook-secret-32-bytes-minimum!!",
		timeout,
		"test-deployment",
		"test-version",
		prometheus.NewRegistry(),
	)), consumer
}

func assertNoError(t *testing.T, err error) bool {
	t.Helper()
	if err != nil {
		t.Errorf("hook consumer: %v", err)
		return false
	}
	return true
}

func newForkCLITestDispatcher(t *testing.T, hooks *chathooks.Trigger, tools ...fantasy.AgentTool) *forkCLIDispatcher {
	t.Helper()
	builtin := map[string]bool{}
	for _, tool := range tools {
		if forkCLITestIsBuiltin(tool) {
			builtin[tool.Info().Name] = true
		}
	}
	return &forkCLIDispatcher{
		Env: turnEnvironment{
			Tools:            tools,
			BuiltinToolNames: builtin,
		},
		Scope: forkCLIGrantScope{
			ActorID:        uuid.New(),
			OrganizationID: uuid.New(),
			ChatID:         uuid.New(),
			AgentID:        uuid.New(),
			WorkspaceID:    uuid.New(),
			ProcessID:      "proc-test",
			ParentCallID:   "call_bash_test",
		},
		Hooks:    hooks,
		HookChat: chathooks.Chat{ID: uuid.New(), OwnerID: uuid.New()},
		Classify: func(forkCLIToolIdentity) forkCLIAuthority { return forkCLIAuthorityScript },
		Logger:   slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}),
	}
}

// forkCLITestGrant is the grant the server issues for the bash call of d
// over its current tools and policy.
func forkCLITestGrant(t *testing.T, d *forkCLIDispatcher) forkclitool.Grant {
	t.Helper()
	grant, err := d.mintGrant(d.now().Add(time.Hour))
	require.NoError(t, err)
	return grant
}

func forkCLITestCall(name, input string) forkCLIInvocation {
	return forkCLITestCallID("builtin:"+name, input)
}

func forkCLITestCallID(id, input string) forkCLIInvocation {
	return forkCLIInvocation{
		RequestID: uuid.New(),
		ToolID:    id,
		Input:     json.RawMessage(input),
	}
}

func (t forkCLITestMCPTool) id() string {
	return "mcp:" + t.serverID.String() + "/" + t.ForkOriginalName()
}

func (t forkCLITestWorkspaceMCPTool) id() string {
	return "mcp_workspace:" + t.server + "/" + t.name
}

func requireForkCLIError(t *testing.T, outcome forkCLIOutcome, status forkclitool.CallStatus, code forkclitool.ErrorCode) {
	t.Helper()
	require.Equal(t, status, outcome.Result.Status)
	require.NotNil(t, outcome.Result.Error)
	require.Equal(t, code, outcome.Result.Error.Code)
	require.Empty(t, outcome.Result.Content)
}

func TestForkCLIDispatchAuthorityFailsClosed(t *testing.T) {
	t.Parallel()
	serverID := uuid.New()
	mcpID := "mcp:" + serverID.String() + "/mcp_tool"
	const workspaceMCPID = "mcp_workspace:ws/workspace_mcp_tool"
	scriptAll := func(forkCLIToolIdentity) forkCLIAuthority { return forkCLIAuthorityScript }

	// The test dispatcher's classifier allows every tool, so each refusal
	// below holds against a classifier that would elevate anything.
	tests := []struct {
		name string
		// setup returns the tool ID to call after adjusting the dispatcher.
		setup func(*forkCLIDispatcher) string
		code  forkclitool.ErrorCode
	}{
		{name: "AbsentInMode", code: forkclitool.ErrorUnknownTool, setup: func(*forkCLIDispatcher) string {
			return "builtin:write_file"
		}},
		{name: "Inactive", code: forkclitool.ErrorUnknownTool, setup: func(d *forkCLIDispatcher) string {
			d.Env.ActiveTools = []string{"read_file"}
			return "builtin:todo_read"
		}},
		{name: "Dynamic", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) string {
			d.Env.DynamicToolNames = map[string]bool{"client_tool": true}
			return "dynamic:client_tool"
		}},
		{name: "Execute", code: forkclitool.ErrorUnavailable, setup: func(*forkCLIDispatcher) string {
			return "builtin:" + chattool.ExecuteToolName
		}},
		{name: "Bash", code: forkclitool.ErrorUnavailable, setup: func(*forkCLIDispatcher) string {
			return "builtin:bash"
		}},
		{name: "FindTools", code: forkclitool.ErrorUnavailable, setup: func(*forkCLIDispatcher) string {
			return "builtin:" + chattool.FindToolsName
		}},
		{name: "UnknownBuiltinName", code: forkclitool.ErrorUnavailable, setup: func(*forkCLIDispatcher) string {
			return "builtin:made_up_tool"
		}},
		{name: "BuiltinNotOffered", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) string {
			delete(d.Env.BuiltinToolNames, "todo_read")
			return "builtin:todo_read"
		}},
		{name: "ProviderRunner", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) string {
			d.Env.ProviderTools = []chatloop.ProviderTool{forkCLIComputer()}
			return "provider:computer"
		}},
		{name: "ComputerFunctionTool", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) string {
			d.Env.Tools = append(d.Env.Tools, newForkCLITestTool("computer"))
			d.Env.BuiltinToolNames["computer"] = true
			return "builtin:computer"
		}},
		{name: "StopAfter", code: forkclitool.ErrorStandalone, setup: func(d *forkCLIDispatcher) string {
			d.Env.StopAfterTools = map[string]struct{}{"todo_read": {}}
			return "builtin:todo_read"
		}},
		{name: "Exclusive", code: forkclitool.ErrorStandalone, setup: func(d *forkCLIDispatcher) string {
			d.Env.ExclusiveToolNames = map[string]bool{"todo_read": true}
			return "builtin:todo_read"
		}},
		{name: "Subagent", code: forkclitool.ErrorStandalone, setup: func(*forkCLIDispatcher) string {
			return "builtin:" + spawnAgentToolName
		}},
		{name: "StandaloneDisposition", code: forkclitool.ErrorStandalone, setup: func(*forkCLIDispatcher) string {
			return "builtin:" + askUserQuestionToolName
		}},
		{name: "NilClassifier", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) string {
			d.Classify = nil
			return "builtin:todo_read"
		}},
		{name: "UnknownBuiltin", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) string {
			d.Classify = func(forkCLIToolIdentity) forkCLIAuthority { return forkCLIAuthorityUnknown }
			return "builtin:todo_read"
		}},
		{name: "StandaloneBuiltin", code: forkclitool.ErrorStandalone, setup: func(d *forkCLIDispatcher) string {
			d.Classify = func(forkCLIToolIdentity) forkCLIAuthority { return forkCLIAuthorityStandalone }
			return "builtin:todo_read"
		}},
		{name: "StandaloneMCP", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) string {
			d.Classify = func(forkCLIToolIdentity) forkCLIAuthority { return forkCLIAuthorityStandalone }
			return mcpID
		}},
		{name: "UnclassifiedMCP", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) string {
			d.Classify = forkCLIBuiltinOnly
			return mcpID
		}},
		{name: "NilClassifierMCP", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) string {
			d.Classify = nil
			return mcpID
		}},
		{name: "UnclassifiedWorkspaceMCP", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) string {
			d.Classify = forkCLIBuiltinOnly
			return workspaceMCPID
		}},
		{name: "NilClassifierWorkspaceMCP", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) string {
			d.Classify = nil
			return workspaceMCPID
		}},
		// An ID binds only to the tool of its own source and scope, never
		// to another tool that shares a display name.
		{name: "BuiltinIDForMCPTool", code: forkclitool.ErrorUnknownTool, setup: func(*forkCLIDispatcher) string {
			return "builtin:mcp_tool"
		}},
		{name: "MCPIDForBuiltin", code: forkclitool.ErrorUnknownTool, setup: func(*forkCLIDispatcher) string {
			return "mcp:" + serverID.String() + "/todo_read"
		}},
		{name: "OtherServer", code: forkclitool.ErrorUnknownTool, setup: func(*forkCLIDispatcher) string {
			return "mcp:" + uuid.NewString() + "/mcp_tool"
		}},
		{name: "OtherSourceSameServer", code: forkclitool.ErrorUnknownTool, setup: func(*forkCLIDispatcher) string {
			return "mcp_inline:" + serverID.String() + "/mcp_tool"
		}},
		{name: "OtherWorkspaceServer", code: forkclitool.ErrorUnknownTool, setup: func(*forkCLIDispatcher) string {
			return "mcp_workspace:other/workspace_mcp_tool"
		}},
		{name: "DisplayNameOnly", code: forkclitool.ErrorInvalidInput, setup: func(*forkCLIDispatcher) string {
			return "todo_read"
		}},
		{name: "MalformedID", code: forkclitool.ErrorInvalidInput, setup: func(*forkCLIDispatcher) string {
			return "builtin:todo/read"
		}},
		{name: "EmptyID", code: forkclitool.ErrorInvalidInput, setup: func(*forkCLIDispatcher) string {
			return ""
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			hooks, consumer := newForkCLIHookTrigger(t, nil)
			names := []string{
				"todo_read", "read_file", "client_tool", chattool.ExecuteToolName, "bash",
				chattool.FindToolsName, spawnAgentToolName, askUserQuestionToolName,
				"attach_file", "made_up_tool",
			}
			var tools []fantasy.AgentTool
			var all []forkCLIFakeTool
			for _, name := range names {
				tool := newForkCLITestTool(name)
				tools = append(tools, tool)
				all = append(all, tool)
			}
			mcp := forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool("mcp_tool"), serverID: serverID}
			workspaceMCP := forkCLITestWorkspaceMCPTool{forkCLIFakeTool: newForkCLITestTool("workspace_mcp_tool"), server: "ws"}
			tools = append(tools, mcp, workspaceMCP)
			all = append(all, mcp.forkCLIFakeTool, workspaceMCP.forkCLIFakeTool)
			d := newForkCLITestDispatcher(t, hooks, tools...)
			d.Classify = scriptAll
			delete(d.Env.BuiltinToolNames, "client_tool")
			id := tt.setup(d)

			outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), forkCLITestGrant(t, d), forkCLITestCallID(id, `{}`))

			requireForkCLIError(t, outcome, forkclitool.CallError, tt.code)
			require.NoError(t, outcome.Err)
			require.Nil(t, outcome.Billed)
			require.Empty(t, consumer.recorded(), "a refused call must not reach hooks")
			for _, tool := range all {
				require.Empty(t, tool.calls(), "%s ran", tool.name)
			}
		})
	}
}

// TestForkCLIDispatchRequiresUniqueBinding covers tools the catalog would
// deduplicate: the catalog keeps the last tool of a name, so a call must be
// refused before that choice could bind it to a handler it did not name.
func TestForkCLIDispatchRequiresUniqueBinding(t *testing.T) {
	t.Parallel()

	t.Run("DuplicateName", func(t *testing.T) {
		t.Parallel()
		first, second := newForkCLITestTool("todo_read"), newForkCLITestTool("todo_read")
		other := newForkCLITestTool("process_list")
		hooks, consumer := newForkCLIHookTrigger(t, nil)
		d := newForkCLITestDispatcher(t, hooks, first, second, other)
		ctx := testutil.Context(t, testutil.WaitShort)

		duplicate := d.Dispatch(ctx, forkCLITestGrant(t, d), forkCLITestCall("todo_read", `{}`))
		requireForkCLIError(t, duplicate, forkclitool.CallError, forkclitool.ErrorUnavailable)

		noID := forkCLITestCall("process_list", `{}`)
		noID.RequestID = uuid.Nil
		requireForkCLIError(t, d.Dispatch(ctx, forkCLITestGrant(t, d), noID), forkclitool.CallError, forkclitool.ErrorInvalidInput)

		require.Empty(t, consumer.recorded())
		for _, tool := range []forkCLIFakeTool{first, second, other} {
			require.Empty(t, tool.calls())
		}
	})

	// Two MCP servers list tools whose model-facing names collide. The
	// catalog keeps only the later one; the earlier one's ID must not reach
	// the later handler, and neither ID is callable.
	t.Run("DisplayNameCollision", func(t *testing.T) {
		t.Parallel()
		dropped := forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool("search"), serverID: uuid.New(), original: "find"}
		kept := forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool("search"), serverID: uuid.New(), original: "lookup"}
		d := newForkCLITestDispatcher(t, nil, dropped, kept)
		ctx := testutil.Context(t, testutil.WaitShort)

		for _, id := range []string{dropped.id(), kept.id()} {
			requireForkCLIError(t, d.Dispatch(ctx, forkCLITestGrant(t, d), forkCLITestCallID(id, `{}`)), forkclitool.CallError, forkclitool.ErrorUnavailable)
		}
		require.Empty(t, dropped.calls())
		require.Empty(t, kept.calls())
	})

	// Two tools carry one ID under different names, as two registrations
	// of one MCP tool would.
	t.Run("DuplicateID", func(t *testing.T) {
		t.Parallel()
		serverID := uuid.New()
		first := forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool("srv__search"), serverID: serverID, original: "search"}
		second := forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool("srv__search_2"), serverID: serverID, original: "search"}
		d := newForkCLITestDispatcher(t, nil, first, second)

		outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), forkCLITestGrant(t, d), forkCLITestCallID(first.id(), `{}`))

		requireForkCLIError(t, outcome, forkclitool.CallError, forkclitool.ErrorUnavailable)
		require.Empty(t, first.calls())
		require.Empty(t, second.calls())
	})

	// A provider runner replaces a function tool of its name in dispatch,
	// so the function tool's ID must not run the provider runner.
	t.Run("ProviderReplacesFunctionTool", func(t *testing.T) {
		t.Parallel()
		function := newForkCLITestTool("computer")
		runner := newForkCLITestTool("computer")
		d := newForkCLITestDispatcher(t, nil, function)
		d.Env.ProviderTools = []chatloop.ProviderTool{{
			Definition: fantasy.ProviderDefinedTool{ID: "anthropic.computer", Name: "computer"},
			Runner:     runner,
		}}

		outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), forkCLITestGrant(t, d), forkCLITestCall("computer", `{}`))

		requireForkCLIError(t, outcome, forkclitool.CallError, forkclitool.ErrorUnavailable)
		require.Empty(t, function.calls())
		require.Empty(t, runner.calls())
	})
}

func forkCLIBuiltinOnly(identity forkCLIToolIdentity) forkCLIAuthority {
	if identity.Builtin {
		return forkCLIAuthorityScript
	}
	return forkCLIAuthorityUnknown
}

func TestForkCLIDispatchTrustedMCPClassification(t *testing.T) {
	t.Parallel()
	approvedServer := uuid.New()
	schema := map[string]any{"query": map[string]any{"type": "string"}}
	approved := forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool("search"), serverID: approvedServer}
	approved.params = schema
	otherServer := forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool("other_search"), serverID: uuid.New()}
	otherServer.params = schema
	workspace := forkCLITestWorkspaceMCPTool{forkCLIFakeTool: newForkCLITestTool("ws_search"), server: "ws"}
	workspace.params = schema

	var mu sync.Mutex
	seen := map[string]forkCLIToolIdentity{}
	hooks, _ := newForkCLIHookTrigger(t, nil)
	d := newForkCLITestDispatcher(t, hooks, approved, otherServer, workspace)
	// The synthetic trusted classification approves one server's tool by its
	// original server identity, ID and schema, and nothing else.
	d.Classify = func(identity forkCLIToolIdentity) forkCLIAuthority {
		mu.Lock()
		seen[identity.ID] = identity
		mu.Unlock()
		if identity.ServerConfigID == approvedServer && identity.ID == approved.id() &&
			identity.Source == forkCLISourceMCP && identity.Name == "search" {
			if _, ok := identity.Info.Parameters["query"]; ok {
				return forkCLIAuthorityScript
			}
		}
		return forkCLIAuthorityUnknown
	}
	ctx := testutil.Context(t, testutil.WaitShort)
	grant := forkCLITestGrant(t, d)

	// Script input reaches the MCP tool byte for byte, with no rewrite.
	input := `{"query":"a\u00e9","extra":[2,1]}`
	outcome := d.Dispatch(ctx, grant, forkCLITestCallID(approved.id(), input))
	require.NoError(t, outcome.Err)
	require.Equal(t, forkclitool.CallCompleted, outcome.Result.Status)
	require.Equal(t, approved.id(), outcome.Result.ToolID)
	require.Equal(t, []forkclitool.Content{{Type: "text", Text: "ran search"}}, outcome.Result.Content)
	require.Equal(t, []string{input}, approved.calls())

	requireForkCLIError(t, d.Dispatch(ctx, grant, forkCLITestCallID(otherServer.id(), `{}`)), forkclitool.CallError, forkclitool.ErrorUnavailable)
	requireForkCLIError(t, d.Dispatch(ctx, grant, forkCLITestCallID(workspace.id(), `{}`)), forkclitool.CallError, forkclitool.ErrorUnavailable)
	require.Empty(t, otherServer.calls())
	require.Empty(t, workspace.calls())

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, seen, 3)
	got := seen[approved.id()]
	require.False(t, got.Builtin)
	require.Equal(t, schema, got.Info.Parameters)
	require.JSONEq(t, `{"type":"object","properties":{"query":{"type":"string"}},"required":null}`, string(got.Schema))
	require.Equal(t, forkCLIWorkspaceCLI, got.Disposition)
	ws := seen[workspace.id()]
	require.Equal(t, uuid.Nil, ws.ServerConfigID)
	require.Equal(t, forkCLISourceWorkspaceMCP, ws.Source)
	require.Equal(t, "ws", ws.Server)
}

func TestForkCLIDispatchPolicyChangeBetweenCalls(t *testing.T) {
	t.Parallel()
	tool := newForkCLITestTool("todo_read")
	d := newForkCLITestDispatcher(t, nil, tool)
	var allowed atomic.Bool
	allowed.Store(true)
	d.Classify = func(forkCLIToolIdentity) forkCLIAuthority {
		if allowed.Load() {
			return forkCLIAuthorityScript
		}
		return forkCLIAuthorityUnknown
	}
	ctx := testutil.Context(t, testutil.WaitShort)
	held := forkCLITestGrant(t, d)

	require.Equal(t, forkclitool.CallCompleted, d.Dispatch(ctx, held, forkCLITestCall("todo_read", `{}`)).Result.Status)
	allowed.Store(false)
	// The grant issued before the change no longer holds, and a grant
	// issued after it carries the refusal.
	requireForkCLIError(t, d.Dispatch(ctx, held, forkCLITestCall("todo_read", `{}`)), forkclitool.CallError, forkclitool.ErrorGrantExpired)
	requireForkCLIError(t, d.Dispatch(ctx, forkCLITestGrant(t, d), forkCLITestCall("todo_read", `{}`)), forkclitool.CallError, forkclitool.ErrorUnavailable)

	// A mode change that drops the tool also refuses it, whatever the
	// classifier says.
	allowed.Store(true)
	tools := d.Env.Tools
	d.Env.Tools = nil
	requireForkCLIError(t, d.Dispatch(ctx, held, forkCLITestCall("todo_read", `{}`)), forkclitool.CallError, forkclitool.ErrorGrantExpired)
	requireForkCLIError(t, d.Dispatch(ctx, forkCLITestGrant(t, d), forkCLITestCall("todo_read", `{}`)), forkclitool.CallError, forkclitool.ErrorUnknownTool)
	require.Len(t, tool.calls(), 1)

	// The same tools and policy yield the same digest, so the held grant
	// covers them again.
	d.Env.Tools = tools
	require.Equal(t, forkclitool.CallCompleted, d.Dispatch(ctx, held, forkCLITestCall("todo_read", `{}`)).Result.Status)
	require.Len(t, tool.calls(), 2)
}

func TestForkCLIDispatchInputParity(t *testing.T) {
	t.Parallel()
	tool := newForkCLITestTool("read_file")
	tool.params = map[string]any{"path": map[string]any{"type": "string"}}
	tool.required = []string{"path"}

	// A call that is not JSON reads as on the model path. Every other one
	// names the field.
	for input, fault := range map[string]string{
		`{"path":`:                "",
		`{"path":"a","path":"b"}`: "a field is repeated",
		`{}`:                      "path is required",
		`{"path":7}`:              "path must be a string",
	} {
		t.Run(input, func(t *testing.T) {
			t.Parallel()
			hooks, consumer := newForkCLIHookTrigger(t, nil)
			d := newForkCLITestDispatcher(t, hooks, tool)
			call := forkCLITestCall("read_file", input)
			_, _, modelRejected := partitionInvalidToolCalls(d.Env, []fantasy.ToolCallContent{{
				ToolCallID: call.RequestID.String(), ToolName: "read_file", Input: input,
			}})
			require.Len(t, modelRejected, 1)

			outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), forkCLITestGrant(t, d), call)

			requireForkCLIError(t, outcome, forkclitool.CallError, forkclitool.ErrorInvalidInput)
			want := forkCLIResultText(modelRejected[0].Result)
			if fault != "" {
				want = "read_file input does not match its schema: " + fault + "; run coder tool read_file --help"
			}
			require.Equal(t, want, outcome.Result.Error.Message)
			require.Empty(t, consumer.recorded())
		})
	}
	require.Empty(t, tool.calls())
}

func TestForkCLIDispatchHooksOnce(t *testing.T) {
	t.Parallel()
	hooks, consumer := newForkCLIHookTrigger(t, nil)
	tool := newForkCLITestTool("todo_read")
	d := newForkCLITestDispatcher(t, hooks, tool)
	call := forkCLITestCall("todo_read", `{"a":1}`)

	outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), forkCLITestGrant(t, d), call)

	require.NoError(t, outcome.Err)
	require.Equal(t, forkclitool.CallResult{
		Version:   forkclitool.Version,
		RequestID: call.RequestID,
		ToolID:    "builtin:todo_read",
		Status:    forkclitool.CallCompleted,
		Content:   []forkclitool.Content{{Type: "text", Text: "ran todo_read"}},
	}, outcome.Result)
	require.NotNil(t, outcome.Billed)
	require.False(t, outcome.Billed.End.Before(outcome.Billed.Start))
	require.Len(t, outcome.HookResults, 2)
	events := consumer.recorded()
	require.Len(t, events, 2)
	require.Equal(t, agenthooks.EventPreToolUse, events[0].Type)
	require.Equal(t, `{"a":1}`, events[0].Input)
	require.Equal(t, agenthooks.EventPostToolUse, events[1].Type)
	require.Contains(t, events[1].Response, "ran todo_read")
	for _, event := range events {
		require.Equal(t, call.RequestID.String(), event.ToolUseID)
		require.Equal(t, "todo_read", event.ToolName)
		require.Equal(t, d.HookChat.OwnerID, event.OwnerID)
	}
	require.Len(t, tool.calls(), 1)
}

func TestForkCLIDispatchHookDeny(t *testing.T) {
	t.Parallel()
	hooks, consumer := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
		return http.StatusOK, `{"permission":{"decision":"deny","reason":"no writes"},"model_context":"model-only note"}`
	})
	tool := newForkCLITestTool("todo_read")
	d := newForkCLITestDispatcher(t, hooks, tool)

	outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), forkCLITestGrant(t, d), forkCLITestCall("todo_read", `{}`))

	require.NoError(t, outcome.Err)
	requireForkCLIError(t, outcome, forkclitool.CallDenied, forkclitool.ErrorDenied)
	require.Contains(t, outcome.Result.Error.Message, "blocked by an external policy")
	require.Contains(t, outcome.Result.Error.Message, "no writes")
	require.NotContains(t, outcome.Result.Error.Message, "model-only note")
	require.Len(t, outcome.HookResults, 1)
	require.Equal(t, "model-only note", outcome.HookResults[0].ModelContext)
	require.Nil(t, outcome.Billed)
	require.Len(t, consumer.recorded(), 1)
	require.Empty(t, tool.calls())
}

func TestForkCLIDispatchHookOverride(t *testing.T) {
	t.Parallel()

	t.Run("Valid", func(t *testing.T) {
		t.Parallel()
		hooks, consumer := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
			return http.StatusOK, `{"permission":{"decision":"allow","input_override":{"path":"/tmp/public"}}}`
		})
		tool := newForkCLITestTool("read_file")
		tool.params = map[string]any{"path": map[string]any{"type": "string"}}
		d := newForkCLITestDispatcher(t, hooks, tool)

		outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), forkCLITestGrant(t, d), forkCLITestCall("read_file", `{"path":"/etc/secret"}`))

		require.NoError(t, outcome.Err)
		require.Equal(t, forkclitool.CallCompleted, outcome.Result.Status)
		require.Equal(t, []string{`{"path":"/tmp/public"}`}, tool.calls())
		require.Len(t, consumer.recorded(), 2)
	})

	t.Run("Invalid", func(t *testing.T) {
		t.Parallel()
		hooks, consumer := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
			return http.StatusOK, `{"permission":{"decision":"allow","input_override":{"path":7}}}`
		})
		tool := newForkCLITestTool("read_file")
		tool.params = map[string]any{"path": map[string]any{"type": "string"}}
		d := newForkCLITestDispatcher(t, hooks, tool)

		outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), forkCLITestGrant(t, d), forkCLITestCall("read_file", `{"path":"/a"}`))

		require.Error(t, outcome.Err)
		requireForkCLIError(t, outcome, forkclitool.CallError, forkclitool.ErrorTurnFailed)
		require.Empty(t, tool.calls())
		require.Len(t, consumer.recorded(), 1)
	})
}

func TestForkCLIDispatchHookDispatchFailure(t *testing.T) {
	t.Parallel()
	hooks, _ := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
		return http.StatusInternalServerError, ""
	})
	tool := newForkCLITestTool("todo_read")
	d := newForkCLITestDispatcher(t, hooks, tool)

	outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), forkCLITestGrant(t, d), forkCLITestCall("todo_read", `{}`))

	requireForkCLIError(t, outcome, forkclitool.CallError, forkclitool.ErrorTurnFailed)
	require.Equal(t, forkCLITurnFailedMessage, outcome.Result.Error.Message, "the result keeps none of the raw error")
	require.False(t, outcome.Result.Error.Retryable)
	require.Equal(t, forkclitool.ExitToolError, outcome.Result.Error.ExitCode)
	require.Error(t, outcome.Err)
	require.Equal(t, codersdk.ChatErrorKindHookDispatchFailed, chaterror.Classify(outcome.Err).Kind)
	require.Empty(t, tool.calls())
}

func TestForkCLIDispatchResultRedaction(t *testing.T) {
	t.Parallel()
	const secret = "hunter2-very-secret-value"
	answers := []forkdb.ChatSecretAnswer{{ToolCallID: "ask", Value: secret}}
	wrap := func(run func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error)) (forkCLIFakeTool, fantasy.AgentTool) {
		inner := newForkCLITestTool("todo_read")
		inner.run = run
		return inner, secretAnswerTool{AgentTool: inner, answers: answers}
	}

	tests := []struct {
		name   string
		run    func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error)
		status forkclitool.CallStatus
	}{
		{name: "Text", status: forkclitool.CallCompleted, run: func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			resp := fantasy.NewTextResponse("token " + secret)
			resp.Metadata = `{"ui_only":"` + secret + `"}`
			return resp, nil
		}},
		{name: "ErrorResult", status: forkclitool.CallError, run: func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewTextErrorResponse("failed with " + secret), nil
		}},
		{name: "RunError", status: forkclitool.CallError, run: func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.ToolResponse{}, xerrors.New("boom " + secret)
		}},
		{name: "Media", status: forkclitool.CallCompleted, run: func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewImageResponse([]byte("png bytes"), "image/png"), nil
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			hooks, consumer := newForkCLIHookTrigger(t, nil)
			inner, tool := wrap(tt.run)
			d := newForkCLITestDispatcher(t, hooks, tool)

			outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), forkCLITestGrant(t, d), forkCLITestCall("todo_read", `{}`))

			require.NoError(t, outcome.Err)
			require.Equal(t, tt.status, outcome.Result.Status)
			encoded, err := json.Marshal(outcome.Result)
			require.NoError(t, err)
			require.NotContains(t, string(encoded), secret)
			require.NotContains(t, string(encoded), "ui_only")
			require.NotContains(t, string(encoded), "png bytes")
			for _, event := range consumer.recorded() {
				require.NotContains(t, event.Response+event.Error, secret)
			}
			require.Len(t, inner.calls(), 1)
		})
	}
}

func TestForkCLIDispatchCancel(t *testing.T) {
	t.Parallel()

	t.Run("BeforeStart", func(t *testing.T) {
		t.Parallel()
		tool := newForkCLITestTool("todo_read")
		d := newForkCLITestDispatcher(t, nil, tool)
		ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitShort))
		cancel()

		outcome := d.Dispatch(ctx, forkCLITestGrant(t, d), forkCLITestCall("todo_read", `{}`))

		requireForkCLIError(t, outcome, forkclitool.CallCanceled, forkclitool.ErrorCanceled)
		require.Empty(t, tool.calls())
		require.Nil(t, outcome.Billed)
	})

	t.Run("BeforeStartWithHooks", func(t *testing.T) {
		t.Parallel()
		hooks, consumer := newForkCLIHookTrigger(t, nil)
		tool := newForkCLITestTool("todo_read")
		d := newForkCLITestDispatcher(t, hooks, tool)
		ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitShort))
		cancel()

		outcome := d.Dispatch(ctx, forkCLITestGrant(t, d), forkCLITestCall("todo_read", `{}`))

		requireForkCLIError(t, outcome, forkclitool.CallCanceled, forkclitool.ErrorCanceled)
		require.NoError(t, outcome.Err)
		require.Empty(t, consumer.recorded())
		require.Empty(t, tool.calls())
	})

	t.Run("DuringPreToolUseHook", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitShort))
		release := make(chan struct{})
		hooks, consumer := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
			cancel()
			<-release
			return http.StatusOK, "{}"
		})
		t.Cleanup(func() { close(release) })
		tool := newForkCLITestTool("todo_read")
		d := newForkCLITestDispatcher(t, hooks, tool)

		outcome := d.Dispatch(ctx, forkCLITestGrant(t, d), forkCLITestCall("todo_read", `{}`))

		requireForkCLIError(t, outcome, forkclitool.CallCanceled, forkclitool.ErrorCanceled)
		require.NoError(t, outcome.Err)
		require.Len(t, consumer.recorded(), 1)
		require.Empty(t, tool.calls())
		require.Nil(t, outcome.Billed)
	})

	t.Run("AfterStart", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitShort))
		tool := newForkCLITestTool("todo_read")
		tool.run = func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			cancel()
			return fantasy.NewTextResponse("done"), nil
		}
		d := newForkCLITestDispatcher(t, nil, tool)

		outcome := d.Dispatch(ctx, forkCLITestGrant(t, d), forkCLITestCall("todo_read", `{}`))

		requireForkCLIError(t, outcome, forkclitool.CallUncertain, forkclitool.ErrorUncertain)
		require.False(t, outcome.Result.Error.Retryable)
		require.Len(t, tool.calls(), 1)
	})
}
