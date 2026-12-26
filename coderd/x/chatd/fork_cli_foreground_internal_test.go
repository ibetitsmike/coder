package chatd

import (
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclicommand"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

// forkCLIListTemplates and forkCLIReadTemplate are the bootstrap tools.
const (
	forkCLIListTemplates = "list_templates"
	forkCLIReadTemplate  = "read_template"
)

// newForkCLIForegroundDispatcher builds one catalog with control actions,
// workspace tools, discovery and shell tools, MCP tools and a client tool.
// Every tool records its calls, so a test can show that admission ran none.
func newForkCLIForegroundDispatcher(t *testing.T, extra ...string) (*forkCLIDispatcher, []forkCLIFakeTool) {
	t.Helper()
	names := []string{"read_file", forkCLIListTemplates, forkCLIReadTemplate, askUserQuestionToolName, "create_workspace", "attach_file", chattool.FindToolsName, "client_tool"}
	names = append(names, extra...)
	var tools []fantasy.AgentTool
	var all []forkCLIFakeTool
	for _, name := range names {
		tool := newForkCLITestTool(name)
		switch name {
		case "read_file":
			tool.params, tool.required = map[string]any{"path": map[string]any{"type": "string"}}, []string{"path"}
		case "attach_file":
			tool.params = map[string]any{"path": map[string]any{"type": "string"}}
		case forkCLIListTemplates:
			tool.params = map[string]any{"query": map[string]any{"type": "string"}, "page": map[string]any{"type": "integer"}}
		case forkCLIReadTemplate:
			tool.params, tool.required = map[string]any{"template_id": map[string]any{"type": "string"}}, []string{"template_id"}
		case askUserQuestionToolName:
			tool.params, tool.required = map[string]any{"question": map[string]any{"type": "string"}}, []string{"question"}
		case "client_tool":
			// The server does not check a client tool's input, so the
			// control cases call it without the required field.
			tool.params, tool.required = map[string]any{"name": map[string]any{"type": "string"}}, []string{"name"}
		}
		tools = append(tools, tool)
		all = append(all, tool)
	}
	mcp := forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool("mcp_tool"), serverID: uuid.New()}
	workspaceMCP := forkCLITestWorkspaceMCPTool{forkCLIFakeTool: newForkCLITestTool("workspace_mcp_tool"), server: "ws"}
	tools = append(tools, mcp, workspaceMCP)
	all = append(all, mcp.forkCLIFakeTool, workspaceMCP.forkCLIFakeTool)
	d := newForkCLITestDispatcher(t, nil, tools...)
	delete(d.Env.BuiltinToolNames, "client_tool")
	d.Env.DynamicToolNames = map[string]bool{"client_tool": true}
	d.Env.ProviderTools = []chatloop.ProviderTool{forkCLIComputer()}
	return d, all
}

func forkCLITestAdmit(t *testing.T, d *forkCLIDispatcher, shell forkCLIShellState, command string, async *int64) forkCLIForegroundDecision {
	t.Helper()
	snap, err := d.snapshot()
	require.NoError(t, err)
	decision := snap.admitForeground(shell, forkCLIShellInput{Command: command, Description: "test", AsyncAfterMS: async})
	if decision.Kind == forkCLIForegroundRejected {
		require.NotNil(t, decision.Refusal, "a rejection must carry a refusal")
	} else {
		require.Nil(t, decision.Refusal)
	}
	return decision
}

func requireForkCLINoneRan(t *testing.T, tools []forkCLIFakeTool) {
	t.Helper()
	for _, tool := range tools {
		require.Empty(t, tool.calls(), "%s ran", tool.name)
	}
}

func requireForkCLIRejected(t *testing.T, decision forkCLIForegroundDecision, code forkclitool.ErrorCode) {
	t.Helper()
	require.Equal(t, forkCLIForegroundRejected, decision.Kind)
	require.Equal(t, code, decision.Refusal.Code, decision.Refusal.Message)
}

// TestForkCLIListsClientTool lists a dynamic tool as a standalone call, so
// list and describe show it, while a script still may not call it.
// Provider and shell tools stay unlisted.
func TestForkCLIListsClientTool(t *testing.T) {
	t.Parallel()
	d, _ := newForkCLIForegroundDispatcher(t, chattool.ExecuteToolName)
	snap, err := d.snapshot()
	require.NoError(t, err)

	listed := make(map[string]forkclitool.ToolSummary)
	for _, tool := range forkCLIListResult(snap).Tools {
		listed[tool.Name] = tool
	}
	require.Contains(t, listed, "client_tool")
	require.Equal(t, "dynamic:client_tool", listed["client_tool"].ID)
	require.Equal(t, forkclitool.DispositionStandaloneCLI, listed["client_tool"].Disposition)
	require.NotContains(t, listed, "computer")
	require.NotContains(t, listed, chattool.ExecuteToolName)

	described, refusal := forkCLIDescribeResult(snap, "client_tool")
	require.Nil(t, refusal)
	require.Equal(t, "dynamic:client_tool", described.Tool.ID)
	require.Contains(t, string(described.InputSchema), `"name"`)

	help := forkCLITestAdmit(t, d, forkCLIShellReady, "coder tool client_tool --help", nil)
	require.Equal(t, forkCLIForegroundDiscovery, help.Kind)
	decision := forkCLITestAdmit(t, d, forkCLIShellReady, `coder tool client_tool --json '{}' | cat`, nil)
	requireForkCLIRejected(t, decision, forkclitool.ErrorStandalone)
	index, bindErr := snap.bind("dynamic:client_tool")
	require.Nil(t, bindErr)
	require.NotNil(t, snap.refusals[index])
	require.Equal(t, forkclitool.ErrorUnavailable, snap.refusals[index].Code)
}

// TestForkCLIForegroundControl admits a sole literal control action in the
// foreground whether or not the turn has a shell, and never as a script.
func TestForkCLIForegroundControl(t *testing.T) {
	t.Parallel()
	positive := int64(5000)
	turns := []struct {
		name  string
		extra []string
		shell forkCLIShellState
	}{
		{"Shell", []string{chattool.ExecuteToolName}, forkCLIShellReady},
		{"ShellStopped", []string{chattool.ExecuteToolName}, forkCLIShellStopped},
		{"Detached", nil, forkCLIShellDetached},
		{"ShellDenied", nil, forkCLIShellReady},
	}
	cases := []struct {
		name    string
		command string
		async   *int64
		route   forkCLIControlRoute
		id      string
		input   string
	}{
		{
			"Flags", "coder tool ask_user_question --question 'which region?'", nil, forkCLIControlServer,
			"builtin:" + askUserQuestionToolName, `{"question":"which region?"}`,
		},
		// A positive threshold does not hand a control action off.
		{
			"PositiveThreshold", `coder tool ask_user_question --json '{"question":"ok?"}'`, &positive, forkCLIControlServer,
			"builtin:" + askUserQuestionToolName, `{"question":"ok?"}`,
		},
		{"Lifecycle", `coder tool create_workspace --json '{}'`, nil, forkCLIControlServer, "builtin:create_workspace", `{}`},
		{"ClientTool", `coder tool client_tool --json '{}'`, nil, forkCLIControlClient, "dynamic:client_tool", `{}`},
		{
			"ClientToolWrongType", `coder tool client_tool --json '{"name":1}'`, nil, forkCLIControlClient,
			"dynamic:client_tool", `{"name":1}`,
		},
	}
	for _, turn := range turns {
		for _, tc := range cases {
			t.Run(turn.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				d, tools := newForkCLIForegroundDispatcher(t, turn.extra...)
				decision := forkCLITestAdmit(t, d, turn.shell, tc.command, tc.async)
				require.Equal(t, forkCLIForegroundControl, decision.Kind)
				require.Equal(t, tc.route, decision.Route)
				require.Equal(t, tc.id, decision.Entry.ID)
				require.JSONEq(t, tc.input, string(decision.Input))
				requireForkCLINoneRan(t, tools)
			})
		}
	}
}

// TestForkCLIForegroundShellRoute runs the same catalog with a ready shell
// and with every other shell state. Only a ready shell that the turn offers
// takes a script, and nothing else falls through to the host. Literal help,
// list and whoami run on the server in every shell state. Discovery in a
// pipe is a script.
func TestForkCLIForegroundShellRoute(t *testing.T) {
	t.Parallel()
	const noShell = forkclitool.ErrorCode("")
	cases := []struct {
		name    string
		command string
		// code is the refusal without a shell, or empty for discovery.
		code forkclitool.ErrorCode
		// server is true when the server answers in every shell state.
		server bool
	}{
		{"Script", "ls -la | head", forkclitool.ErrorUsage, false},
		{"OtherProgram", "git status", forkclitool.ErrorUsage, false},
		{"InvalidSyntax", "coder tool list (", forkclitool.ErrorUsage, false},
		{"ListPipe", "coder tool list | grep read", forkclitool.ErrorUsage, false},
		// TestForkCLIForegroundLiteral covers a built-in workspace tool and
		// TestForkCLIForegroundMCPLiteral an MCP tool, workspace MCP included.
		// TestForkCLIForegroundAttachFileLiteral covers attach_file.
		{"FindTools", "coder tool find_tools", forkclitool.ErrorUnavailable, false},
		{"Execute", "coder tool execute", forkclitool.ErrorUnavailable, false},
		{"Provider", "coder tool computer", forkclitool.ErrorUnavailable, false},
		{"Whoami", "coder tool whoami", noShell, true},
		{"List", "coder tool list --output json", noShell, true},
		{"Help", "coder tool", noShell, true},
		{"ToolHelp", "coder tool read_file --help", noShell, true},
		{"ControlHelp", "coder tool help ask_user_question", noShell, true},
		{"AttachFileHelp", "coder tool attach_file --help", noShell, true},
		{"WhoamiHelp", "coder tool whoami --help", noShell, true},
		{"UnknownToolHelp", "coder tool nope --help", noShell, true},
	}
	shells := []struct {
		name  string
		shell forkCLIShellState
		setup func(*forkCLIDispatcher)
		ready bool
		// codes overrides the refusal of a command by its case name.
		codes map[string]forkclitool.ErrorCode
	}{
		{name: "Ready", shell: forkCLIShellReady, ready: true},
		{name: "Unknown", shell: forkCLIShellUnknown},
		{name: "Detached", shell: forkCLIShellDetached},
		{name: "Stopped", shell: forkCLIShellStopped},
		{name: "Unrecognized", shell: forkCLIShellState("ready ")},
		// A ready shell the turn does not offer is no shell.
		{name: "NotOffered", shell: forkCLIShellReady, setup: func(d *forkCLIDispatcher) {
			delete(d.Env.BuiltinToolNames, chattool.ExecuteToolName)
		}},
		// Only execute is inactive, so the rest of the catalog is the same.
		{name: "Inactive", shell: forkCLIShellReady, codes: map[string]forkclitool.ErrorCode{
			"Execute": forkclitool.ErrorUnknownTool,
		}, setup: func(d *forkCLIDispatcher) {
			d.Env.ActiveTools = []string{"computer"}
			for _, tool := range d.Env.Tools {
				if name := tool.Info().Name; name != chattool.ExecuteToolName {
					d.Env.ActiveTools = append(d.Env.ActiveTools, name)
				}
			}
		}},
		// A deferred execute is listed but not active, so it is no shell.
		{name: "Deferred", shell: forkCLIShellReady, setup: func(d *forkCLIDispatcher) {
			d.Env.ActiveTools = []string{"computer"}
			for _, tool := range d.Env.Tools {
				if name := tool.Info().Name; name != chattool.ExecuteToolName {
					d.Env.ActiveTools = append(d.Env.ActiveTools, name)
				}
			}
			d.Env.AllowInactiveTools = map[string]bool{chattool.ExecuteToolName: true}
		}},
		{name: "Duplicate", shell: forkCLIShellReady, setup: func(d *forkCLIDispatcher) {
			d.Env.Tools = append(d.Env.Tools, newForkCLITestTool(chattool.ExecuteToolName))
		}},
	}
	for _, shell := range shells {
		for _, tc := range cases {
			t.Run(shell.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				d, tools := newForkCLIForegroundDispatcher(t, chattool.ExecuteToolName)
				if shell.setup != nil {
					shell.setup(d)
				}
				decision := forkCLITestAdmit(t, d, shell.shell, tc.command, nil)
				code := tc.code
				if override, ok := shell.codes[tc.name]; ok {
					code = override
				}
				switch {
				case tc.server:
					require.Equal(t, forkCLIForegroundDiscovery, decision.Kind)
				case shell.ready:
					require.Equal(t, forkCLIForegroundScript, decision.Kind)
				case code == noShell:
					require.Equal(t, forkCLIForegroundDiscovery, decision.Kind)
				default:
					requireForkCLIRejected(t, decision, code)
				}
				requireForkCLINoneRan(t, tools)
			})
		}
	}
}

// TestForkCLIForegroundLiteral admits one literal foreground call of a
// built-in workspace tool on the server in every shell state, a ready shell
// included. A call with async_after_ms, which run_in_background and timeout
// also set, goes to the shell when the turn has one and is refused
// without one. Help runs on the server in every shell state unless it sets
// async_after_ms, and a bad flag or input is refused.
func TestForkCLIForegroundLiteral(t *testing.T) {
	t.Parallel()
	zero, positive := int64(0), int64(5000)
	shells := []struct {
		name  string
		shell forkCLIShellState
		extra []string
		ready bool
	}{
		{name: "Ready", shell: forkCLIShellReady, extra: []string{chattool.ExecuteToolName}, ready: true},
		{name: "Stopped", shell: forkCLIShellStopped, extra: []string{chattool.ExecuteToolName}},
		{name: "Building", shell: forkCLIShellBuilding, extra: []string{chattool.ExecuteToolName}},
		{name: "Unknown", shell: forkCLIShellUnknown, extra: []string{chattool.ExecuteToolName}},
		{name: "Detached", shell: forkCLIShellDetached},
		{name: "NotOffered", shell: forkCLIShellReady},
	}
	cases := []struct {
		name    string
		command string
		async   *int64
		// input is the server call's input, or empty for a shell.
		input string
		// script is true when a ready shell takes the call.
		script bool
		// code is the refusal without a shell, or empty for no refusal.
		code    forkclitool.ErrorCode
		message string
		kind    forkCLIForegroundKind
	}{
		{name: "Flags", command: "coder tool read_file --path a.txt", input: `{"path":"a.txt"}`},
		{name: "JSON", command: `coder tool read_file --json '{"path":"a.txt"}' --output json`, input: `{"path":"a.txt"}`},
		{
			name: "Async", command: "coder tool read_file --path a.txt", async: &positive, script: true,
			code: forkclitool.ErrorUnavailable, message: "read_file runs without a shell only in the foreground; omit async_after_ms",
		},
		{
			name: "Background", command: "coder tool read_file --path a.txt", async: &zero, script: true,
			code: forkclitool.ErrorUnavailable, message: "read_file runs without a shell only in the foreground; omit async_after_ms",
		},
		{name: "Help", command: "coder tool read_file --help", kind: forkCLIForegroundDiscovery},
		{name: "HelpAsync", command: "coder tool read_file --help", async: &positive, script: true, kind: forkCLIForegroundDiscovery},
		{name: "BadFlag", command: "coder tool read_file --bogus x", code: forkclitool.ErrorUsage},
		{name: "Missing", command: "coder tool read_file", code: forkclitool.ErrorInvalidInput},
		// The CLI sends unknown keys on, and so does the server route.
		{name: "UnknownKey", command: `coder tool read_file --json '{"path":"a","bogus":1}'`, input: `{"path":"a","bogus":1}`},
		// Input from stdin or a file needs a shell.
		{name: "Stdin", command: "coder tool read_file --json -", script: true, code: forkclitool.ErrorUsage},
	}
	for _, shell := range shells {
		for _, tc := range cases {
			t.Run(shell.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				d, tools := newForkCLIForegroundDispatcher(t, shell.extra...)
				decision := forkCLITestAdmit(t, d, shell.shell, tc.command, tc.async)
				switch {
				case shell.ready && tc.script:
					require.Equal(t, forkCLIForegroundScript, decision.Kind)
				case tc.kind != 0:
					require.Equal(t, tc.kind, decision.Kind)
				case tc.code != "":
					requireForkCLIRejected(t, decision, tc.code)
					if tc.message != "" {
						require.Equal(t, tc.message, decision.Refusal.Message)
					}
				default:
					require.Equal(t, forkCLIForegroundLiteral, decision.Kind)
					require.Equal(t, forkCLIControlServer, decision.Route)
					require.Equal(t, "builtin:read_file", decision.Entry.ID)
					require.JSONEq(t, tc.input, string(decision.Input))
				}
				requireForkCLINoneRan(t, tools)
			})
		}
	}
}

// TestForkCLIForegroundAttachFileLiteral admits a literal call of the
// native attach_file on the server in every shell state, as read_file.
func TestForkCLIForegroundAttachFileLiteral(t *testing.T) {
	t.Parallel()
	for name, shell := range map[string]forkCLIShellState{
		"Ready": forkCLIShellReady, "Stopped": forkCLIShellStopped, "Unknown": forkCLIShellUnknown, "Detached": forkCLIShellDetached,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d, tools := newForkCLIForegroundDispatcher(t, chattool.ExecuteToolName)
			decision := forkCLITestAdmit(t, d, shell, "coder tool attach_file --path a.png", nil)
			require.Equal(t, forkCLIForegroundLiteral, decision.Kind)
			require.Equal(t, forkCLIControlServer, decision.Route)
			require.Equal(t, "builtin:attach_file", decision.Entry.ID)
			require.JSONEq(t, `{"path":"a.png"}`, string(decision.Input))
			requireForkCLINoneRan(t, tools)
		})
	}
}

// TestForkCLIForegroundLiteralScope keeps every other tool off the literal
// server route: a tool another source also names and a tool that a script
// may not call.
func TestForkCLIForegroundLiteralScope(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		command string
		setup   func(*forkCLIDispatcher)
		// rejected is true when a ready shell refuses the call too.
		rejected bool
	}{
		{name: "DuplicateName", command: "coder tool read_file --path a", rejected: true, setup: func(d *forkCLIDispatcher) {
			d.Env.Tools = append(d.Env.Tools, newForkCLITestTool("read_file"))
		}},
		{name: "AttachFileDuplicateName", command: "coder tool attach_file --path a", rejected: true, setup: func(d *forkCLIDispatcher) {
			d.Env.Tools = append(d.Env.Tools, newForkCLITestTool("attach_file"))
		}},
		{name: "Execute", command: "coder tool execute"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, tools := newForkCLIForegroundDispatcher(t, chattool.ExecuteToolName)
			if tc.setup != nil {
				tc.setup(d)
			}
			ready := forkCLITestAdmit(t, d, forkCLIShellReady, tc.command, nil)
			if tc.rejected {
				require.Equal(t, forkCLIForegroundRejected, ready.Kind)
			} else {
				require.Equal(t, forkCLIForegroundScript, ready.Kind)
			}
			stopped := forkCLITestAdmit(t, d, forkCLIShellStopped, tc.command, nil)
			require.Equal(t, forkCLIForegroundRejected, stopped.Kind)
			requireForkCLINoneRan(t, tools)
		})
	}
}

// TestForkCLIForegroundMCPLiteral admits one literal foreground call of a
// tool from an MCP server on the server, in every shell state, under the ID
// the dispatcher binds, whether find_tools activated it or not. That covers
// an MCP server the server connects to and one on the workspace, which the
// server reaches through the agent connection. A call with async_after_ms
// goes to a ready shell.
func TestForkCLIForegroundMCPLiteral(t *testing.T) {
	t.Parallel()
	positive := int64(5000)
	for _, tool := range []struct {
		name   string
		source forkCLISource
	}{
		{"mcp_tool", forkCLISourceMCP},
		{"workspace_mcp_tool", forkCLISourceWorkspaceMCP},
	} {
		for _, shell := range []forkCLIShellState{forkCLIShellReady, forkCLIShellStopped, forkCLIShellDetached} {
			for _, deferred := range []bool{false, true} {
				name := tool.name + "/" + string(shell)
				if deferred {
					name += "/Deferred"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					d, tools := newForkCLIForegroundDispatcher(t, chattool.ExecuteToolName)
					if deferred {
						forkCLITestDefer(d, tool.name)
					}
					snap, err := d.snapshot()
					require.NoError(t, err)
					i := slices.IndexFunc(snap.catalog.Entries, func(e forkCLICatalogEntry) bool { return e.Name == tool.name })
					require.GreaterOrEqual(t, i, 0)
					require.Equal(t, deferred, snap.catalog.Entries[i].Deferred)
					id := snap.catalog.Entries[i].ID
					require.True(t, strings.HasPrefix(id, string(tool.source)+":"), id)

					decision := forkCLITestAdmit(t, d, shell, `coder tool `+tool.name+` --json '{"q":1}'`, nil)
					require.Equal(t, forkCLIForegroundLiteral, decision.Kind)
					require.Equal(t, forkCLIControlServer, decision.Route)
					require.Equal(t, id, decision.Entry.ID)
					require.JSONEq(t, `{"q":1}`, string(decision.Input))

					async := forkCLITestAdmit(t, d, shell, `coder tool `+tool.name+` --json '{}'`, &positive)
					if shell == forkCLIShellReady {
						require.Equal(t, forkCLIForegroundScript, async.Kind)
					} else {
						requireForkCLIRejected(t, async, forkclitool.ErrorUnavailable)
					}
					requireForkCLINoneRan(t, tools)
				})
			}
		}
	}
}

// TestForkCLIForegroundRejects refuses a control action that is not the
// whole foreground command, with or without a shell.
func TestForkCLIForegroundRejects(t *testing.T) {
	t.Parallel()
	zero := int64(0)
	cases := []struct {
		name    string
		command string
		async   *int64
		code    forkclitool.ErrorCode
	}{
		{"Background", "coder tool ask_user_question --question hi &", nil, forkclitool.ErrorStandalone},
		{"BackgroundClient", "coder tool client_tool &", nil, forkclitool.ErrorStandalone},
		{"ImmediateBackground", "coder tool ask_user_question --question hi", &zero, forkclitool.ErrorStandalone},
		{"ImmediateBackgroundClient", `coder tool client_tool --json '{}'`, &zero, forkclitool.ErrorStandalone},
		{"Pipe", "coder tool ask_user_question --question hi | cat", nil, forkclitool.ErrorStandalone},
		{"List", "coder tool create_workspace && echo ok", nil, forkclitool.ErrorStandalone},
		{"Sequence", "ls; coder tool create_workspace", nil, forkclitool.ErrorStandalone},
		{"Subshell", "(coder tool create_workspace)", nil, forkclitool.ErrorStandalone},
		{"Substitution", `echo "$(coder tool ask_user_question --question hi)"`, nil, forkclitool.ErrorStandalone},
		{"Function", "f() { coder tool create_workspace; }; f", nil, forkclitool.ErrorStandalone},
		{"Redirect", "coder tool ask_user_question --question hi > out.txt", nil, forkclitool.ErrorStandalone},
		{"Assignment", "X=1 coder tool create_workspace", nil, forkclitool.ErrorStandalone},
		{"Unknown", "coder tool no_such_tool", nil, forkclitool.ErrorUnknownTool},
		{"JSONStdin", "coder tool ask_user_question --json -", nil, forkclitool.ErrorUsage},
		{"JSONFile", "coder tool ask_user_question --json @input.json", nil, forkclitool.ErrorUsage},
		{"BadFlag", "coder tool ask_user_question --bogus x", nil, forkclitool.ErrorUsage},
		{"MissingInput", "coder tool ask_user_question", nil, forkclitool.ErrorInvalidInput},
		{"WrongType", `coder tool ask_user_question --json '{"question":1}'`, nil, forkclitool.ErrorInvalidInput},
		{"TooLarge", "coder tool ask_user_question --question " + strings.Repeat("a", forkclicommand.MaxCommandBytes), nil, forkclitool.ErrorTooLarge},
		{"TooLargeScript", "echo " + strings.Repeat("a", forkclicommand.MaxCommandBytes) + "; coder tool create_workspace", nil, forkclitool.ErrorTooLarge},
	}
	for name, extra := range map[string][]string{"Shell": {chattool.ExecuteToolName}, "NoShell": nil} {
		for _, tc := range cases {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				d, tools := newForkCLIForegroundDispatcher(t, extra...)
				decision := forkCLITestAdmit(t, d, forkCLIShellReady, tc.command, tc.async)
				requireForkCLIRejected(t, decision, tc.code)
				if tc.code == forkclitool.ErrorInvalidInput {
					// The refusal never quotes the input or the validator.
					fault := map[string]string{"MissingInput": "question is required", "WrongType": "question must be a string"}[tc.name]
					require.Equal(t, askUserQuestionToolName+" input does not match its schema: "+fault+"; run coder tool "+
						askUserQuestionToolName+" --help", decision.Refusal.Message)
				}
				requireForkCLINoneRan(t, tools)
			})
		}
	}
}

// TestForkCLIForegroundTurnRestrictions shows that control follows the
// dispatcher's decision for the turn, so no MCP tool and no tool the turn
// does not offer becomes one.
func TestForkCLIForegroundTurnRestrictions(t *testing.T) {
	t.Parallel()
	standaloneAll := func(forkCLIToolIdentity) forkCLIAuthority { return forkCLIAuthorityStandalone }
	cases := []struct {
		name    string
		setup   func(*forkCLIDispatcher)
		command string
		route   forkCLIControlRoute
		code    forkclitool.ErrorCode
	}{
		{name: "StopAfter", command: "coder tool read_file --path a", route: forkCLIControlServer, setup: func(d *forkCLIDispatcher) {
			d.Env.StopAfterTools = map[string]struct{}{"read_file": {}}
		}},
		{name: "Exclusive", command: "coder tool read_file --path a", route: forkCLIControlServer, setup: func(d *forkCLIDispatcher) {
			d.Env.ExclusiveToolNames = map[string]bool{"read_file": true}
		}},
		{name: "ClassifiedStandalone", command: "coder tool read_file --path a", route: forkCLIControlServer, setup: func(d *forkCLIDispatcher) {
			d.Classify = standaloneAll
		}},
		{
			name: "StandaloneMCP", command: `coder tool mcp_tool --json '{}'`, code: forkclitool.ErrorUnavailable,
			setup: func(d *forkCLIDispatcher) { d.Classify = standaloneAll },
		},
		{
			name: "StandaloneWorkspaceMCP", command: `coder tool workspace_mcp_tool --json '{}'`, code: forkclitool.ErrorUnavailable,
			setup: func(d *forkCLIDispatcher) { d.Classify = standaloneAll },
		},
		{name: "NotOffered", command: "coder tool create_workspace", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) {
			delete(d.Env.BuiltinToolNames, "create_workspace")
		}},
		{name: "Inactive", command: "coder tool create_workspace", code: forkclitool.ErrorUnknownTool, setup: func(d *forkCLIDispatcher) {
			d.Env.ActiveTools = []string{"read_file"}
		}},
		{name: "DuplicateName", command: "coder tool create_workspace", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) {
			d.Env.Tools = append(d.Env.Tools, newForkCLITestTool("create_workspace"))
		}},
		{name: "DuplicateClientName", command: "coder tool client_tool", code: forkclitool.ErrorUnavailable, setup: func(d *forkCLIDispatcher) {
			d.Env.Tools = append(d.Env.Tools, newForkCLITestTool("client_tool"))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, tools := newForkCLIForegroundDispatcher(t)
			tc.setup(d)
			decision := forkCLITestAdmit(t, d, forkCLIShellDetached, tc.command, nil)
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

// TestForkCLIForegroundNoTools refuses discovery when no tool is a coder
// tool command.
func TestForkCLIForegroundNoTools(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		tools []string
	}{
		{"Empty", nil},
		{"OnlyShell", []string{chattool.ExecuteToolName}},
		{"OnlyNative", []string{"attach_file"}},
	} {
		for _, command := range []string{"coder tool", "coder tool list", "coder tool whoami"} {
			t.Run(tc.name+"/"+command, func(t *testing.T) {
				t.Parallel()
				var tools []fantasy.AgentTool
				for _, name := range tc.tools {
					tools = append(tools, newForkCLITestTool(name))
				}
				d := newForkCLITestDispatcher(t, nil, tools...)
				decision := forkCLITestAdmit(t, d, forkCLIShellDetached, command, nil)
				requireForkCLIRejected(t, decision, forkclitool.ErrorUnavailable)
			})
		}
	}
}

// TestForkCLIForegroundControlDeniedToScripts checks that the dispatcher
// refuses every control action on its own, so a script that reaches one
// through a variable, eval or another program still cannot run it.
func TestForkCLIForegroundControlDeniedToScripts(t *testing.T) {
	t.Parallel()
	d, tools := newForkCLIForegroundDispatcher(t, chattool.ExecuteToolName)
	d.Env.StopAfterTools = map[string]struct{}{"read_file": {}}
	snap, err := d.snapshot()
	require.NoError(t, err)
	ctx := testutil.Context(t, testutil.WaitShort)
	var controls []string
	for i, entry := range snap.catalog.Entries {
		if _, control := snap.controlRoute(i); !control {
			continue
		}
		controls = append(controls, entry.Name)
		outcome := d.Dispatch(ctx, forkCLITestGrant(t, d), forkCLITestCallID(entry.ID, `{}`))
		require.Equal(t, forkclitool.CallError, outcome.Result.Status, entry.ID)
		require.NotNil(t, outcome.Result.Error, entry.ID)
		require.Contains(t, []forkclitool.ErrorCode{forkclitool.ErrorStandalone, forkclitool.ErrorUnavailable},
			outcome.Result.Error.Code, entry.ID)
	}
	require.ElementsMatch(t, []string{"read_file", askUserQuestionToolName, "create_workspace", "client_tool"}, controls)
	requireForkCLINoneRan(t, tools)
}
