package chatd

import (
	"context"
	"slices"

	"charm.land/fantasy"
	"github.com/google/uuid"

	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatd/mcpclient"
)

// The Bash CLI (#717) splits a turn's toolset in two. The catalog is the
// policy-filtered execution registry: every tool the turn may dispatch, with
// a stable identity and how the CLI reaches it. The projection is what the
// model sees: bash, attach_file and the computer tool. Nothing calls either
// yet; #729 switches real chats over.

// forkCLIToolContractVersion versions catalog identities, dispositions and
// the projected schema. The `coder tool` wire contract uses the same string.
const forkCLIToolContractVersion = "coder-tool/v1"

const forkCLIBashToolName = "bash"

type forkCLISource string

const (
	forkCLISourceBuiltin      forkCLISource = "builtin"
	forkCLISourceMCP          forkCLISource = "mcp"
	forkCLISourceMCPInline    forkCLISource = "mcp_inline"
	forkCLISourceMCPInternal  forkCLISource = "mcp_internal"
	forkCLISourceWorkspaceMCP forkCLISource = "mcp_workspace"
	forkCLISourceDynamic      forkCLISource = "dynamic"
	forkCLISourceProvider     forkCLISource = "provider"
)

type forkCLIDisposition string

const (
	// forkCLINative tools stay model-facing and are also CLI commands.
	forkCLINative forkCLIDisposition = "native"
	// forkCLIShell is the tool bash itself runs on.
	forkCLIShell forkCLIDisposition = "shell"
	// forkCLIWorkspaceCLI tools run as `coder tool` commands inside bash.
	forkCLIWorkspaceCLI forkCLIDisposition = "workspace_cli"
	// forkCLIStandaloneCLI tools change the turn's control flow or binding,
	// so they must be the only foreground command of a bash call.
	forkCLIStandaloneCLI forkCLIDisposition = "standalone_cli"
	// forkCLIComputerAction is the provider computer tool, which stays a
	// provider tool.
	forkCLIComputerAction forkCLIDisposition = "computer_action"
	// forkCLIUnavailable tools are neither projected nor CLI commands.
	forkCLIUnavailable forkCLIDisposition = "unavailable"
)

// forkCLIBuiltinDispositions classifies every builtin in
// forkToolDeclarations. A builtin that is not listed is unavailable, so a
// new builtin reaches the CLI only by an explicit decision here. A tool
// that acts beyond this chat and its workspace, for example on the owner's
// other chats, automations or project memory, is standalone: a script must
// not run it as a side effect (#717 item 4).
var forkCLIBuiltinDispositions = map[string]forkCLIDisposition{
	chattool.ExecuteToolName: forkCLIShell,
	"attach_file":            forkCLINative,
	// The CLI lists deferred tools itself, so the model never searches.
	chattool.FindToolsName: forkCLIUnavailable,
	// This chat and its workspace.
	"read_file":                  forkCLIWorkspaceCLI,
	"write_file":                 forkCLIWorkspaceCLI,
	"edit_files":                 forkCLIWorkspaceCLI,
	"process_output":             forkCLIWorkspaceCLI,
	"process_list":               forkCLIWorkspaceCLI,
	"process_signal":             forkCLIWorkspaceCLI,
	"list_templates":             forkCLIWorkspaceCLI,
	"read_template":              forkCLIWorkspaceCLI,
	chattool.OpenPreviewToolName: forkCLIWorkspaceCLI,
	"read_skill":                 forkCLIWorkspaceCLI,
	"read_skill_file":            forkCLIWorkspaceCLI,
	"todo_write":                 forkCLIWorkspaceCLI,
	"todo_read":                  forkCLIWorkspaceCLI,
	viewImageToolName:            forkCLIWorkspaceCLI,
	saveChatFileToolName:         forkCLIWorkspaceCLI,
	chatNotesToolName:            forkCLIWorkspaceCLI,
	chatHistoryToolName:          forkCLIWorkspaceCLI,
	listSubagentModelsToolName:   forkCLIWorkspaceCLI,
	// Control flow: these pause, end or redirect the turn.
	askUserQuestionToolName: forkCLIStandaloneCLI,
	"propose_plan":          forkCLIStandaloneCLI,
	"new_context":           forkCLIStandaloneCLI,
	"advisor":               forkCLIStandaloneCLI,
	"wait_agent":            forkCLIStandaloneCLI,
	"acp_wait_agent":        forkCLIStandaloneCLI,
	"wait_for_events":       forkCLIStandaloneCLI,
	"await_workflow":        forkCLIStandaloneCLI,
	workflowReportToolName:  forkCLIStandaloneCLI,
	// Workspace lifecycle: these change the turn's binding.
	"create_workspace": forkCLIStandaloneCLI,
	"start_workspace":  forkCLIStandaloneCLI,
	"stop_workspace":   forkCLIStandaloneCLI,
	// Beyond this chat: other chats, the owner's automations and
	// notifications, and project memory.
	spawnAgentToolName:                 forkCLIStandaloneCLI,
	taskToolName:                       forkCLIStandaloneCLI,
	messageAgentToolName:               forkCLIStandaloneCLI,
	"interrupt_agent":                  forkCLIStandaloneCLI,
	"archive_agent":                    forkCLIStandaloneCLI,
	"list_agents":                      forkCLIStandaloneCLI,
	"acp_spawn_agent":                  forkCLIStandaloneCLI,
	"acp_message_agent":                forkCLIStandaloneCLI,
	"acp_interrupt_agent":              forkCLIStandaloneCLI,
	"manage_automations":               forkCLIStandaloneCLI,
	"schedule_wakeup":                  forkCLIStandaloneCLI,
	"notify_user":                      forkCLIStandaloneCLI,
	"message_family_chat":              forkCLIStandaloneCLI,
	"list_family_chats":                forkCLIStandaloneCLI,
	"search_chats":                     forkCLIStandaloneCLI,
	"read_chat_transcript":             forkCLIStandaloneCLI,
	recallToolName:                     forkCLIStandaloneCLI,
	"run_workflow":                     forkCLIStandaloneCLI,
	"list_workflows":                   forkCLIStandaloneCLI,
	listWorkspacesToolName:             forkCLIStandaloneCLI,
	requestWorkspaceToolName:           forkCLIStandaloneCLI,
	chattool.ReadMemoryToolName:        forkCLIStandaloneCLI,
	chattool.SaveMemoryToolName:        forkCLIStandaloneCLI,
	chattool.EditMemoryToolName:        forkCLIStandaloneCLI,
	chattool.DeleteMemoryToolName:      forkCLIStandaloneCLI,
	chattool.ConsolidateMemoryToolName: forkCLIStandaloneCLI,
	// Provider tools: a function tool of these names is not a builtin.
	"computer":   forkCLIUnavailable,
	"web_search": forkCLIUnavailable,
}

type forkCLICatalogEntry struct {
	// ID is stable across turns for the same tool of the same source. It
	// is empty, and the tool unavailable, when the source gives the tool no
	// stable identity.
	ID string
	// Name is the model-facing name in the current registry.
	Name   string
	Source forkCLISource
	// ServerID is the MCP server config ID. It is zero for other sources.
	ServerID uuid.UUID
	// Server is the workspace MCP server name.
	Server      string
	Disposition forkCLIDisposition
	// Deferred tools are dispatchable but inactive until find_tools
	// activates them. The CLI lists them like any other command.
	Deferred bool
	// Tool is the execution instance. It is nil for provider tools.
	Tool     fantasy.AgentTool
	Provider *chatloop.ProviderTool
}

type forkCLICatalog struct {
	Version string
	Entries []forkCLICatalogEntry
}

// buildForkCLICatalog lists every tool env can dispatch. mcpSources names
// the source of inline and internal MCP server IDs; other IDs are org
// configs. A later tool with the same name replaces an earlier one, and a
// provider runner replaces a function tool, as in chatloop dispatch. A
// provider tool without a runner never replaces a function tool.
func buildForkCLICatalog(env turnEnvironment, mcpSources map[uuid.UUID]forkCLISource) forkCLICatalog {
	catalog := forkCLICatalog{Version: forkCLIToolContractVersion}
	index := make(map[string]int)
	add := func(entry forkCLICatalogEntry) {
		if i, ok := index[entry.Name]; ok {
			catalog.Entries[i] = entry
			return
		}
		index[entry.Name] = len(catalog.Entries)
		catalog.Entries = append(catalog.Entries, entry)
	}
	for _, tool := range env.Tools {
		name := tool.Info().Name
		// An empty active list makes every tool active, as in chatloop.
		active := len(env.ActiveTools) == 0 || slices.Contains(env.ActiveTools, name)
		deferred := !active && env.AllowInactiveTools[name]
		if !active && !deferred {
			continue
		}
		entry := forkCLICatalogEntry{Name: name, Source: forkCLISourceBuiltin, Deferred: deferred, Tool: tool}
		server, isWorkspaceMCP := forkCLIUnwrapTool(tool).(interface {
			ServerName() string
			ForkRoutingName() string
		})
		switch mcp, isMCP := tool.(mcpclient.MCPToolIdentifier); {
		case isMCP:
			entry.ServerID = mcp.MCPServerConfigID()
			entry.Source = forkCLISourceMCP
			if source, ok := mcpSources[entry.ServerID]; ok {
				entry.Source = source
			}
			// The model-facing name carries the server slug and is sanitized
			// and truncated, so the ID uses the name the server listed.
			if original, ok := forkCLIUnwrapTool(tool).(interface{ ForkOriginalName() string }); ok && original.ForkOriginalName() != "" {
				entry.ID = string(entry.Source) + ":" + entry.ServerID.String() + "/" + original.ForkOriginalName()
			}
		case isWorkspaceMCP:
			entry.Server = server.ServerName()
			entry.Source = forkCLISourceWorkspaceMCP
			// The model-facing name of a workspace MCP tool can change with
			// the inventory, so the ID uses the routing name.
			entry.ID = string(entry.Source) + ":" + entry.Server + "/" + server.ForkRoutingName()
		case env.DynamicToolNames[name]:
			entry.Source = forkCLISourceDynamic
			entry.ID = string(entry.Source) + ":" + name
		default:
			entry.ID = string(entry.Source) + ":" + name
		}
		entry.Disposition = forkCLIDispositionOf(env, entry)
		add(entry)
	}
	for i := range env.ProviderTools {
		provider := &env.ProviderTools[i]
		entry := forkCLICatalogEntry{
			Name:        provider.Definition.GetName(),
			Source:      forkCLISourceProvider,
			Disposition: forkCLIUnavailable,
			Provider:    provider,
		}
		if provider.Runner != nil {
			entry.Name = provider.Runner.Info().Name
			entry.Disposition = forkCLIComputerAction
		} else if _, ok := index[entry.Name]; ok {
			// Dispatch skips a provider tool without a runner, so a function
			// tool of the same name stays callable.
			continue
		}
		entry.ID = string(entry.Source) + ":" + entry.Name
		add(entry)
	}
	return catalog
}

func forkCLIDispositionOf(env turnEnvironment, entry forkCLICatalogEntry) forkCLIDisposition {
	switch {
	case entry.ID == "":
		return forkCLIUnavailable
	case entry.Source == forkCLISourceDynamic:
		return forkCLIStandaloneCLI
	case entry.Source != forkCLISourceBuiltin:
		return forkCLIWorkspaceCLI
	}
	disposition, ok := forkCLIBuiltinDispositions[entry.Name]
	if !ok {
		return forkCLIUnavailable
	}
	// A turn can make a workspace tool end the turn or run alone.
	_, stopsTurn := env.StopAfterTools[entry.Name]
	if disposition == forkCLIWorkspaceCLI && (stopsTurn || env.ExclusiveToolNames[entry.Name]) {
		return forkCLIStandaloneCLI
	}
	return disposition
}

// forkCLIUnwrapTool returns the tool a secret answer wrapper hides, so the
// catalog sees the source's own methods.
func forkCLIUnwrapTool(tool fantasy.AgentTool) fantasy.AgentTool {
	switch wrapped := tool.(type) {
	case secretAnswerTool:
		return wrapped.AgentTool
	case secretAnswerMCPTool:
		return wrapped.AgentTool
	case forkModelMediaTool:
		return forkCLIUnwrapTool(wrapped.AgentTool)
	default:
		return tool
	}
}

type forkCLIProjection struct {
	Tools         []fantasy.AgentTool
	ActiveTools   []string
	ProviderTools []chatloop.ProviderTool
}

// project returns the model-facing toolset of the catalog. It is empty when
// the catalog has nothing the model can reach.
func (c forkCLICatalog) project() forkCLIProjection {
	var (
		projection        forkCLIProjection
		hasShell, hasCLI  bool
		attach            fantasy.AgentTool
		computerProviders []chatloop.ProviderTool
	)
	for _, entry := range c.Entries {
		switch entry.Disposition {
		case forkCLIShell:
			hasShell = true
		case forkCLIWorkspaceCLI, forkCLIStandaloneCLI:
			hasCLI = true
		case forkCLINative:
			attach = entry.Tool
		case forkCLIComputerAction:
			computerProviders = append(computerProviders, *entry.Provider)
		}
	}
	if hasShell || hasCLI {
		projection.Tools = append(projection.Tools, &forkCLIBashTool{restricted: !hasShell})
	}
	if attach != nil {
		projection.Tools = append(projection.Tools, attach)
	}
	for _, tool := range projection.Tools {
		projection.ActiveTools = append(projection.ActiveTools, tool.Info().Name)
	}
	projection.ProviderTools = computerProviders
	return projection
}

func (p forkCLIProjection) definitions() []fantasy.Tool {
	return chatloop.BuildToolDefinitions(p.Tools, p.ActiveTools, p.ProviderTools)
}

// forkCLIBashTool is the projected bash tool. It cannot run until the CLI
// runtime lands, so a call returns an error instead of reaching a shell.
type forkCLIBashTool struct {
	// restricted is set when the turn has no shell, so bash may only run
	// `coder tool` commands.
	restricted bool
	// noBridge names the platform of a workspace agent without the tool
	// bridge, where `coder tool` does not work inside a script.
	noBridge string
	opts     fantasy.ProviderOptions
}

func (t *forkCLIBashTool) Info() fantasy.ToolInfo {
	description := "Run a bash command in the workspace. Run `coder tool list` to see the other tools, " +
		"`coder tool <name> --help` for a tool's input, and `coder tool <name> [flags]` to call one."
	if t.restricted {
		description = "Run coder tool commands. This turn has no shell, so only `coder tool` commands run. " +
			"Run `coder tool list` to see the tools, `coder tool <name> --help` for a tool's input, " +
			"and `coder tool <name> [flags]` to call one."
	} else if t.noBridge != "" {
		description += " `coder tool` does not work inside a script on this " + t.noBridge +
			" agent, so run one `coder tool` command per bash call."
	}
	return fantasy.ToolInfo{
		Name:        forkCLIBashToolName,
		Description: description,
		Parameters: map[string]any{
			"command": map[string]any{
				"type":        "string",
				"description": "The command to run.",
			},
			"description": map[string]any{
				"type":        "string",
				"description": "What the command does, in a few words.",
			},
			"async_after_ms": map[string]any{
				"type":        "integer",
				"minimum":     0,
				"description": "Return a process ID if the command runs longer than this many milliseconds.",
			},
		},
		Required: []string{"command", "description"},
	}
}

func (*forkCLIBashTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	if step, ok := ctx.Value(forkCLIScriptStepKey{}).(*forkCLIScriptStep); ok {
		return step.run(ctx, call), nil
	}
	return fantasy.NewTextErrorResponse("bash is not available in this chat yet"), nil
}

func (t *forkCLIBashTool) ProviderOptions() fantasy.ProviderOptions {
	return t.opts
}

func (t *forkCLIBashTool) SetProviderOptions(opts fantasy.ProviderOptions) {
	t.opts = opts
}
