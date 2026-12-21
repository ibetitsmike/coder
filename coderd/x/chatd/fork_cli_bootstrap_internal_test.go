package chatd

import (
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

func requireForkCLIBootstrap(t *testing.T, decision forkCLIForegroundDecision, input string) {
	t.Helper()
	require.Nil(t, decision.Refusal)
	require.Equal(t, forkCLIForegroundBootstrap, decision.Kind)
	require.Equal(t, forkCLIControlServer, decision.Route)
	require.Equal(t, "builtin:"+forkCLIBootstrapTool, decision.Entry.ID)
	require.JSONEq(t, input, string(decision.Input))
}

// TestForkCLIBootstrapAdmitted admits one literal list_templates call in
// the foreground in every turn that has no shell, and takes it as a script
// when the turn has a ready shell.
func TestForkCLIBootstrapAdmitted(t *testing.T) {
	t.Parallel()
	positive := int64(5000)
	turns := []struct {
		name  string
		extra []string
		shell forkCLIShellState
		setup func(*forkCLIDispatcher)
		ready bool
	}{
		{name: "Ready", extra: []string{chattool.ExecuteToolName}, shell: forkCLIShellReady, ready: true},
		{name: "Detached", shell: forkCLIShellDetached},
		{name: "Unknown", extra: []string{chattool.ExecuteToolName}, shell: forkCLIShellUnknown},
		{name: "Stopped", extra: []string{chattool.ExecuteToolName}, shell: forkCLIShellStopped},
		{name: "Outdated", extra: []string{chattool.ExecuteToolName}, shell: forkCLIShellOutdated},
		{name: "Unrecognized", extra: []string{chattool.ExecuteToolName}, shell: forkCLIShellState("ready ")},
		{name: "NotOffered", extra: []string{chattool.ExecuteToolName}, shell: forkCLIShellReady, setup: func(d *forkCLIDispatcher) {
			delete(d.Env.BuiltinToolNames, chattool.ExecuteToolName)
		}},
		{name: "Deferred", extra: []string{chattool.ExecuteToolName}, shell: forkCLIShellReady, setup: func(d *forkCLIDispatcher) {
			forkCLITestDefer(d, chattool.ExecuteToolName)
		}},
		{name: "ShellDenied", shell: forkCLIShellReady},
	}
	cases := []struct {
		name    string
		command string
		async   *int64
		input   string
	}{
		{"NoInput", "coder tool list_templates", nil, `{}`},
		{"Flags", "coder tool list_templates --query go --page 2", nil, `{"query":"go","page":2}`},
		{"JSON", `coder tool list_templates --json '{"query":"go"}'`, nil, `{"query":"go"}`},
		// A positive threshold does not hand the call off.
		{"PositiveThreshold", "coder tool list_templates --query go", &positive, `{"query":"go"}`},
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
				if turn.ready {
					require.Equal(t, forkCLIForegroundScript, decision.Kind)
				} else {
					requireForkCLIBootstrap(t, decision, tc.input)
				}
				requireForkCLINoneRan(t, tools)
			})
		}
	}
}

// forkCLITestDefer lists name but leaves it inactive until find_tools
// activates it.
func forkCLITestDefer(d *forkCLIDispatcher, name string) {
	d.Env.ActiveTools = []string{"computer"}
	for _, tool := range d.Env.Tools {
		if tool.Info().Name != name {
			d.Env.ActiveTools = append(d.Env.ActiveTools, tool.Info().Name)
		}
	}
	d.Env.AllowInactiveTools = map[string]bool{name: true}
}

// TestForkCLIBootstrapRejects refuses a list_templates call without a shell
// that is not one literal foreground call with valid inline input, and
// admits no other workspace tool.
func TestForkCLIBootstrapRejects(t *testing.T) {
	t.Parallel()
	zero := int64(0)
	cases := []struct {
		name    string
		command string
		async   *int64
		code    forkclitool.ErrorCode
	}{
		{"Background", "coder tool list_templates &", nil, forkclitool.ErrorUsage},
		{"Pipe", "coder tool list_templates | cat", nil, forkclitool.ErrorUsage},
		{"Sequence", "ls; coder tool list_templates", nil, forkclitool.ErrorUsage},
		{"Substitution", `echo "$(coder tool list_templates)"`, nil, forkclitool.ErrorUsage},
		{"Redirect", "coder tool list_templates > out.txt", nil, forkclitool.ErrorUsage},
		{"JSONStdin", "coder tool list_templates --json -", nil, forkclitool.ErrorUsage},
		{"JSONFile", "coder tool list_templates --json @input.json", nil, forkclitool.ErrorUsage},
		{"BadFlag", "coder tool list_templates --bogus x", nil, forkclitool.ErrorUsage},
		{"ImmediateBackground", "coder tool list_templates", &zero, forkclitool.ErrorStandalone},
		{"WrongType", `coder tool list_templates --json '{"page":"x"}'`, nil, forkclitool.ErrorInvalidInput},
		{"OtherWorkspaceTool", "coder tool read_file --path a.txt", nil, forkclitool.ErrorUnavailable},
		{"Lookalike", "coder tool list_templates_v2", nil, forkclitool.ErrorUnknownTool},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, tools := newForkCLIForegroundDispatcher(t)
			snap, err := d.snapshot()
			require.NoError(t, err)
			decision := forkCLITestAdmitBootstrap(t, snap, forkCLIShellDetached, tc.command, tc.async)
			requireForkCLIRejected(t, decision, tc.code)
			if tc.code == forkclitool.ErrorInvalidInput {
				// The refusal never quotes the input or the validator.
				require.Equal(t, "list_templates input does not match its schema; run coder tool list_templates --help",
					decision.Refusal.Message)
			}
			requireForkCLINoneRan(t, tools)
		})
	}
}

// TestForkCLIBootstrapIdentity admits only the turn's one active built-in
// list_templates that scripts may call. A tool of the same name from
// another source, a tool the turn does not offer and a tool the turn
// restricts are never a bootstrap call.
func TestForkCLIBootstrapIdentity(t *testing.T) {
	t.Parallel()
	const command = "coder tool list_templates"
	replace := func(d *forkCLIDispatcher, tool fantasy.AgentTool) {
		for i, existing := range d.Env.Tools {
			if existing.Info().Name == forkCLIBootstrapTool {
				d.Env.Tools[i] = tool
			}
		}
	}
	classify := func(authority forkCLIAuthority) func(forkCLIToolIdentity) forkCLIAuthority {
		return func(identity forkCLIToolIdentity) forkCLIAuthority {
			if identity.Name == forkCLIBootstrapTool {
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
	}{
		{name: "MCP", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) {
			replace(d, forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool(forkCLIBootstrapTool), serverID: uuid.New()})
			delete(d.Env.BuiltinToolNames, forkCLIBootstrapTool)
		}},
		// The turn's name map cannot make an MCP tool a built-in.
		{name: "MCPNamedBuiltin", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) {
			replace(d, forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool(forkCLIBootstrapTool), serverID: uuid.New()})
		}},
		{name: "WorkspaceMCP", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) {
			replace(d, forkCLITestWorkspaceMCPTool{forkCLIFakeTool: newForkCLITestTool(forkCLIBootstrapTool), server: "ws"})
			delete(d.Env.BuiltinToolNames, forkCLIBootstrapTool)
		}},
		{name: "WorkspaceMCPNamedBuiltin", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) {
			replace(d, forkCLITestWorkspaceMCPTool{forkCLIFakeTool: newForkCLITestTool(forkCLIBootstrapTool), server: "ws"})
		}},
		// A client tool of the name runs on its client as any client tool.
		{name: "DynamicOnly", route: forkCLIControlClient, setup: func(d *forkCLIDispatcher) {
			delete(d.Env.BuiltinToolNames, forkCLIBootstrapTool)
			d.Env.DynamicToolNames[forkCLIBootstrapTool] = true
		}},
		{name: "BuiltinAndDynamic", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) {
			d.Env.DynamicToolNames[forkCLIBootstrapTool] = true
		}},
		{name: "NotOffered", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) {
			delete(d.Env.BuiltinToolNames, forkCLIBootstrapTool)
		}},
		{name: "Deferred", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) {
			forkCLITestDefer(d, forkCLIBootstrapTool)
		}},
		{name: "Inactive", code: forkclitool.ErrorUnknownTool, setup: func(d *forkCLIDispatcher) {
			d.Env.ActiveTools = []string{"read_file", "create_workspace"}
		}},
		{name: "Duplicate", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) {
			d.Env.Tools = append(d.Env.Tools, newForkCLITestTool(forkCLIBootstrapTool))
		}},
		{name: "ClassifiedUnknown", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) {
			d.Classify = classify(forkCLIAuthorityUnknown)
		}},
		// A restriction that makes the tool run alone makes it a control
		// action, which runs the same way with or without a shell.
		{name: "ClassifiedStandalone", route: forkCLIControlServer, setup: func(d *forkCLIDispatcher) {
			d.Classify = classify(forkCLIAuthorityStandalone)
		}},
		{name: "StopAfter", route: forkCLIControlServer, setup: func(d *forkCLIDispatcher) {
			d.Env.StopAfterTools = map[string]struct{}{forkCLIBootstrapTool: {}}
		}},
		{name: "Exclusive", route: forkCLIControlServer, setup: func(d *forkCLIDispatcher) {
			d.Env.ExclusiveToolNames = map[string]bool{forkCLIBootstrapTool: true}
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
			if tc.code != "" {
				requireForkCLIRejected(t, decision, tc.code)
			} else {
				require.Equal(t, forkCLIForegroundControl, decision.Kind)
				require.Equal(t, tc.route, decision.Route)
			}
			requireForkCLINoneRan(t, tools)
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
		"no-templates": "name: no-templates\ndisallowed_tools: [list_templates]",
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
		// script is whether a ready shell takes the call.
		script bool
	}{
		{name: "DetachedRoot", shell: forkCLIShellDetached, chat: func(t *testing.T) database.Chat { return rootChat(t, "", false) }},
		{name: "AttachedRootStopped", shell: forkCLIShellStopped, chat: func(*testing.T) database.Chat { return f.root }},
		{name: "AttachedRootReady", shell: forkCLIShellReady, script: true, chat: func(*testing.T) database.Chat { return f.root }},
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
			decision := forkCLITestAdmitBootstrap(t, snap, tc.shell, "coder tool list_templates --query go", nil)
			switch {
			case tc.code != "":
				requireForkCLIRejected(t, decision, tc.code)
				require.NotContains(t, entries, forkCLIBootstrapTool)
			case tc.script:
				require.Equal(t, forkCLIForegroundScript, decision.Kind)
			default:
				requireForkCLIBootstrap(t, decision, `{"query":"go"}`)
				require.False(t, snap.permitsShell() && tc.shell == forkCLIShellReady)
				// No other workspace tool runs without a shell.
				if _, ok := entries["read_file"]; ok {
					other := snap.admitShell(tc.shell, forkCLIShellInput{Command: "coder tool read_file --path a.txt", Description: "test"})
					require.Equal(t, forkCLIForegroundRejected, other.Kind)
				}
			}
		})
	}
}
