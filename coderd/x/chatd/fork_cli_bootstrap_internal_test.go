package chatd

import (
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// forkCLITestAdmitBootstrap decides command with admitForeground and with
// admitShell, and checks that both give the same bootstrap decision.
func forkCLITestAdmitBootstrap(t *testing.T, snap *forkCLISnapshot, shell forkCLIShellState, command string, async *int64) forkCLIForegroundDecision {
	t.Helper()
	input := forkCLIShellInput{Command: command, Description: "test", AsyncAfterMS: async}
	decision := snap.admitForeground(shell, input)
	require.Equal(t, decision, snap.admitShell(shell, input))
	return decision
}

func requireForkCLIBootstrap(t *testing.T, decision forkCLIForegroundDecision, tool, input string) {
	t.Helper()
	require.Nil(t, decision.Refusal)
	require.Equal(t, forkCLIForegroundBootstrap, decision.Kind)
	require.Equal(t, forkCLIControlServer, decision.Route)
	require.Equal(t, "builtin:"+tool, decision.Entry.ID)
	require.JSONEq(t, input, string(decision.Input))
}

// TestForkCLIBootstrapAdmitted admits one literal list_templates or
// read_template call in the foreground on the server in every shell
// state, a ready shell included.
func TestForkCLIBootstrapAdmitted(t *testing.T) {
	t.Parallel()
	positive := int64(5000)
	turns := []struct {
		name  string
		extra []string
		shell forkCLIShellState
		setup func(*forkCLIDispatcher)
	}{
		{name: "Ready", extra: []string{chattool.ExecuteToolName}, shell: forkCLIShellReady},
		{name: "Building", extra: []string{chattool.ExecuteToolName}, shell: forkCLIShellBuilding},
		{name: "BuildFailed", extra: []string{chattool.ExecuteToolName}, shell: forkCLIShellBuildFailed},
		{name: "Detached", shell: forkCLIShellDetached},
		{name: "Unknown", extra: []string{chattool.ExecuteToolName}, shell: forkCLIShellUnknown},
		{name: "Stopped", extra: []string{chattool.ExecuteToolName}, shell: forkCLIShellStopped},
		{name: "Unrecognized", extra: []string{chattool.ExecuteToolName}, shell: forkCLIShellState("ready ")},
		{name: "NotOffered", extra: []string{chattool.ExecuteToolName}, shell: forkCLIShellReady, setup: func(d *forkCLIDispatcher) {
			delete(d.Env.BuiltinToolNames, chattool.ExecuteToolName)
		}},
		{name: "Deferred", extra: []string{chattool.ExecuteToolName}, shell: forkCLIShellReady, setup: func(d *forkCLIDispatcher) {
			forkCLITestDefer(d, chattool.ExecuteToolName)
		}},
		// A deferred bootstrap tool is one, as on the script route, since the
		// CLI has no find_tools to activate it.
		{name: "DeferredTool", extra: []string{chattool.ExecuteToolName}, shell: forkCLIShellReady, setup: func(d *forkCLIDispatcher) {
			forkCLITestDefer(d, forkCLIListTemplates, forkCLIReadTemplate)
		}},
		{name: "DeferredToolDetached", shell: forkCLIShellDetached, setup: func(d *forkCLIDispatcher) {
			forkCLITestDefer(d, forkCLIListTemplates, forkCLIReadTemplate)
		}},
		{name: "ShellDenied", shell: forkCLIShellReady},
	}
	cases := []struct {
		name    string
		tool    string
		command string
		async   *int64
		input   string
	}{
		{"NoInput", forkCLIListTemplates, "coder tool list_templates", nil, `{}`},
		{"Flags", forkCLIListTemplates, "coder tool list_templates --query go --page 2", nil, `{"query":"go","page":2}`},
		{"JSON", forkCLIListTemplates, `coder tool list_templates --json '{"query":"go"}'`, nil, `{"query":"go"}`},
		// A positive threshold does not hand the call off.
		{"PositiveThreshold", forkCLIListTemplates, "coder tool list_templates --query go", &positive, `{"query":"go"}`},
		{"ReadTemplate", forkCLIReadTemplate, "coder tool read_template --template_id abc", nil, `{"template_id":"abc"}`},
		{"ReadTemplateJSON", forkCLIReadTemplate, `coder tool read_template --json '{"template_id":"abc"}'`, nil, `{"template_id":"abc"}`},
	}
	for _, turn := range turns {
		for _, tc := range cases {
			t.Run(turn.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				d, tools := newForkCLIForegroundDispatcher(t, turn.extra...)
				if turn.setup != nil {
					turn.setup(d)
				}
				snap, err := d.snapshot()
				require.NoError(t, err)
				decision := forkCLITestAdmitBootstrap(t, snap, turn.shell, tc.command, tc.async)
				requireForkCLIBootstrap(t, decision, tc.tool, tc.input)
				requireForkCLINoneRan(t, tools)
			})
		}
	}
}

// forkCLITestDefer lists names but leaves them inactive until find_tools
// activates them.
func forkCLITestDefer(d *forkCLIDispatcher, names ...string) {
	d.Env.ActiveTools = []string{"computer"}
	d.Env.AllowInactiveTools = make(map[string]bool, len(names))
	for _, name := range names {
		d.Env.AllowInactiveTools[name] = true
	}
	for _, tool := range d.Env.Tools {
		if !d.Env.AllowInactiveTools[tool.Info().Name] {
			d.Env.ActiveTools = append(d.Env.ActiveTools, tool.Info().Name)
		}
	}
}

// TestForkCLIBootstrapRejects refuses a list_templates call without a shell
// that is not one literal foreground call with valid inline input, and
// refuses a background call of another workspace tool. A turn that offers
// a shell it cannot use keeps the call's own refusal for a literal
// list_templates call, which a shell would not fix, and gives the shell
// state for a command that needs a shell.
func TestForkCLIBootstrapRejects(t *testing.T) {
	t.Parallel()
	zero, positive := int64(0), int64(5000)
	turns := []struct {
		name  string
		extra []string
		shell forkCLIShellState
	}{
		{name: "NoShell", shell: forkCLIShellDetached},
		{name: "Detached", extra: []string{chattool.ExecuteToolName}, shell: forkCLIShellDetached},
		{name: "Unknown", extra: []string{chattool.ExecuteToolName}, shell: forkCLIShellUnknown},
		{name: "Stopped", extra: []string{chattool.ExecuteToolName}, shell: forkCLIShellStopped},
	}
	cases := []struct {
		name    string
		command string
		async   *int64
		code    forkclitool.ErrorCode
		message string
		// shell is whether the command needs a shell, so a turn that
		// offers one refuses it with the shell state.
		shell bool
	}{
		{name: "Background", command: "coder tool list_templates &", code: forkclitool.ErrorUsage, shell: true},
		{name: "Pipe", command: "coder tool list_templates | cat", code: forkclitool.ErrorUsage, shell: true},
		{name: "Sequence", command: "ls; coder tool list_templates", code: forkclitool.ErrorUsage, shell: true},
		{name: "Substitution", command: `echo "$(coder tool list_templates)"`, code: forkclitool.ErrorUsage, shell: true},
		{name: "Redirect", command: "coder tool list_templates > out.txt", code: forkclitool.ErrorUsage, shell: true},
		{name: "JSONStdin", command: "coder tool list_templates --json -", code: forkclitool.ErrorUsage, shell: true},
		{name: "JSONFile", command: "coder tool list_templates --json @input.json", code: forkclitool.ErrorUsage, shell: true},
		{name: "BadFlag", command: "coder tool list_templates --bogus x", code: forkclitool.ErrorUsage},
		{name: "BadFlagValue", command: "coder tool list_templates --page x", code: forkclitool.ErrorUsage},
		{
			name: "ImmediateBackground", command: "coder tool list_templates", async: &zero, code: forkclitool.ErrorStandalone,
			message: "list_templates must run in the foreground; omit async_after_ms 0",
		},
		// The refusal never quotes the input or the validator.
		{
			name: "WrongType", command: `coder tool list_templates --json '{"page":"x"}'`, code: forkclitool.ErrorInvalidInput,
			message: "list_templates input does not match its schema: page must be an integer; run coder tool list_templates --help",
		},
		{name: "OtherWorkspaceToolAsync", command: "coder tool read_file --path a.txt", async: &positive, code: forkclitool.ErrorUnavailable, shell: true},
		{name: "Lookalike", command: "coder tool list_templates_v2", code: forkclitool.ErrorUnknownTool},
	}
	for _, turn := range turns {
		for _, tc := range cases {
			t.Run(turn.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				d, tools := newForkCLIForegroundDispatcher(t, turn.extra...)
				snap, err := d.snapshot()
				require.NoError(t, err)
				require.Equal(t, turn.extra != nil, snap.permitsShell())
				if tc.shell && snap.permitsShell() {
					decision := snap.admitShell(turn.shell, forkCLIShellInput{Command: tc.command, Description: "test", AsyncAfterMS: tc.async})
					require.Equal(t, forkCLIRejectForeground(forkCLINoShellError(turn.shell)), decision)
				} else {
					decision := forkCLITestAdmitBootstrap(t, snap, turn.shell, tc.command, tc.async)
					requireForkCLIRejected(t, decision, tc.code)
					if tc.message != "" {
						require.Equal(t, tc.message, decision.Refusal.Message)
					}
				}
				requireForkCLINoneRan(t, tools)
			})
		}
	}
}

// TestForkCLIBootstrapIdentity admits only the turn's one built-in
// list_templates that scripts may call. A tool of the same name from
// another source, a tool the turn does not offer and a tool the turn
// restricts are never a bootstrap call. An MCP tool of the name is a
// literal call of that tool.
func TestForkCLIBootstrapIdentity(t *testing.T) {
	t.Parallel()
	const command = "coder tool list_templates"
	replace := func(d *forkCLIDispatcher, tool fantasy.AgentTool) {
		for i, existing := range d.Env.Tools {
			if existing.Info().Name == forkCLIListTemplates {
				d.Env.Tools[i] = tool
			}
		}
	}
	classify := func(authority forkCLIAuthority) func(forkCLIToolIdentity) forkCLIAuthority {
		return func(identity forkCLIToolIdentity) forkCLIAuthority {
			if identity.Name == forkCLIListTemplates {
				return authority
			}
			return forkCLIAuthorityScript
		}
	}
	cases := []struct {
		name  string
		setup func(*forkCLIDispatcher)
		// code is the refusal, or empty when the call is a control action.
		code  forkclitool.ErrorCode
		route forkCLIControlRoute
		// masked is whether a turn that offers a stopped shell refuses the
		// call with the shell state, because a ready shell would take it.
		masked bool
		// mcp is the source of the MCP tool the call is a literal call of,
		// which runs on the server in every shell state, or empty.
		mcp forkCLISource
	}{
		// An MCP tool of the name, workspace MCP included, is a literal call
		// of that MCP tool.
		{name: "MCP", mcp: forkCLISourceMCP, setup: func(d *forkCLIDispatcher) {
			replace(d, forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool(forkCLIListTemplates), serverID: uuid.New()})
			delete(d.Env.BuiltinToolNames, forkCLIListTemplates)
		}},
		// The turn's name map cannot make an MCP tool a built-in.
		{name: "MCPNamedBuiltin", mcp: forkCLISourceMCP, setup: func(d *forkCLIDispatcher) {
			replace(d, forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool(forkCLIListTemplates), serverID: uuid.New()})
		}},
		{name: "WorkspaceMCP", mcp: forkCLISourceWorkspaceMCP, setup: func(d *forkCLIDispatcher) {
			replace(d, forkCLITestWorkspaceMCPTool{forkCLIFakeTool: newForkCLITestTool(forkCLIListTemplates), server: "ws"})
			delete(d.Env.BuiltinToolNames, forkCLIListTemplates)
		}},
		{name: "WorkspaceMCPNamedBuiltin", mcp: forkCLISourceWorkspaceMCP, setup: func(d *forkCLIDispatcher) {
			replace(d, forkCLITestWorkspaceMCPTool{forkCLIFakeTool: newForkCLITestTool(forkCLIListTemplates), server: "ws"})
		}},
		// A client tool of the name runs on its client as any client tool.
		{name: "DynamicOnly", route: forkCLIControlClient, setup: func(d *forkCLIDispatcher) {
			delete(d.Env.BuiltinToolNames, forkCLIListTemplates)
			d.Env.DynamicToolNames[forkCLIListTemplates] = true
		}},
		{name: "BuiltinAndDynamic", code: forkclitool.ErrorUnavailable, masked: true, setup: func(d *forkCLIDispatcher) {
			d.Env.DynamicToolNames[forkCLIListTemplates] = true
		}},
		{name: "NotOffered", code: forkclitool.ErrorUnavailable, masked: true, setup: func(d *forkCLIDispatcher) {
			delete(d.Env.BuiltinToolNames, forkCLIListTemplates)
		}},
		{name: "Inactive", code: forkclitool.ErrorUnknownTool, setup: func(d *forkCLIDispatcher) {
			d.Env.ActiveTools = []string{"read_file", "create_workspace"}
		}},
		{name: "Duplicate", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) {
			d.Env.Tools = append(d.Env.Tools, newForkCLITestTool(forkCLIListTemplates))
		}},
		{name: "ClassifiedUnknown", code: forkclitool.ErrorUnavailable, masked: true, setup: func(d *forkCLIDispatcher) {
			d.Classify = classify(forkCLIAuthorityUnknown)
		}},
		// A restriction that makes the tool run alone makes it a control
		// action, which runs the same way with or without a shell.
		{name: "ClassifiedStandalone", route: forkCLIControlServer, setup: func(d *forkCLIDispatcher) {
			d.Classify = classify(forkCLIAuthorityStandalone)
		}},
		{name: "StopAfter", route: forkCLIControlServer, setup: func(d *forkCLIDispatcher) {
			d.Env.StopAfterTools = map[string]struct{}{forkCLIListTemplates: {}}
		}},
		{name: "Exclusive", route: forkCLIControlServer, setup: func(d *forkCLIDispatcher) {
			d.Env.ExclusiveToolNames = map[string]bool{forkCLIListTemplates: true}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, tools := newForkCLIForegroundDispatcher(t)
			tc.setup(d)
			snap, err := d.snapshot()
			require.NoError(t, err)
			decision := forkCLITestAdmitBootstrap(t, snap, forkCLIShellDetached, command, nil)
			requireMCP := func(decision forkCLIForegroundDecision) {
				t.Helper()
				require.Equal(t, forkCLIForegroundLiteral, decision.Kind)
				require.True(t, strings.HasPrefix(decision.Entry.ID, string(tc.mcp)+":"), decision.Entry.ID)
			}
			switch {
			case tc.mcp != "":
				requireMCP(decision)
			case tc.code != "":
				requireForkCLIRejected(t, decision, tc.code)
			default:
				require.Equal(t, forkCLIForegroundControl, decision.Kind)
				require.Equal(t, tc.route, decision.Route)
			}
			requireForkCLINoneRan(t, tools)

			// A turn that offers a shell keeps the refusal of a call that is
			// no bootstrap call only when a ready shell would refuse it too.
			shellTurn, shellTools := newForkCLIForegroundDispatcher(t, chattool.ExecuteToolName)
			tc.setup(shellTurn)
			if shellTurn.Env.ActiveTools != nil && !slices.Contains(shellTurn.Env.ActiveTools, chattool.ExecuteToolName) {
				shellTurn.Env.ActiveTools = append(shellTurn.Env.ActiveTools, chattool.ExecuteToolName)
			}
			shellSnap, err := shellTurn.snapshot()
			require.NoError(t, err)
			require.True(t, shellSnap.permitsShell())
			stopped := shellSnap.admitShell(forkCLIShellStopped, forkCLIShellInput{Command: command, Description: "test"})
			switch {
			case tc.mcp != "":
				requireMCP(stopped)
			case tc.masked:
				require.Equal(t, forkCLIRejectForeground(forkCLINoShellError(forkCLIShellStopped)), stopped)
			case tc.code != "":
				requireForkCLIRejected(t, stopped, tc.code)
				require.Equal(t, *decision.Refusal, *stopped.Refusal)
			default:
				require.Equal(t, forkCLIForegroundControl, stopped.Kind)
				require.Equal(t, tc.route, stopped.Route)
			}
			requireForkCLINoneRan(t, shellTools)
		})
	}
}

// TestForkCLIBootstrapTurns builds the real turn environment of root
// chats, root agents and delegated children. list_templates is a bootstrap
// call only where the turn offers it and has no shell.
//
//nolint:paralleltest,tparallel // The subtests spawn children onto one shared root, so they run in sequence.
func TestForkCLIBootstrapTurns(t *testing.T) {
	t.Parallel()
	f := newAgentDefinitionsFixture(t,
		codersdk.Experiments{codersdk.ExperimentForkAgentDefinitions},
		func(database.ChatModelConfig) map[string]string {
			return map[string]string{
				"no-shell": agentDefinitionMarkdown("name: no-shell\ndescription: Has no shell.\ndisallowed_tools: [execute]", "NO-SHELL"),
			}
		},
		withInternalTestServerTransportFactory(&aibridgeTestFactory{}))
	ctx := chatdTestContext(t)
	for name, content := range map[string]string{
		"no-shell":     "name: no-shell\ndisallowed_tools: [execute]",
		"no-templates": "name: no-templates\ndisallowed_tools: [list_templates, read_template]",
		"readonly":     "name: readonly\nreadonly: true",
	} {
		_, err := f.fdb.InsertUserAgentDefinition(ctx, forkdb.InsertUserAgentDefinitionParams{
			OrganizationID: f.root.OrganizationID,
			UserID:         f.root.OwnerID,
			Name:           name,
			Content:        agentDefinitionMarkdown(content, "ROOT-"+name),
		})
		require.NoError(t, err)
	}
	rootChat := func(t *testing.T, agentType string, attached bool) database.Chat {
		t.Helper()
		opts := CreateOptions{
			OrganizationID:     f.root.OrganizationID,
			OwnerID:            f.root.OwnerID,
			Title:              "bootstrap",
			ModelConfigID:      f.root.LastModelConfigID,
			InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("hello")},
		}
		if attached {
			opts.WorkspaceID, opts.BuildID, opts.AgentID = f.root.WorkspaceID, f.root.BuildID, f.root.AgentID
		}
		if agentType != "" {
			agent, err := f.server.ResolveRootAgent(ctx, RootAgentOptions{
				OwnerID:        f.root.OwnerID,
				OrganizationID: f.root.OrganizationID,
				AgentType:      agentType,
				ModelConfigID:  f.root.LastModelConfigID,
			})
			require.NoError(t, err)
			opts.RootAgent = &agent
		}
		chat, err := f.server.CreateChat(ctx, opts)
		require.NoError(t, err)
		chat, err = f.db.GetChatByID(ctx, chat.ID)
		require.NoError(t, err)
		return chat
	}
	child := func(t *testing.T, agentType string) database.Chat {
		t.Helper()
		chat, err := f.spawn(t, spawnAgentArgs{Type: agentType})
		require.NoError(t, err)
		return chat
	}
	cases := []struct {
		name  string
		chat  func(*testing.T) database.Chat
		shell forkCLIShellState
		// code is the refusal, or empty for a bootstrap call.
		code forkclitool.ErrorCode
		// hasShell is whether the turn has a ready shell. The call still
		// runs on the server.
		hasShell bool
	}{
		{name: "DetachedRoot", shell: forkCLIShellDetached, chat: func(t *testing.T) database.Chat { return rootChat(t, "", false) }},
		{name: "AttachedRootStopped", shell: forkCLIShellStopped, chat: func(*testing.T) database.Chat { return f.root }},
		{name: "AttachedRootReady", shell: forkCLIShellReady, hasShell: true, chat: func(*testing.T) database.Chat { return f.root }},
		// A root agent without a shell bootstraps even when its workspace
		// shell is ready.
		{name: "NoShellRootAgent", shell: forkCLIShellReady, chat: func(t *testing.T) database.Chat { return rootChat(t, "no-shell", true) }},
		{name: "NoShellDetachedRootAgent", shell: forkCLIShellDetached, chat: func(t *testing.T) database.Chat { return rootChat(t, "no-shell", false) }},
		{
			name: "NoTemplatesRootAgent", shell: forkCLIShellDetached, code: forkclitool.ErrorUnknownTool,
			chat: func(t *testing.T) database.Chat { return rootChat(t, "no-templates", false) },
		},
		{
			name: "ReadonlyRootAgent", shell: forkCLIShellDetached, code: forkclitool.ErrorUnknownTool,
			chat: func(t *testing.T) database.Chat { return rootChat(t, "readonly", false) },
		},
		{
			name: "GeneralChild", shell: forkCLIShellStopped, code: forkclitool.ErrorUnknownTool,
			chat: func(t *testing.T) database.Chat { return child(t, subagentTypeGeneral) },
		},
		{
			name: "NoShellChild", shell: forkCLIShellReady, code: forkclitool.ErrorUnknownTool,
			chat: func(t *testing.T) database.Chat { return child(t, "personal/no-shell") },
		},
		{
			name: "ExploreChild", shell: forkCLIShellStopped, code: forkclitool.ErrorUnknownTool,
			chat: func(t *testing.T) database.Chat { return child(t, subagentTypeExplore) },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chat := tc.chat(t)
			messages, err := f.db.GetChatMessagesByChatID(ctx, database.GetChatMessagesByChatIDParams{ChatID: chat.ID})
			require.NoError(t, err)
			env, err := f.server.buildTurnEnvironment(ctx, generationPrepareInput{Chat: chat, Messages: messages})
			require.NoError(t, err)
			t.Cleanup(env.Close)
			d := &forkCLIDispatcher{
				Env:      env,
				Classify: forkCLIBuiltinOnly,
				Logger:   slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}),
			}
			snap, err := d.snapshot()
			require.NoError(t, err)
			entries := forkCLIEntriesByName(snap.catalog)
			for _, call := range []struct{ tool, command, input string }{
				{forkCLIListTemplates, "coder tool list_templates --query go", `{"query":"go"}`},
				{forkCLIReadTemplate, "coder tool read_template --template_id abc", `{"template_id":"abc"}`},
			} {
				decision := forkCLITestAdmitBootstrap(t, snap, tc.shell, call.command, nil)
				switch {
				case tc.code != "":
					requireForkCLIRejected(t, decision, tc.code)
					require.NotContains(t, entries, call.tool)
				default:
					requireForkCLIBootstrap(t, decision, call.tool, call.input)
				}
			}
			if tc.code == "" {
				require.Equal(t, tc.hasShell, snap.permitsShell() && tc.shell == forkCLIShellReady)
			}
			// One literal read_file call runs on the server for every agent
			// that has the tool, with or without a shell.
			if _, ok := entries["read_file"]; ok {
				literal := snap.admitShell(tc.shell, forkCLIShellInput{Command: "coder tool read_file --path a.txt", Description: "test"})
				require.Nil(t, literal.Refusal)
				require.Equal(t, forkCLIForegroundLiteral, literal.Kind)
				require.Equal(t, forkCLIControlServer, literal.Route)
				require.Equal(t, "builtin:read_file", literal.Entry.ID)
			} else {
				require.Contains(t, []string{"NoShellRootAgent", "NoShellDetachedRootAgent", "NoShellChild"}, tc.name, "read_file is missing")
			}
		})
	}
}
