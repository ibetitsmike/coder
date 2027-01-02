package chatd

import (
	"maps"
	"net/http"
	"slices"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

// forkCLIWantBuiltinAuthority is what a script may do with each builtin in
// a turn that offers it and adds no restriction. A new builtin fails
// TestForkCLIClassifyEveryBuiltin until it gets a row here.
var forkCLIWantBuiltinAuthority = map[string]forkCLIAuthority{
	chattool.ExecuteToolName: forkCLIAuthorityUnknown,
	"attach_file":            forkCLIAuthorityScript,
	chattool.FindToolsName:   forkCLIAuthorityUnknown,

	"read_file":                  forkCLIAuthorityScript,
	"write_file":                 forkCLIAuthorityScript,
	"edit_files":                 forkCLIAuthorityScript,
	"process_output":             forkCLIAuthorityScript,
	"process_list":               forkCLIAuthorityScript,
	"process_signal":             forkCLIAuthorityScript,
	"list_templates":             forkCLIAuthorityScript,
	"read_template":              forkCLIAuthorityScript,
	chattool.OpenPreviewToolName: forkCLIAuthorityScript,
	"read_skill":                 forkCLIAuthorityScript,
	"read_skill_file":            forkCLIAuthorityScript,
	"todo_write":                 forkCLIAuthorityScript,
	"todo_read":                  forkCLIAuthorityScript,
	viewImageToolName:            forkCLIAuthorityScript,
	saveChatFileToolName:         forkCLIAuthorityScript,
	chatNotesToolName:            forkCLIAuthorityScript,
	chatHistoryToolName:          forkCLIAuthorityScript,
	// A parent's subagent tool is unbilled, so it runs alone.
	listSubagentModelsToolName: forkCLIAuthorityStandalone,

	askUserQuestionToolName: forkCLIAuthorityStandalone,
	"propose_plan":          forkCLIAuthorityStandalone,
	"new_context":           forkCLIAuthorityStandalone,
	"advisor":               forkCLIAuthorityStandalone,
	"wait_agent":            forkCLIAuthorityStandalone,
	"acp_wait_agent":        forkCLIAuthorityStandalone,
	"wait_for_events":       forkCLIAuthorityStandalone,
	"await_workflow":        forkCLIAuthorityStandalone,
	workflowReportToolName:  forkCLIAuthorityStandalone,

	"create_workspace": forkCLIAuthorityStandalone,
	"start_workspace":  forkCLIAuthorityStandalone,
	"stop_workspace":   forkCLIAuthorityStandalone,

	spawnAgentToolName:                 forkCLIAuthorityStandalone,
	taskToolName:                       forkCLIAuthorityStandalone,
	messageAgentToolName:               forkCLIAuthorityStandalone,
	"interrupt_agent":                  forkCLIAuthorityStandalone,
	"archive_agent":                    forkCLIAuthorityStandalone,
	"list_agents":                      forkCLIAuthorityStandalone,
	"acp_spawn_agent":                  forkCLIAuthorityStandalone,
	"acp_message_agent":                forkCLIAuthorityStandalone,
	"acp_interrupt_agent":              forkCLIAuthorityStandalone,
	"manage_automations":               forkCLIAuthorityStandalone,
	"schedule_wakeup":                  forkCLIAuthorityStandalone,
	"notify_user":                      forkCLIAuthorityStandalone,
	"message_family_chat":              forkCLIAuthorityStandalone,
	"list_family_chats":                forkCLIAuthorityStandalone,
	"search_chats":                     forkCLIAuthorityStandalone,
	"read_chat_transcript":             forkCLIAuthorityStandalone,
	recallToolName:                     forkCLIAuthorityStandalone,
	"run_workflow":                     forkCLIAuthorityStandalone,
	"list_workflows":                   forkCLIAuthorityStandalone,
	listWorkspacesToolName:             forkCLIAuthorityStandalone,
	requestWorkspaceToolName:           forkCLIAuthorityStandalone,
	chattool.ReadMemoryToolName:        forkCLIAuthorityStandalone,
	chattool.SaveMemoryToolName:        forkCLIAuthorityStandalone,
	chattool.EditMemoryToolName:        forkCLIAuthorityStandalone,
	chattool.DeleteMemoryToolName:      forkCLIAuthorityStandalone,
	chattool.ConsolidateMemoryToolName: forkCLIAuthorityStandalone,

	"computer":   forkCLIAuthorityUnknown,
	"web_search": forkCLIAuthorityUnknown,
}

// forkCLIRefusalCode is the error code of a snapshot refusal, or empty when
// a script may call the tool.
func forkCLIRefusalCode(refusal *forkclitool.Error) forkclitool.ErrorCode {
	if refusal == nil {
		return ""
	}
	return refusal.Code
}

// forkCLIAuthorityCode is the snapshot refusal code an authority gives.
func forkCLIAuthorityCode(authority forkCLIAuthority) forkclitool.ErrorCode {
	switch authority {
	case forkCLIAuthorityScript:
		return ""
	case forkCLIAuthorityStandalone:
		return forkclitool.ErrorStandalone
	default:
		return forkclitool.ErrorUnavailable
	}
}

// requireForkCLIClassification checks the production classifier's refusals
// on a real turn: every MCP tool the turn offers is callable from a script,
// and every builtin keeps its authority, narrowed by the turn.
func requireForkCLIClassification(t *testing.T, env turnEnvironment, sources map[uuid.UUID]forkCLISource) {
	t.Helper()
	snap, err := (&forkCLIDispatcher{Env: env, MCPSources: sources, Classify: forkCLIClassifyTool}).snapshot()
	require.NoError(t, err)
	for i, entry := range snap.catalog.Entries {
		got := forkCLIRefusalCode(snap.refusals[i])
		switch entry.Source {
		case forkCLISourceMCP, forkCLISourceMCPInline, forkCLISourceMCPInternal, forkCLISourceWorkspaceMCP:
			if entry.Disposition == forkCLIWorkspaceCLI {
				require.Empty(t, got, "MCP tool %s", entry.ID)
			}
		case forkCLISourceBuiltin:
			want, ok := forkCLIWantBuiltinAuthority[entry.Name]
			require.True(t, ok, "builtin %q has no expected authority", entry.Name)
			_, stopAfter := env.StopAfterTools[entry.Name]
			if want == forkCLIAuthorityScript && (stopAfter || env.ExclusiveToolNames[entry.Name]) {
				want = forkCLIAuthorityStandalone
			}
			if !env.BuiltinToolNames[entry.Name] || env.DynamicToolNames[entry.Name] {
				want = forkCLIAuthorityUnknown
			}
			require.Equal(t, forkCLIAuthorityCode(want), got, "builtin %s", entry.Name)
		default:
			require.Equal(t, forkclitool.ErrorUnavailable, got, "%s tool %s", entry.Source, entry.ID)
		}
	}
}

// TestForkCLIClassifyTool covers the production classifier over every
// source and disposition.
func TestForkCLIClassifyTool(t *testing.T) {
	t.Parallel()

	sources := []forkCLISource{
		forkCLISourceBuiltin, forkCLISourceMCP, forkCLISourceMCPInline, forkCLISourceMCPInternal,
		forkCLISourceWorkspaceMCP, forkCLISourceDynamic, forkCLISourceProvider, "made_up",
	}
	dispositions := []forkCLIDisposition{
		forkCLINative, forkCLIShell, forkCLIWorkspaceCLI, forkCLIStandaloneCLI,
		forkCLIComputerAction, forkCLIUnavailable, "made_up",
	}
	for _, source := range sources {
		for _, disposition := range dispositions {
			want := forkCLIAuthorityUnknown
			switch {
			case source == forkCLISourceBuiltin && (disposition == forkCLIWorkspaceCLI || disposition == forkCLINative):
				want = forkCLIAuthorityScript
			case source == forkCLISourceBuiltin && disposition == forkCLIStandaloneCLI:
				want = forkCLIAuthorityStandalone
			case disposition == forkCLIWorkspaceCLI && (source == forkCLISourceMCP ||
				source == forkCLISourceMCPInline || source == forkCLISourceMCPInternal ||
				source == forkCLISourceWorkspaceMCP):
				want = forkCLIAuthorityScript
			}
			got := forkCLIClassifyTool(forkCLIToolIdentity{Source: source, Disposition: disposition})
			require.Equal(t, want, got, "%s %s", source, disposition)
		}
	}
}

// TestForkCLIClassifyEveryBuiltin pins the authority of every builtin under
// the production classifier.
func TestForkCLIClassifyEveryBuiltin(t *testing.T) {
	t.Parallel()

	require.ElementsMatch(t, slices.Collect(maps.Keys(forkToolDeclarations)),
		slices.Collect(maps.Keys(forkCLIWantBuiltinAuthority)),
		"a builtin needs an expected script authority")

	names := slices.Sorted(maps.Keys(forkCLIWantBuiltinAuthority))
	tools := make([]fantasy.AgentTool, 0, len(names)+1)
	for _, name := range names {
		tools = append(tools, newForkCLITestTool(name))
	}
	tools = append(tools, newForkCLITestTool("new_builtin"))
	d := newForkCLITestDispatcher(t, nil, tools...)
	d.Classify = forkCLIClassifyTool

	snap, err := d.snapshot()
	require.NoError(t, err)
	got := map[string]forkclitool.ErrorCode{}
	for i, entry := range snap.catalog.Entries {
		got[entry.Name] = forkCLIRefusalCode(snap.refusals[i])
	}
	want := map[string]forkclitool.ErrorCode{"new_builtin": forkclitool.ErrorUnavailable}
	for name, authority := range forkCLIWantBuiltinAuthority {
		want[name] = forkCLIAuthorityCode(authority)
	}
	require.Equal(t, want, got)
}

// TestForkCLIClassifyMCP shows that a script reaches an MCP tool of every
// source, active or deferred, with its input unchanged, and that the
// classifier never widens a refusal.
func TestForkCLIClassifyMCP(t *testing.T) {
	t.Parallel()

	orgServer, inlineServer, internalServer := uuid.New(), uuid.New(), uuid.New()
	newMCP := func(name string, server uuid.UUID) forkCLITestMCPTool {
		tool := forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool(name), serverID: server}
		tool.params = map[string]any{"query": map[string]any{"type": "string"}}
		return tool
	}
	type mcpCase struct {
		tool fantasy.AgentTool
		id   string
		ran  func() []string
	}
	var cases []mcpCase
	addMCP := func(name string, server uuid.UUID, source forkCLISource) {
		tool := newMCP(name, server)
		cases = append(cases, mcpCase{tool: tool, id: string(source) + ":" + server.String() + "/" + name, ran: tool.calls})
	}
	addWorkspace := func(name string) {
		tool := forkCLITestWorkspaceMCPTool{forkCLIFakeTool: newForkCLITestTool(name), server: "ws"}
		cases = append(cases, mcpCase{tool: tool, id: tool.id(), ran: tool.calls})
	}
	for _, suffix := range []string{"active", "deferred"} {
		addMCP("org_"+suffix, orgServer, forkCLISourceMCP)
		addMCP("inline_"+suffix, inlineServer, forkCLISourceMCPInline)
		addMCP("internal_"+suffix, internalServer, forkCLISourceMCPInternal)
		addWorkspace("ws_" + suffix)
	}
	hidden := newMCP("org_hidden", orgServer)
	dynamic := newForkCLITestTool("client_tool")
	unknown := newForkCLITestTool("new_builtin")

	tools := []fantasy.AgentTool{hidden, dynamic, unknown}
	active := []string{"client_tool", "new_builtin"}
	deferred := map[string]bool{}
	for _, c := range cases {
		tools = append(tools, c.tool)
		if name := c.tool.Info().Name; slices.Contains([]string{"org_deferred", "inline_deferred", "internal_deferred", "ws_deferred"}, name) {
			deferred[name] = true
		} else {
			active = append(active, name)
		}
	}
	d := newForkCLITestDispatcher(t, nil, tools...)
	d.Classify = forkCLIClassifyTool
	d.MCPSources = map[uuid.UUID]forkCLISource{inlineServer: forkCLISourceMCPInline, internalServer: forkCLISourceMCPInternal}
	d.Env.ActiveTools = active
	d.Env.AllowInactiveTools = deferred
	d.Env.DynamicToolNames = map[string]bool{"client_tool": true}
	d.Env.ProviderTools = []chatloop.ProviderTool{forkCLIWebSearch(), forkCLIComputer()}
	ctx := testutil.Context(t, testutil.WaitShort)
	grant := forkCLITestGrant(t, d)

	for _, c := range cases {
		input := `{"query":"a\u00e9","extra":[2,1]}`
		outcome := d.Dispatch(ctx, grant, forkCLITestCallID(c.id, input))
		require.NoError(t, outcome.Err, c.id)
		require.Equal(t, forkclitool.CallCompleted, outcome.Result.Status, c.id)
		require.Equal(t, c.id, outcome.Result.ToolID)
		require.Equal(t, []string{input}, c.ran(), c.id)
	}

	// An inactive tool the turn does not allow is not in the catalog.
	requireForkCLIError(t, d.Dispatch(ctx, grant, forkCLITestCallID("mcp:"+orgServer.String()+"/org_hidden", `{}`)),
		forkclitool.CallError, forkclitool.ErrorUnknownTool)
	for _, id := range []string{"dynamic:client_tool", "builtin:new_builtin", "provider:web_search", "provider:computer"} {
		requireForkCLIError(t, d.Dispatch(ctx, grant, forkCLITestCallID(id, `{}`)), forkclitool.CallError, forkclitool.ErrorUnavailable)
	}
	require.Empty(t, hidden.calls())
	require.Empty(t, dynamic.calls())
	require.Empty(t, unknown.calls())
}

// TestForkCLIClassifyMCPHookDeny shows that a hook still denies an MCP tool
// the classifier allows.
func TestForkCLIClassifyMCPHookDeny(t *testing.T) {
	t.Parallel()

	hooks, consumer := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
		return http.StatusOK, `{"permission":{"decision":"deny","reason":"no search"}}`
	})
	tool := forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool("search"), serverID: uuid.New()}
	d := newForkCLITestDispatcher(t, hooks, tool)
	d.Classify = forkCLIClassifyTool

	outcome := d.Dispatch(testutil.Context(t, testutil.WaitShort), forkCLITestGrant(t, d), forkCLITestCallID(tool.id(), `{}`))
	require.NoError(t, outcome.Err)
	requireForkCLIError(t, outcome, forkclitool.CallDenied, forkclitool.ErrorDenied)
	require.Contains(t, outcome.Result.Error.Message, "no search")
	require.Len(t, consumer.recorded(), 1)
	require.Empty(t, tool.calls())
}

// TestForkCLIClassifyUnencodableSchema shows that a tool whose input schema
// does not encode refuses only itself.
func TestForkCLIClassifyUnencodableSchema(t *testing.T) {
	t.Parallel()

	broken := forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool("broken"), serverID: uuid.New()}
	broken.params = map[string]any{"x": make(chan int)}
	healthy := forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool("healthy"), serverID: uuid.New()}
	todo := newForkCLITestTool("todo_read")
	d := newForkCLITestDispatcher(t, nil, broken, healthy, todo)
	d.Classify = forkCLIClassifyTool
	d.schemaWarned = newForkCLISchemaWarnings()
	sink := testutil.NewFakeSink(t)
	d.Logger = sink.Logger()
	ctx := testutil.Context(t, testutil.WaitShort)

	grant := forkCLITestGrant(t, d)
	require.Equal(t, grant.PolicyDigest, forkCLITestDigest(t, d), "the digest is stable")

	requireForkCLIError(t, d.Dispatch(ctx, grant, forkCLITestCallID(broken.id(), `{}`)), forkclitool.CallError, forkclitool.ErrorUnavailable)
	for _, id := range []string{healthy.id(), "builtin:todo_read"} {
		outcome := d.Dispatch(ctx, grant, forkCLITestCallID(id, `{}`))
		require.NoError(t, outcome.Err, id)
		require.Equal(t, forkclitool.CallCompleted, outcome.Result.Status, id)
	}
	require.Empty(t, broken.calls())
	require.Len(t, healthy.calls(), 1)
	require.Len(t, todo.calls(), 1)

	// Every read and call takes a snapshot, but the broken tool is logged
	// once, also by a copy of the dispatcher, as a bash call makes one.
	copied := *d
	requireForkCLIError(t, copied.Dispatch(ctx, grant, forkCLITestCallID(broken.id(), `{}`)), forkclitool.CallError, forkclitool.ErrorUnavailable)
	warnings := func() []slog.SinkEntry {
		return sink.Entries(func(e slog.SinkEntry) bool {
			return e.Level == slog.LevelWarn && e.Message == "script tool has no input schema"
		})
	}
	require.Len(t, warnings(), 1)

	// A dispatcher without the shared set logs every snapshot.
	copied.schemaWarned = nil
	requireForkCLIError(t, copied.Dispatch(ctx, grant, forkCLITestCallID(broken.id(), `{}`)), forkclitool.CallError, forkclitool.ErrorUnavailable)
	require.Greater(t, len(warnings()), 1)
}
