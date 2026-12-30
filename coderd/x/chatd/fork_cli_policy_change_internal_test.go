package chatd

import (
	"encoding/json"
	"slices"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

// These tests change the policy of a turn after its grant was issued and
// then call the tool the change took away. They use the production
// classifier. A held grant always ends as grant_expired, and a new grant
// gets the refusal that names the reason.

// forkCLIPolicyTurn is a turn with an active and a deferred org MCP tool, a
// workspace MCP tool and a builtin.
type forkCLIPolicyTurn struct {
	d         *forkCLIDispatcher
	consumer  *forkCLIHookConsumer
	active    forkCLITestMCPTool
	deferred  forkCLITestMCPTool
	workspace forkCLITestWorkspaceMCPTool
	builtin   forkCLIFakeTool
}

func newForkCLIPolicyTurn(t *testing.T) *forkCLIPolicyTurn {
	t.Helper()
	serverID := uuid.New()
	p := &forkCLIPolicyTurn{
		active:    forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool("org__search"), serverID: serverID, original: "search"},
		deferred:  forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool("org__deploy"), serverID: serverID, original: "deploy"},
		workspace: forkCLITestWorkspaceMCPTool{forkCLIFakeTool: newForkCLITestTool("ws__lint"), server: "ws"},
		builtin:   newForkCLITestTool("todo_read"),
	}
	p.active.params = map[string]any{"query": map[string]any{"type": "string"}}
	hooks, consumer := newForkCLIHookTrigger(t, nil)
	p.consumer = consumer
	p.d = newForkCLITestDispatcher(t, hooks, p.active, p.deferred, p.workspace, p.builtin)
	p.d.Classify = forkCLIClassifyTool
	p.d.Env.ActiveTools = []string{p.active.name, p.workspace.name, p.builtin.name}
	p.d.Env.AllowInactiveTools = map[string]bool{p.deferred.name: true}
	return p
}

// without returns the tools of the turn except name.
func (p *forkCLIPolicyTurn) without(name string) []fantasy.AgentTool {
	return slices.DeleteFunc(slices.Clone(p.d.Env.Tools), func(tool fantasy.AgentTool) bool {
		return tool.Info().Name == name
	})
}

// calls is how many times each handler of the turn ran.
func (p *forkCLIPolicyTurn) calls() map[string]int {
	return map[string]int{
		p.active.name:    len(p.active.calls()),
		p.deferred.name:  len(p.deferred.calls()),
		p.workspace.name: len(p.workspace.calls()),
		p.builtin.name:   len(p.builtin.calls()),
	}
}

func TestForkCLIPolicyChange(t *testing.T) {
	t.Parallel()

	active := func(p *forkCLIPolicyTurn) string { return p.active.id() }
	deferred := func(p *forkCLIPolicyTurn) string { return p.deferred.id() }
	workspace := func(p *forkCLIPolicyTurn) string { return p.workspace.id() }
	tests := []struct {
		name string
		// id is the tool the change takes away.
		id     func(*forkCLIPolicyTurn) string
		change func(*forkCLIPolicyTurn)
		// code is what a grant issued after the change gets.
		code forkclitool.ErrorCode
	}{
		{name: "Removed", id: active, code: forkclitool.ErrorUnknownTool, change: func(p *forkCLIPolicyTurn) {
			p.d.Env.Tools = p.without(p.active.name)
		}},
		{name: "WorkspaceRemoved", id: workspace, code: forkclitool.ErrorUnknownTool, change: func(p *forkCLIPolicyTurn) {
			p.d.Env.Tools = p.without(p.workspace.name)
		}},
		{name: "ActiveToolsNarrowed", id: active, code: forkclitool.ErrorUnknownTool, change: func(p *forkCLIPolicyTurn) {
			p.d.Env.ActiveTools = []string{p.workspace.name, p.builtin.name}
		}},
		{name: "AllowInactiveToolsNarrowed", id: deferred, code: forkclitool.ErrorUnknownTool, change: func(p *forkCLIPolicyTurn) {
			p.d.Env.AllowInactiveTools = nil
		}},
		// The dispatcher reads the turn's maps on every call, so a change in
		// place counts too.
		{name: "AllowInactiveToolsNarrowedInPlace", id: deferred, code: forkclitool.ErrorUnknownTool, change: func(p *forkCLIPolicyTurn) {
			delete(p.d.Env.AllowInactiveTools, p.deferred.name)
		}},
		// A name the client owns is never run by the server, whatever tool
		// of the turn carries it.
		{name: "DynamicToolNames", id: active, code: forkclitool.ErrorUnavailable, change: func(p *forkCLIPolicyTurn) {
			p.d.Env.DynamicToolNames = map[string]bool{p.active.name: true}
		}},
		{name: "DynamicToolNamesWorkspace", id: workspace, code: forkclitool.ErrorUnavailable, change: func(p *forkCLIPolicyTurn) {
			p.d.Env.DynamicToolNames = map[string]bool{p.workspace.name: true}
		}},
		{name: "EnvReplaced", id: active, code: forkclitool.ErrorUnknownTool, change: func(p *forkCLIPolicyTurn) {
			p.d.Env = turnEnvironment{
				Tools:            []fantasy.AgentTool{p.builtin},
				BuiltinToolNames: map[string]bool{p.builtin.name: true},
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitShort)
			p := newForkCLIPolicyTurn(t)
			id := tt.id(p)
			held := forkCLITestGrant(t, p.d)
			before := p.d.Dispatch(ctx, held, forkCLITestCallID(id, `{}`))
			require.NoError(t, before.Err)
			require.Equal(t, forkclitool.CallCompleted, before.Result.Status, "the control: the grant covers the tool")
			calls, events := p.calls(), len(p.consumer.recorded())

			tt.change(p)

			stale := p.d.Dispatch(ctx, held, forkCLITestCallID(id, `{}`))
			require.NoError(t, stale.Err)
			requireForkCLIError(t, stale, forkclitool.CallError, forkclitool.ErrorGrantExpired)
			// The change expires the grant for the tools it left alone too.
			requireForkCLIError(t, p.d.Dispatch(ctx, held, forkCLITestCall(p.builtin.name, `{}`)), forkclitool.CallError, forkclitool.ErrorGrantExpired)
			fresh := forkCLITestGrant(t, p.d)
			requireForkCLIError(t, p.d.Dispatch(ctx, fresh, forkCLITestCallID(id, `{}`)), forkclitool.CallError, tt.code)
			require.Equal(t, calls, p.calls(), "no handler ran after the change")
			require.Len(t, p.consumer.recorded(), events, "no hook ran after the change")

			// The refusal is about the tool, not the turn.
			require.Equal(t, forkclitool.CallCompleted, p.d.Dispatch(ctx, fresh, forkCLITestCall(p.builtin.name, `{}`)).Result.Status)
		})
	}

	// The tool keeps its ID but takes other input, so neither the handler
	// the grant covered nor the one that replaced it runs under the grant.
	t.Run("SchemaNarrowed", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		p := newForkCLIPolicyTurn(t)
		held := forkCLITestGrant(t, p.d)
		narrowed := p.active
		narrowed.forkCLIFakeTool = newForkCLITestTool(p.active.name)
		narrowed.params = map[string]any{"query": map[string]any{"type": "string", "enum": []string{"docs"}}}
		require.Equal(t, p.active.id(), narrowed.id())
		p.d.Env.Tools = append(p.without(p.active.name), narrowed)

		requireForkCLIError(t, p.d.Dispatch(ctx, held, forkCLITestCallID(narrowed.id(), `{"query":"all"}`)), forkclitool.CallError, forkclitool.ErrorGrantExpired)
		require.Empty(t, p.active.calls())
		require.Empty(t, narrowed.calls())
		require.Empty(t, p.consumer.recorded())
	})

	// A replaced environment that lists the same tools under the same
	// policy keeps the grant, and the call runs the handler of the
	// environment it is checked against, not the one the grant saw.
	t.Run("EnvReplacedAlike", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		p := newForkCLIPolicyTurn(t)
		held := forkCLITestGrant(t, p.d)
		rebuilt := p.active
		rebuilt.forkCLIFakeTool = newForkCLITestTool(p.active.name)
		rebuilt.params = p.active.params
		p.d.Env = turnEnvironment{
			Tools:              append(p.without(p.active.name), rebuilt),
			ActiveTools:        p.d.Env.ActiveTools,
			AllowInactiveTools: p.d.Env.AllowInactiveTools,
			BuiltinToolNames:   p.d.Env.BuiltinToolNames,
		}

		require.Equal(t, forkclitool.CallCompleted, p.d.Dispatch(ctx, held, forkCLITestCallID(p.active.id(), `{"query":"a"}`)).Result.Status)
		require.Empty(t, p.active.calls())
		require.Equal(t, []string{`{"query":"a"}`}, rebuilt.calls())
	})
}

// TestForkCLIPolicyChangeTurn changes the config of a real MCP server after
// the grant and rebuilds the turn environment as the next step does. The
// script's call never reaches the server.
func TestForkCLIPolicyChangeTurn(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name   string
		change func(*database.UpdateMCPServerConfigParams)
	}{
		{name: "ToolDenied", change: func(p *database.UpdateMCPServerConfigParams) { p.ToolDenyList = []string{"echo"} }},
		{name: "ServerDisabled", change: func(p *database.UpdateMCPServerConfigParams) { p.Enabled = false }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := chatdTestContext(t)
			b := newForkCLIParityBase(t)
			serverID, calls := b.mcpServer(t, b.org.ID, "org", false, &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "echoed"}}})
			p := newForkCLIParity(t, b.server, b.db, b.rootChat(t, database.NullChatPlanMode{}, serverID), b.conn, nil)
			p.cli.Classify = forkCLIClassifyTool
			id := p.entries["org__echo"].ID
			require.NotEmpty(t, id)
			held := forkCLITestGrant(t, p.cli)
			require.Equal(t, forkclitool.CallCompleted, p.cli.Dispatch(ctx, held, forkCLITestCallID(id, `{}`)).Result.Status)
			require.EqualValues(t, 1, calls.Load(), "the control: the call reaches the server")
			events := len(p.hooks.recorded())

			config, err := b.db.GetMCPServerConfigByID(ctx, serverID)
			require.NoError(t, err)
			update := database.UpdateMCPServerConfigParams{
				ID: config.ID, DisplayName: config.DisplayName, Slug: config.Slug, Transport: config.Transport, Url: config.Url,
				AuthType: config.AuthType, OAuth2ClientRegistration: config.OAuth2ClientRegistration,
				ToolAllowList: config.ToolAllowList, ToolDenyList: config.ToolDenyList,
				Availability: config.Availability, Enabled: config.Enabled, UpdatedBy: b.user.ID,
			}
			tt.change(&update)
			_, err = b.db.UpdateMCPServerConfig(ctx, update)
			require.NoError(t, err)
			messages, err := b.db.GetChatMessagesByChatID(ctx, database.GetChatMessagesByChatIDParams{ChatID: p.chat.ID})
			require.NoError(t, err)
			env, err := b.server.buildTurnEnvironment(ctx, generationPrepareInput{Chat: p.chat, Messages: messages})
			require.NoError(t, err)
			t.Cleanup(env.Close)
			p.cli.Env = env

			requireForkCLIError(t, p.cli.Dispatch(ctx, held, forkCLITestCallID(id, `{}`)), forkclitool.CallError, forkclitool.ErrorGrantExpired)
			requireForkCLIError(t, p.cli.Dispatch(ctx, forkCLITestGrant(t, p.cli), forkCLITestCallID(id, `{}`)), forkclitool.CallError, forkclitool.ErrorUnknownTool)
			require.EqualValues(t, 1, calls.Load(), "the server saw no call after the change")
			require.Len(t, p.hooks.recorded(), events)
		})
	}
}

// TestForkCLIPolicyChangeBridge replaces the turn environment while a
// bridged process runs. The bridge minted its grant at the start, so the
// process can no longer describe or call the MCP tool.
func TestForkCLIPolicyChangeBridge(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	p := newForkCLIPolicyTurn(t)
	h := newForkCLIBridgeHarness(t, p.d)
	b, peer := h.startBridged(ctx, t)
	call := func(frame uint64) forkclitool.CallResult {
		return forkCLIBridgeResult[forkclitool.CallResult](t, peer.do(ctx, frame, forkclitool.MethodCall, forkclitool.CallRequest{
			Version: forkclitool.Version, RequestID: uuid.New(), ToolID: p.active.id(), Input: json.RawMessage(`{}`),
		}))
	}
	describe := forkclitool.DescribeRequest{Version: forkclitool.Version, Name: p.active.name}
	require.Equal(t, forkclitool.CallCompleted, call(1).Status, "the control: the process can call the tool")
	forkCLIBridgeResult[forkclitool.DescribeResult](t, peer.do(ctx, 2, forkclitool.MethodDescribe, describe))

	env := p.d.Env
	env.Tools = p.without(p.active.name)
	p.d.Env = env

	requireForkCLIBridgeRefusal(t, peer.do(ctx, 3, forkclitool.MethodDescribe, describe), forkclitool.ErrorGrantExpired)
	refused := call(4)
	require.Equal(t, forkclitool.CallError, refused.Status)
	require.NotNil(t, refused.Error)
	require.Equal(t, forkclitool.ErrorGrantExpired, refused.Error.Code)
	require.Empty(t, refused.Content)
	require.Len(t, p.active.calls(), 1)
	require.Len(t, p.consumer.recorded(), 2, "only the first call ran its hooks")
	report := b.Close()
	require.NoError(t, report.Err)
	require.Len(t, report.Usage.Billed, 1, "the refused call is not billed")
}
