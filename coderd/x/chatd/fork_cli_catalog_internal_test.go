package chatd

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"charm.land/fantasy"
	fantasyopenai "charm.land/fantasy/providers/openai"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatd/mcpclient"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

type forkCLITestTool struct {
	dynamicTool
	configID uuid.UUID
}

func (t *forkCLITestTool) MCPServerConfigID() uuid.UUID { return t.configID }

type forkCLITestWorkspaceTool struct {
	dynamicTool
	server string
}

func (t *forkCLITestWorkspaceTool) ServerName() string { return t.server }

func forkCLITool(name string) fantasy.AgentTool {
	return &dynamicTool{name: name, description: name}
}

func forkCLIMCPTool(name string, configID uuid.UUID) fantasy.AgentTool {
	return &forkCLITestTool{dynamicTool: dynamicTool{name: name}, configID: configID}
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
			{"mcp:" + orgID.String() + "/org__echo", forkCLISourceMCP, forkCLIWorkspaceCLI, false},
			{"mcp_inline:" + inlineID.String() + "/inline__echo", forkCLISourceMCPInline, forkCLIWorkspaceCLI, false},
			{"mcp_internal:" + internalID.String() + "/internal__echo", forkCLISourceMCPInternal, forkCLIWorkspaceCLI, false},
			{"mcp:" + orgID.String() + "/org__deferred", forkCLISourceMCP, forkCLIWorkspaceCLI, true},
			{"mcp_workspace:workspace/workspace__echo", forkCLISourceWorkspaceMCP, forkCLIWorkspaceCLI, false},
			{"mcp:" + orgID.String() + "/org__secret", forkCLISourceMCP, forkCLIWorkspaceCLI, false},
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

		catalog := buildForkCLICatalog(turnEnvironment{Tools: []fantasy.AgentTool{forkCLITool("read_file"), forkCLITool("attach_file")}}, nil)
		require.Equal(t, []string{"read_file", "attach_file"}, forkCLIEntryNames(catalog))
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
func requireForkCLIProjection(t *testing.T, env turnEnvironment, sources map[uuid.UUID]forkCLISource, offered []string) {
	t.Helper()

	// The catalog is inert: compaction still gets the current definitions.
	require.Equal(t, chatloop.BuildToolDefinitions(env.Tools, env.ActiveTools, env.ProviderTools), env.Compaction.Options.ToolDefinitions)
	catalog := buildForkCLICatalog(env, sources)
	require.ElementsMatch(t, offered, forkCLIEntryNames(catalog))
	entries := forkCLIEntriesByName(catalog)
	if entry, ok := entries["inline__echo"]; ok {
		require.Equal(t, forkCLISourceMCPInline, entry.Source)
	}
	if entry, ok := entries["workspace__echo"]; ok {
		require.Equal(t, "mcp_workspace:workspace/workspace__echo", entry.ID)
	}
	if entry, ok := entries["web_search"]; ok {
		require.Equal(t, forkCLIUnavailable, entry.Disposition)
	}
	want := []string{forkCLIBashToolName}
	if entries["attach_file"].Disposition == forkCLINative {
		want = append(want, "attach_file")
	}
	projection := catalog.project()
	require.Equal(t, want, forkCLIDefinitionNames(projection.definitions()))
	require.Equal(t, projection.definitions(), chatloop.BuildToolDefinitions(projection.Tools, nil, projection.ProviderTools))
}

// TestForkCLIProjectionWire proves that the chat loop sends the projection's
// definitions, which compaction uses too, and how they serialize.
func TestForkCLIProjectionWire(t *testing.T) {
	t.Parallel()

	projection := buildForkCLICatalog(turnEnvironment{
		Tools:         []fantasy.AgentTool{forkCLITool("execute"), forkCLITool("attach_file"), forkCLITool(chattool.FindToolsName)},
		ProviderTools: []chatloop.ProviderTool{forkCLIWebSearch()},
	}, nil).project()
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
	require.Len(t, body.Tools, 2)
	bash, attach := body.Tools[0].Function, body.Tools[1].Function
	require.Equal(t, "bash", bash.Name)
	require.Equal(t, "attach_file", attach.Name)
	require.Equal(t, []string{"command", "description"}, bash.Parameters.Required)
	require.Equal(t, "string", bash.Parameters.Properties["command"].Type)
	require.Equal(t, "string", bash.Parameters.Properties["description"].Type)
	require.Equal(t, "integer", bash.Parameters.Properties["async_after_ms"].Type)
}
