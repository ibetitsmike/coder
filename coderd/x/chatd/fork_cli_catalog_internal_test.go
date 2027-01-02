package chatd

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"
	fantasyopenai "charm.land/fantasy/providers/openai"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	"cdr.dev/slog/v3"
	"cdr.dev/slog/v3/sloggers/slogtest"
	agentproto "github.com/coder/coder/v2/agent/proto"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbfake"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatd/mcpclient"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
)

type forkCLITestTool struct {
	dynamicTool
	configID uuid.UUID
}

func (t *forkCLITestTool) MCPServerConfigID() uuid.UUID { return t.configID }

// forkCLITestRemoteTool is an MCP tool whose server listed it as the part
// of its name after the slug.
type forkCLITestRemoteTool struct{ forkCLITestTool }

func (t *forkCLITestRemoteTool) ForkOriginalName() string {
	if _, original, ok := strings.Cut(t.name, "__"); ok {
		return original
	}
	return t.name
}

type forkCLITestWorkspaceTool struct {
	dynamicTool
	server string
}

func (t *forkCLITestWorkspaceTool) ServerName() string { return t.server }

func (t *forkCLITestWorkspaceTool) ForkRoutingName() string { return t.name }

func forkCLITool(name string) fantasy.AgentTool {
	return &dynamicTool{name: name, description: name}
}

func forkCLIMCPTool(name string, configID uuid.UUID) fantasy.AgentTool {
	return &forkCLITestRemoteTool{forkCLITestTool{dynamicTool: dynamicTool{name: name}, configID: configID}}
}

func forkCLIComputer() chatloop.ProviderTool {
	return chatloop.ProviderTool{
		Definition: fantasy.ProviderDefinedTool{ID: "anthropic.computer", Name: "computer"},
		Runner:     forkCLITool("computer"),
	}
}

func forkCLIWebSearch() chatloop.ProviderTool {
	return chatloop.ProviderTool{Definition: fantasy.ProviderDefinedTool{ID: "openai.web_search", Name: "web_search"}}
}

func forkCLIDefinitionNames(definitions []fantasy.Tool) []string {
	names := make([]string, 0, len(definitions))
	for _, definition := range definitions {
		names = append(names, definition.GetName())
	}
	return names
}

func forkCLIEntryNames(catalog forkCLICatalog) []string {
	names := make([]string, 0, len(catalog.Entries))
	for _, entry := range catalog.Entries {
		names = append(names, entry.Name)
	}
	return names
}

func forkCLIEntriesByName(catalog forkCLICatalog) map[string]forkCLICatalogEntry {
	out := make(map[string]forkCLICatalogEntry, len(catalog.Entries))
	for _, entry := range catalog.Entries {
		out[entry.Name] = entry
	}
	return out
}

func TestForkCLICatalog(t *testing.T) {
	t.Parallel()

	orgID, inlineID, internalID := uuid.New(), uuid.New(), uuid.New()
	sources := map[uuid.UUID]forkCLISource{inlineID: forkCLISourceMCPInline, internalID: forkCLISourceMCPInternal}

	t.Run("Inventory", func(t *testing.T) {
		t.Parallel()

		attach := forkCLITool("attach_file")
		workspaceTool := &forkCLITestWorkspaceTool{dynamicTool: dynamicTool{name: "workspace__echo"}, server: "workspace"}
		secretMCP := forkCLIMCPTool("org__secret", orgID)
		env := turnEnvironment{
			Tools: []fantasy.AgentTool{
				forkCLITool("read_file"), forkCLITool(chattool.ExecuteToolName), attach,
				forkCLITool("process_output"), forkCLITool(askUserQuestionToolName), forkCLITool("propose_plan"),
				forkCLITool("advisor"), forkCLITool("hidden"), forkCLITool(chattool.FindToolsName),
				forkCLIMCPTool("org__echo", orgID), forkCLIMCPTool("inline__echo", inlineID),
				forkCLIMCPTool("internal__echo", internalID), forkCLIMCPTool("org__deferred", orgID),
				secretAnswerTool{AgentTool: workspaceTool},
				secretAnswerMCPTool{secretAnswerTool: secretAnswerTool{AgentTool: secretMCP}, mcp: secretMCP.(mcpclient.MCPToolIdentifier)},
				forkCLITool("client_tool"),
			},
			ActiveTools: []string{
				"read_file", "execute", "attach_file", "process_output", "ask_user_question", "propose_plan",
				"advisor", "find_tools", "org__echo", "inline__echo", "internal__echo", "workspace__echo",
				"org__secret", "client_tool",
			},
			AllowInactiveTools: map[string]bool{"org__deferred": true},
			ProviderTools:      []chatloop.ProviderTool{forkCLIWebSearch(), forkCLIComputer()},
			DynamicToolNames:   map[string]bool{"client_tool": true},
			StopAfterTools:     map[string]struct{}{askUserQuestionToolName: {}},
			ExclusiveToolNames: map[string]bool{"advisor": true},
		}

		catalog := buildForkCLICatalog(env, sources)
		require.Equal(t, "coder-tool/v1", catalog.Version)
		type row struct {
			ID          string
			Source      forkCLISource
			Disposition forkCLIDisposition
			Deferred    bool
		}
		var got []row
		for _, entry := range catalog.Entries {
			got = append(got, row{entry.ID, entry.Source, entry.Disposition, entry.Deferred})
		}
		require.Equal(t, []row{
			{"builtin:read_file", forkCLISourceBuiltin, forkCLIWorkspaceCLI, false},
			{"builtin:execute", forkCLISourceBuiltin, forkCLIShell, false},
			{"builtin:attach_file", forkCLISourceBuiltin, forkCLINative, false},
			{"builtin:process_output", forkCLISourceBuiltin, forkCLIWorkspaceCLI, false},
			{"builtin:ask_user_question", forkCLISourceBuiltin, forkCLIStandaloneCLI, false},
			{"builtin:propose_plan", forkCLISourceBuiltin, forkCLIStandaloneCLI, false},
			{"builtin:advisor", forkCLISourceBuiltin, forkCLIStandaloneCLI, false},
			{"builtin:find_tools", forkCLISourceBuiltin, forkCLIUnavailable, false},
			{"mcp:" + orgID.String() + "/echo", forkCLISourceMCP, forkCLIWorkspaceCLI, false},
			{"mcp_inline:" + inlineID.String() + "/echo", forkCLISourceMCPInline, forkCLIWorkspaceCLI, false},
			{"mcp_internal:" + internalID.String() + "/echo", forkCLISourceMCPInternal, forkCLIWorkspaceCLI, false},
			{"mcp:" + orgID.String() + "/deferred", forkCLISourceMCP, forkCLIWorkspaceCLI, true},
			{"mcp_workspace:workspace/workspace__echo", forkCLISourceWorkspaceMCP, forkCLIWorkspaceCLI, false},
			{"mcp:" + orgID.String() + "/secret", forkCLISourceMCP, forkCLIWorkspaceCLI, false},
			{"dynamic:client_tool", forkCLISourceDynamic, forkCLIStandaloneCLI, false},
			{"provider:web_search", forkCLISourceProvider, forkCLIUnavailable, false},
			{"provider:computer", forkCLISourceProvider, forkCLIComputerAction, false},
		}, got)

		projection := catalog.project()
		require.Equal(t, []string{"bash", "attach_file"}, projection.ActiveTools)
		require.Same(t, attach, projection.Tools[1], "attach_file must keep its execution instance")
		require.Equal(t, []string{"bash", "attach_file", "computer"}, forkCLIDefinitionNames(projection.definitions()))
		require.Equal(t, projection.definitions(), chatloop.BuildToolDefinitions(projection.Tools, nil, projection.ProviderTools))
		bash := projection.Tools[0].Info()
		require.Equal(t, []string{"command", "description"}, bash.Required)
		require.ElementsMatch(t, []string{"command", "description", "async_after_ms"}, slices.Collect(maps.Keys(bash.Parameters)))
		require.NotContains(t, bash.Description, "no shell")
		response, err := projection.Tools[0].Run(context.Background(), fantasy.ToolCall{Name: "bash", Input: `{}`})
		require.NoError(t, err)
		require.True(t, response.IsError, "the inert bash tool must not run commands")

		// The catalog reads env and must not change the current toolset.
		require.Len(t, env.Tools, 16)
		require.Len(t, env.ProviderTools, 2)
	})

	t.Run("EmptyActiveListsEveryTool", func(t *testing.T) {
		t.Parallel()

		catalog := buildForkCLICatalog(turnEnvironment{
			Tools:              []fantasy.AgentTool{forkCLITool("read_file"), forkCLITool("attach_file")},
			AllowInactiveTools: map[string]bool{"read_file": true},
		}, nil)
		require.Equal(t, []string{"read_file", "attach_file"}, forkCLIEntryNames(catalog))
		// An empty active list makes every tool active, so none is deferred.
		for _, entry := range catalog.Entries {
			require.False(t, entry.Deferred, entry.Name)
		}
		projection := catalog.project()
		require.Equal(t, []string{"bash", "attach_file"}, forkCLIDefinitionNames(projection.definitions()))
		require.Contains(t, projection.Tools[0].Info().Description, "no shell")
	})

	t.Run("Collisions", func(t *testing.T) {
		t.Parallel()

		first := forkCLIMCPTool("shared__echo", orgID)
		tools := mcpclient.AppendTools(context.Background(), slog.Make(), []fantasy.AgentTool{forkCLITool("read_file")},
			[]fantasy.AgentTool{first, forkCLIMCPTool("shared__echo", inlineID)})
		client := forkCLITool("dup")
		tools = append(tools, forkCLITool("dup"), client, forkCLITool("computer"))
		catalog := buildForkCLICatalog(turnEnvironment{
			Tools:            tools,
			ProviderTools:    []chatloop.ProviderTool{forkCLIComputer()},
			DynamicToolNames: map[string]bool{"dup": true},
		}, sources)
		entries := forkCLIEntriesByName(catalog)
		require.Len(t, catalog.Entries, 4)
		// MCP keeps the first tool of a name, in trust order.
		require.Same(t, first, entries["shared__echo"].Tool)
		require.Equal(t, forkCLISourceMCP, entries["shared__echo"].Source)
		// Dispatch keeps the last tool of a name, and a provider runner
		// replaces a function tool.
		require.Same(t, client, entries["dup"].Tool)
		require.Equal(t, "provider:computer", entries["computer"].ID)
		require.Equal(t, forkCLIComputerAction, entries["computer"].Disposition)

		// Dispatch skips a provider tool without a runner, so the
		// function tool of the same name stays callable.
		search := forkCLITool("web_search")
		catalog = buildForkCLICatalog(turnEnvironment{
			Tools:            []fantasy.AgentTool{search},
			ProviderTools:    []chatloop.ProviderTool{forkCLIWebSearch()},
			DynamicToolNames: map[string]bool{"web_search": true},
		}, nil)
		require.Len(t, catalog.Entries, 1)
		require.Same(t, search, catalog.Entries[0].Tool)
		require.Equal(t, "dynamic:web_search", catalog.Entries[0].ID)
		require.Equal(t, forkCLIStandaloneCLI, catalog.Entries[0].Disposition)
	})

	t.Run("RemoteMCPIdentity", func(t *testing.T) {
		t.Parallel()

		ctx := testutil.Context(t, testutil.WaitLong)
		logger := slogtest.Make(t, &slogtest.Options{IgnoreErrors: true})
		configID := uuid.New()
		// connect lists the tools of one MCP server config under slug, as a
		// turn does.
		connect := func(slug string, names ...string) []fantasy.AgentTool {
			srv := mcp.NewServer(&mcp.Implementation{Name: "identity", Version: "1.0.0"}, nil)
			for _, name := range names {
				mcp.AddTool(srv, &mcp.Tool{Name: name, InputSchema: &jsonschema.Schema{Type: "object"}},
					func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
						return &mcp.CallToolResult{}, nil, nil
					})
			}
			tools, _, cleanup := mcpclient.ConnectInProcess(ctx, logger, []mcpclient.InProcessServer{{ID: configID, Slug: slug, Server: srv}})
			t.Cleanup(cleanup)
			require.Len(t, tools, len(names))
			return tools
		}
		entries := func(tools ...fantasy.AgentTool) []forkCLICatalogEntry {
			return buildForkCLICatalog(turnEnvironment{Tools: tools}, nil).Entries
		}
		prefix := "mcp:" + configID.String() + "/"

		// Renaming the server slug changes the model-facing name, not the ID.
		before, after := entries(connect("old-slug", "echo")...), entries(connect("new.slug", "echo")...)
		require.Equal(t, "old-slug__echo", before[0].Name)
		require.Equal(t, "new_slug__echo", after[0].Name)
		require.Equal(t, prefix+"echo", before[0].ID)
		require.Equal(t, before[0].ID, after[0].ID)
		require.Equal(t, forkCLIWorkspaceCLI, after[0].Disposition)

		// Sanitization and truncation give distinct tools one model-facing
		// name. Their IDs stay distinct and keep the names the server listed.
		long := strings.Repeat("x", 70)
		for _, originals := range [][]string{{"a.b", "a_b"}, {long + "1", long + "2"}} {
			listed := connect("srv", originals...)
			require.Equal(t, listed[0].Info().Name, listed[1].Info().Name)
			first, second := entries(listed[0])[0], entries(listed[1])[0]
			require.ElementsMatch(t, []string{prefix + originals[0], prefix + originals[1]}, []string{first.ID, second.ID})
			// Dispatch keeps the last tool of a name, and the catalog keeps
			// that tool's ID.
			both := entries(listed...)
			require.Len(t, both, 1)
			require.Same(t, listed[1], both[0].Tool)
			require.Equal(t, second.ID, both[0].ID)
		}

		// The secret answer wrapper keeps the identity of the tool it wraps.
		wrapped := connect("old-slug", "echo")[0]
		secret := entries(secretAnswerMCPTool{
			secretAnswerTool: secretAnswerTool{AgentTool: wrapped},
			mcp:              wrapped.(mcpclient.MCPToolIdentifier),
		})[0]
		require.Equal(t, before[0].ID, secret.ID)
		require.Equal(t, before[0].Name, secret.Name)
		require.Equal(t, forkCLIWorkspaceCLI, secret.Disposition)

		// Without the name the server listed, the model-facing name is no
		// stable ID, so the tool is unavailable.
		anonymous := &forkCLITestTool{dynamicTool: dynamicTool{name: "srv__echo"}, configID: configID}
		catalog := buildForkCLICatalog(turnEnvironment{Tools: []fantasy.AgentTool{anonymous}}, nil)
		require.Len(t, catalog.Entries, 1)
		require.Empty(t, catalog.Entries[0].ID)
		require.Equal(t, forkCLIUnavailable, catalog.Entries[0].Disposition)
		require.Empty(t, catalog.project().definitions())
	})

	t.Run("EveryBuiltinIsClassified", func(t *testing.T) {
		t.Parallel()

		require.ElementsMatch(t, slices.Collect(maps.Keys(forkToolDeclarations)),
			slices.Collect(maps.Keys(forkCLIBuiltinDispositions)),
			"a builtin needs an explicit Bash CLI disposition")

		// A builtin without a decision fails closed.
		catalog := buildForkCLICatalog(turnEnvironment{Tools: []fantasy.AgentTool{forkCLITool("new_builtin")}}, nil)
		require.Equal(t, forkCLIUnavailable, catalog.Entries[0].Disposition)
		require.Empty(t, catalog.project().definitions())
	})

	t.Run("AuthorityBeyondTheChatIsStandalone", func(t *testing.T) {
		t.Parallel()

		// These act on the owner's other chats, automations,
		// notifications or project memory, or change the turn's binding.
		names := []string{
			spawnAgentToolName, taskToolName, messageAgentToolName, "interrupt_agent", "archive_agent",
			"list_agents", "acp_spawn_agent", "acp_message_agent", "acp_interrupt_agent",
			"manage_automations", "schedule_wakeup", "notify_user", "message_family_chat",
			"list_family_chats", "search_chats", "read_chat_transcript", recallToolName, "run_workflow", "list_workflows", listWorkspacesToolName, requestWorkspaceToolName,
			chattool.ReadMemoryToolName, chattool.SaveMemoryToolName, chattool.DeleteMemoryToolName,
			chattool.EditMemoryToolName, chattool.ConsolidateMemoryToolName, "create_workspace", "start_workspace", "stop_workspace",
			"new_context", "wait_agent", "wait_for_events", "await_workflow", workflowReportToolName,
		}
		tools := make([]fantasy.AgentTool, 0, len(names))
		for _, name := range names {
			tools = append(tools, forkCLITool(name))
		}
		catalog := buildForkCLICatalog(turnEnvironment{Tools: tools}, nil)
		require.Len(t, catalog.Entries, len(names))
		for _, entry := range catalog.Entries {
			require.Equal(t, forkCLIStandaloneCLI, entry.Disposition, entry.Name)
		}
	})

	t.Run("TurnPolicyMakesWorkspaceToolStandalone", func(t *testing.T) {
		t.Parallel()

		entries := forkCLIEntriesByName(buildForkCLICatalog(turnEnvironment{
			Tools:              []fantasy.AgentTool{forkCLITool("read_file"), forkCLITool("todo_write"), forkCLITool("process_list")},
			StopAfterTools:     map[string]struct{}{"todo_write": {}},
			ExclusiveToolNames: map[string]bool{"process_list": true},
		}, nil))
		require.Equal(t, forkCLIWorkspaceCLI, entries["read_file"].Disposition)
		require.Equal(t, forkCLIStandaloneCLI, entries["todo_write"].Disposition)
		require.Equal(t, forkCLIStandaloneCLI, entries["process_list"].Disposition)
	})

	t.Run("WorkspaceMCPIDSurvivesRenames", func(t *testing.T) {
		t.Parallel()

		idOf := func(names ...string) map[string]string {
			infos := make([]workspacesdk.MCPToolInfo, 0, len(names))
			for _, name := range names {
				infos = append(infos, workspacesdk.MCPToolInfo{Name: name})
			}
			catalog := buildForkCLICatalog(turnEnvironment{Tools: chattool.NewWorkspaceMCPTools(infos, nil)}, nil)
			out := make(map[string]string, len(catalog.Entries))
			for _, entry := range catalog.Entries {
				out[entry.Name] = entry.ID
			}
			return out
		}
		before := idOf("ws__a_b")
		require.Equal(t, map[string]string{"ws__a_b": "mcp_workspace:ws/ws__a_b"}, before)
		// A new tool takes the model-facing name of the old one, which
		// moves to a suffix. The old tool keeps its ID.
		after := idOf("ws__a_b", "ws__a.b")
		require.Equal(t, map[string]string{
			"ws__a_b":   "mcp_workspace:ws/ws__a.b",
			"ws__a_b_2": "mcp_workspace:ws/ws__a_b",
		}, after)
	})

	t.Run("PolicyDeniesAttach", func(t *testing.T) {
		t.Parallel()

		tools, _, providers := customAgentToolPolicy{Tools: []string{"read_file", "execute"}}.filter(
			[]fantasy.AgentTool{forkCLITool("read_file"), forkCLITool("execute"), forkCLITool("attach_file")},
			nil, []chatloop.ProviderTool{forkCLIWebSearch()}, nil)
		projection := buildForkCLICatalog(turnEnvironment{Tools: tools, ProviderTools: providers}, nil).project()
		require.Equal(t, []string{"bash"}, forkCLIDefinitionNames(projection.definitions()))
	})

	t.Run("PolicyDeniesEverything", func(t *testing.T) {
		t.Parallel()

		tools, _, providers := customAgentToolPolicy{Tools: []string{}, MCPMode: string(workspacesdk.AgentDefinitionMCPNone)}.filter(
			[]fantasy.AgentTool{forkCLITool("read_file"), forkCLITool("attach_file"), forkCLIMCPTool("org__echo", orgID)},
			nil, []chatloop.ProviderTool{forkCLIWebSearch()}, nil)
		catalog := buildForkCLICatalog(turnEnvironment{Tools: tools, ProviderTools: providers}, nil)
		require.Empty(t, catalog.Entries)
		projection := catalog.project()
		require.Empty(t, projection.Tools)
		require.Empty(t, projection.ProviderTools)
		require.Empty(t, projection.definitions())
	})

	t.Run("OnlyUnavailable", func(t *testing.T) {
		t.Parallel()

		catalog := buildForkCLICatalog(turnEnvironment{
			Tools:         []fantasy.AgentTool{forkCLITool(chattool.FindToolsName)},
			ProviderTools: []chatloop.ProviderTool{forkCLIWebSearch()},
		}, nil)
		require.Len(t, catalog.Entries, 2)
		require.Empty(t, catalog.project().definitions())
	})

	t.Run("ComputerUse", func(t *testing.T) {
		t.Parallel()

		projection := buildForkCLICatalog(turnEnvironment{ProviderTools: []chatloop.ProviderTool{forkCLIComputer()}}, nil).project()
		require.Empty(t, projection.Tools)
		require.Equal(t, []string{"computer"}, forkCLIDefinitionNames(projection.definitions()))
	})
}

// requireForkCLIProjection checks the catalog of a real turn against what the
// model is offered today, and its projection against both definition paths.
// sources is nil when the turn has no inline or internal MCP server.
func requireForkCLIProjection(t *testing.T, env turnEnvironment, sources map[uuid.UUID]forkCLISource) {
	t.Helper()

	// The catalog is inert: compaction still gets the current definitions.
	current := chatloop.BuildToolDefinitions(env.Tools, env.ActiveTools, env.ProviderTools)
	require.NotNil(t, env.Compaction)
	require.Equal(t, current, env.Compaction.Options.ToolDefinitions)

	// The catalog lists what the model is offered now, plus deferred tools
	// that reach the model through find_tools.
	var offered []string
	add := func(name string) {
		if !slices.Contains(offered, name) {
			offered = append(offered, name)
		}
	}
	for _, name := range forkCLIDefinitionNames(current) {
		add(name)
	}
	for _, tool := range env.Tools {
		if name := tool.Info().Name; env.AllowInactiveTools[name] {
			add(name)
		}
	}
	catalog := buildForkCLICatalog(env, sources)
	require.Equal(t, forkCLIToolContractVersion, catalog.Version)
	require.ElementsMatch(t, offered, forkCLIEntryNames(catalog))
	requireForkCLIClassification(t, env, sources)

	var hasShell, hasCLI, hasAttach bool
	var computer []string
	for _, entry := range catalog.Entries {
		if entry.Source == forkCLISourceBuiltin {
			_, ok := forkCLIBuiltinDispositions[entry.Name]
			require.True(t, ok, "builtin %q has no Bash CLI disposition", entry.Name)
		}
		switch {
		case entry.Name == "inline__echo" && sources != nil:
			require.Equal(t, forkCLISourceMCPInline, entry.Source)
		case entry.Name == "workspace__echo":
			require.Equal(t, "mcp_workspace:workspace/workspace__echo", entry.ID)
		case entry.Provider != nil && entry.Provider.Runner == nil:
			require.Equal(t, forkCLIUnavailable, entry.Disposition, entry.Name)
		}
		// A remote MCP ID uses the name the server listed, not the
		// model-facing name.
		if _, ok := entry.Tool.(mcpclient.MCPToolIdentifier); ok {
			original, ok := forkCLIUnwrapTool(entry.Tool).(interface{ ForkOriginalName() string })
			require.True(t, ok, entry.Name)
			require.Equal(t, string(entry.Source)+":"+entry.ServerID.String()+"/"+original.ForkOriginalName(), entry.ID)
		}
		switch entry.Disposition {
		case forkCLIShell:
			hasShell = true
		case forkCLIWorkspaceCLI, forkCLIStandaloneCLI:
			hasCLI = true
		case forkCLINative:
			hasAttach = true
		case forkCLIComputerAction:
			computer = append(computer, entry.Provider.Definition.GetName())
		}
	}
	var want []string
	if hasShell || hasCLI {
		want = append(want, forkCLIBashToolName)
	}
	if hasAttach {
		want = append(want, "attach_file")
	}
	want = append(want, computer...)

	projection := catalog.project()
	definitions := projection.definitions()
	require.Equal(t, want, forkCLIDefinitionNames(definitions))
	require.Equal(t, definitions, chatloop.BuildToolDefinitions(projection.Tools, nil, projection.ProviderTools))
	if hasShell || hasCLI {
		bash := projection.Tools[0].Info()
		require.Equal(t, []string{"command", "description"}, bash.Required)
		require.Equal(t, !hasShell, strings.Contains(bash.Description, "no shell"))
	}
}

// TestForkCLIProjectionWire proves that the chat loop sends the projection's
// definitions, which compaction uses too, and how they serialize.
func TestForkCLIProjectionWire(t *testing.T) {
	t.Parallel()

	// A same-named MCP tool must not leak into the projection.
	tools := []fantasy.AgentTool{
		forkCLITool("execute"), forkCLITool("attach_file"), forkCLITool(chattool.FindToolsName),
		forkCLIMCPTool(forkCLIBashToolName, uuid.New()),
	}
	allowed, _, _ := customAgentToolPolicy{Tools: []string{"execute"}, MCPMode: string(workspacesdk.AgentDefinitionMCPNone)}.filter(tools, nil, nil, nil)
	for _, tt := range []struct {
		name  string
		tools []fantasy.AgentTool
		want  []string
	}{
		{name: "Attach", tools: tools, want: []string{"bash", "attach_file"}},
		{name: "AttachDenied", tools: allowed, want: []string{"bash"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			projection := buildForkCLICatalog(turnEnvironment{
				Tools:         tt.tools,
				ProviderTools: []chatloop.ProviderTool{forkCLIWebSearch()},
			}, nil).project()
			require.Equal(t, tt.want, forkCLIDefinitionNames(projection.definitions()))
			messages := []fantasy.Message{{Role: fantasy.MessageRoleUser, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "hi"}}}}

			var sent []fantasy.Tool
			_, err := chatloop.GenerateAssistant(context.Background(), chatloop.GenerateAssistantOptions{
				Model: &chattest.FakeModel{ProviderName: "fake", ModelName: "fake", StreamFn: func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
					sent = call.Tools
					return func(yield func(fantasy.StreamPart) bool) {
						yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
					}, nil
				}},
				Messages:      messages,
				Tools:         projection.Tools,
				ActiveTools:   projection.ActiveTools,
				ProviderTools: projection.ProviderTools,
			})
			require.NoError(t, err)
			require.Equal(t, projection.definitions(), sent)

			bodies := make(chan []byte, 1)
			url := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
				bodies <- req.RawBody
				return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("ok")...)
			})
			provider, err := fantasyopenai.New(fantasyopenai.WithBaseURL(url), fantasyopenai.WithAPIKey("test"))
			require.NoError(t, err)
			model, err := provider.LanguageModel(context.Background(), "gpt-4o-mini")
			require.NoError(t, err)
			_, err = chatloop.GenerateAssistant(context.Background(), chatloop.GenerateAssistantOptions{
				Model:         model,
				Messages:      messages,
				Tools:         projection.Tools,
				ActiveTools:   projection.ActiveTools,
				ProviderTools: projection.ProviderTools,
			})
			require.NoError(t, err)

			var body struct {
				Tools []struct {
					Type     string `json:"type"`
					Function struct {
						Name       string `json:"name"`
						Parameters struct {
							Properties map[string]struct {
								Type string `json:"type"`
							} `json:"properties"`
							Required []string `json:"required"`
						} `json:"parameters"`
					} `json:"function"`
				} `json:"tools"`
			}
			require.NoError(t, json.Unmarshal(<-bodies, &body))
			var names []string
			for _, tool := range body.Tools {
				require.Equal(t, "function", tool.Type)
				names = append(names, tool.Function.Name)
			}
			require.Equal(t, tt.want, names)
			bash := body.Tools[0].Function
			require.Equal(t, []string{"command", "description"}, bash.Parameters.Required)
			require.Len(t, bash.Parameters.Properties, 3)
			require.Equal(t, "string", bash.Parameters.Properties["command"].Type)
			require.Equal(t, "string", bash.Parameters.Properties["description"].Type)
			require.Equal(t, "integer", bash.Parameters.Properties["async_after_ms"].Type)
		})
	}
}

// TestForkCLICatalogTurnStates builds real turns of workflow steps and of
// detached and stopped workspaces, and checks that the catalog keeps the
// tools, dispositions and restrictions of each turn.
func TestForkCLICatalogTurnStates(t *testing.T) {
	t.Parallel()

	turn := func(t *testing.T, server *Server, db database.Store, chatID uuid.UUID) (turnEnvironment, map[string]forkCLICatalogEntry) {
		t.Helper()
		ctx := chatdTestContext(t)
		chat, err := db.GetChatByID(ctx, chatID)
		require.NoError(t, err)
		messages, err := db.GetChatMessagesByChatID(ctx, database.GetChatMessagesByChatIDParams{ChatID: chatID})
		require.NoError(t, err)
		env, err := server.buildTurnEnvironment(ctx, generationPrepareInput{Chat: chat, Messages: messages})
		require.NoError(t, err)
		t.Cleanup(env.Close)
		requireForkCLIProjection(t, env, nil)
		entries := forkCLIEntriesByName(buildForkCLICatalog(env, nil))
		return env, entries
	}
	requireBash := func(t *testing.T, env turnEnvironment, restricted bool) {
		t.Helper()
		projection := buildForkCLICatalog(env, nil).project()
		require.Equal(t, forkCLIBashToolName, projection.Tools[0].Info().Name)
		require.Equal(t, restricted, strings.Contains(projection.Tools[0].Info().Description, "no shell"))
	}
	noWorkspaceMCP := func(t *testing.T, entries map[string]forkCLICatalogEntry) {
		t.Helper()
		for name, entry := range entries {
			require.NotEqual(t, forkCLISourceWorkspaceMCP, entry.Source, name)
		}
	}
	workflowTools := []string{"run_workflow", "await_workflow", "list_workflows"}

	t.Run("Workflow", func(t *testing.T) {
		t.Parallel()
		db, ps := dbtestutil.NewDB(t)
		server := newInternalTestServer(t, db, ps,
			withInternalTestServerExperiments(codersdk.Experiments{codersdk.ExperimentForkWorkflows}),
			withInternalTestServerTransportFactory(&aibridgeTestFactory{}))
		user, org, model := seedInternalChatDeps(t, db)
		ctx := chatdTestContext(t)
		root, err := server.CreateChat(ctx, CreateOptions{
			OrganizationID:     org.ID,
			OwnerID:            user.ID,
			Title:              "workflow root",
			ModelConfigID:      model.ID,
			InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("hello")},
		})
		require.NoError(t, err)

		// The root starts and awaits runs, outside any script.
		_, rootEntries := turn(t, server, db, root.ID)
		for _, name := range workflowTools {
			require.Equal(t, forkCLIStandaloneCLI, rootEntries[name].Disposition, name)
		}
		require.NotContains(t, rootEntries, workflowReportToolName)

		runID := uuid.New()
		for i, stepType := range []string{subagentTypeGeneral, subagentTypeExplore} {
			step, _, err := createWorkflowStepChat(ctx, server, root, model.ID, runID,
				workflowStepID(runID, "k", i), stepSpec{Prompt: "inspect the repo", Type: stepType})
			require.NoError(t, err)
			env, entries := turn(t, server, db, step.ID)

			// workflow_report ends the step, so it stays a standalone
			// builtin even though the step chat stores it as a dynamic tool.
			report := entries[workflowReportToolName]
			require.Equal(t, "builtin:"+workflowReportToolName, report.ID, stepType)
			require.Equal(t, forkCLIStandaloneCLI, report.Disposition, stepType)
			require.Contains(t, env.StopAfterTools, workflowReportToolName, stepType)
			for _, name := range workflowTools {
				require.NotContains(t, entries, name, stepType)
			}
			for name, entry := range entries {
				require.NotEqual(t, forkCLISourceDynamic, entry.Source, name)
			}
			if stepType == subagentTypeExplore {
				require.ElementsMatch(t, []string{"read_file", chattool.ExecuteToolName, "process_output", workflowReportToolName},
					slices.Collect(maps.Keys(entries)))
			}
			requireBash(t, env, false)
		}
	})

	t.Run("Detached", func(t *testing.T) {
		t.Parallel()
		db, ps := dbtestutil.NewDB(t)
		server := newInternalTestServer(t, db, ps, withInternalTestServerTransportFactory(&aibridgeTestFactory{}))
		user, org, model := seedInternalChatDeps(t, db)
		ctx := chatdTestContext(t)
		create := func(parent uuid.NullUUID, mode database.NullChatMode) uuid.UUID {
			created, err := chatstate.CreateChat(ctx, db, ps, chatstate.CreateChatInput{
				OrganizationID: org.ID, OwnerID: user.ID, ParentChatID: parent, RootChatID: parent, Mode: mode,
				LastModelConfigID: model.ID, Title: "detached", ClientType: database.ChatClientTypeApi,
				InitialMessages: []chatstate.Message{{Role: database.ChatMessageRoleUser, Content: mustMarshalText(t, "hello"), Visibility: database.ChatMessageVisibilityBoth, ModelConfigID: uuid.NullUUID{UUID: model.ID, Valid: true}, CreatedBy: uuid.NullUUID{UUID: user.ID, Valid: true}, ContentVersion: chatprompt.CurrentContentVersion}},
			})
			require.NoError(t, err)
			require.False(t, created.Chat.WorkspaceID.Valid)
			return created.Chat.ID
		}
		root := create(uuid.NullUUID{}, database.NullChatMode{})
		parent := uuid.NullUUID{UUID: root, Valid: true}

		// A detached root can still create and start a workspace.
		env, entries := turn(t, server, db, root)
		for _, name := range []string{"create_workspace", "start_workspace"} {
			require.Equal(t, forkCLIStandaloneCLI, entries[name].Disposition, name)
		}
		require.Equal(t, forkCLIWorkspaceCLI, entries["list_templates"].Disposition)
		require.Equal(t, forkCLIShell, entries[chattool.ExecuteToolName].Disposition)
		noWorkspaceMCP(t, entries)
		requireBash(t, env, false)

		// A delegated chat cannot, and Explore keeps its allowlist.
		env, entries = turn(t, server, db, create(parent, database.NullChatMode{}))
		for _, name := range []string{"create_workspace", "start_workspace", "list_templates"} {
			require.NotContains(t, entries, name)
		}
		noWorkspaceMCP(t, entries)
		requireBash(t, env, false)

		env, entries = turn(t, server, db, create(parent, database.NullChatMode{ChatMode: database.ChatModeExplore, Valid: true}))
		require.ElementsMatch(t, []string{"read_file", chattool.ExecuteToolName, "process_output"}, slices.Collect(maps.Keys(entries)))
		requireBash(t, env, false)
	})

	t.Run("StoppedWorkspace", func(t *testing.T) {
		t.Parallel()
		f := newAgentDefinitionsFixture(t,
			codersdk.Experiments{codersdk.ExperimentForkAgentDefinitions},
			func(database.ChatModelConfig) map[string]string {
				return map[string]string{
					"reader":    agentDefinitionMarkdown("name: reader\nreadonly: true", "Read only."),
					"no-writes": agentDefinitionMarkdown("name: no-writes\ndisallowed_tools: [write_file]", "No writes."),
				}
			},
			withInternalTestServerTransportFactory(&aibridgeTestFactory{}))
		reader, err := f.spawn(t, spawnAgentArgs{Type: "reader"})
		require.NoError(t, err)
		noWrites, err := f.spawn(t, spawnAgentArgs{Type: "no-writes"})
		require.NoError(t, err)
		explore, err := f.spawn(t, spawnAgentArgs{Type: subagentTypeExplore})
		require.NoError(t, err)

		ctx := chatdTestContext(t)
		// A root that pinned a workspace MCP server before the stop.
		mcpBody, err := protojson.Marshal(&agentproto.MCPServerBody{ServerName: "workspace", Tools: []*agentproto.MCPTool{{Name: "echo"}}})
		require.NoError(t, err)
		seedAgentContext(ctx, t, f.db, f.root.AgentID.UUID, "workspace", []byte("workspace"),
			database.WorkspaceAgentContextBodyKindMcpServer, mcpBody)
		mcpRoot, err := f.server.CreateChat(ctx, CreateOptions{
			OrganizationID:     f.root.OrganizationID,
			OwnerID:            f.root.OwnerID,
			WorkspaceID:        f.root.WorkspaceID,
			BuildID:            f.root.BuildID,
			AgentID:            f.root.AgentID,
			Title:              "mcp root",
			ModelConfigID:      f.root.LastModelConfigID,
			InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("hello")},
		})
		require.NoError(t, err)

		workspace, err := f.db.GetWorkspaceByID(ctx, f.root.WorkspaceID.UUID)
		require.NoError(t, err)
		dbfake.WorkspaceBuild(t, f.db, workspace.WorkspaceTable()).
			Seed(database.WorkspaceBuild{BuildNumber: 2, Transition: database.WorkspaceTransitionStop}).
			Do()

		// The stopped root keeps its tools and can start the workspace.
		env, entries := turn(t, f.server, f.db, f.root.ID)
		require.Equal(t, forkCLIStandaloneCLI, entries["start_workspace"].Disposition)
		require.Equal(t, forkCLIShell, entries[chattool.ExecuteToolName].Disposition)
		requireBash(t, env, false)

		env, entries = turn(t, f.server, f.db, mcpRoot.ID)
		// The pinned server stays deferred: the catalog lists it without a
		// find_tools activation.
		require.Equal(t, forkCLIWorkspaceCLI, entries["workspace__echo"].Disposition)
		require.True(t, env.AllowInactiveTools["workspace__echo"])
		require.NotEmpty(t, env.ActiveTools)
		require.NotContains(t, env.ActiveTools, "workspace__echo")
		requireBash(t, env, false)

		// A read-only child has no shell, so bash runs only coder tool.
		env, entries = turn(t, f.server, f.db, reader.ID)
		require.Equal(t, []string{"read_file"}, slices.Collect(maps.Keys(entries)))
		require.Equal(t, forkCLIWorkspaceCLI, entries["read_file"].Disposition)
		requireBash(t, env, true)

		env, entries = turn(t, f.server, f.db, noWrites.ID)
		require.NotContains(t, entries, "write_file")
		require.Equal(t, forkCLIWorkspaceCLI, entries["edit_files"].Disposition)
		requireBash(t, env, false)

		env, entries = turn(t, f.server, f.db, explore.ID)
		require.ElementsMatch(t, []string{"read_file", chattool.ExecuteToolName, "process_output"}, slices.Collect(maps.Keys(entries)))
		requireBash(t, env, false)
	})
}
