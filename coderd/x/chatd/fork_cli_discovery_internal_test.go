package chatd

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli"
	"github.com/coder/coder/v2/testutil"
)

// forkCLITestDiscover admits command as discovery on snap in the shell
// state and answers it as the step does. It returns the exit code and the
// output.
func forkCLITestDiscover(t *testing.T, snap *forkCLISnapshot, shell forkCLIShellState, command string) (int, string) {
	t.Helper()
	decision := snap.admitShell(shell, forkCLIShellInput{Command: command, Description: "test"})
	require.Nil(t, decision.Refusal, command)
	require.Equal(t, forkCLIForegroundDiscovery, decision.Kind, command)
	var buf bytes.Buffer
	st := &forkCLIScriptStep{turn: &forkCLITurn{snap: snap, shell: shell}}
	code, handled := forktoolcli.Discover(testutil.Context(t, testutil.WaitShort), &buf, &buf, decision.Invocation, forkCLIServerDiscovery{st: st})
	require.True(t, handled, command)
	return code, buf.String()
}

// forkCLITestListed is the names coder tool list gives on snap.
func forkCLITestListed(t *testing.T, snap *forkCLISnapshot, shell forkCLIShellState) []string {
	t.Helper()
	code, output := forkCLITestDiscover(t, snap, shell, "coder tool list --output json")
	require.Equal(t, forkclitool.ExitOK, code, output)
	return forkCLIListedNames(t, output)
}

func forkCLIListedNames(t *testing.T, output string) []string {
	t.Helper()
	var list forkclitool.ListResult
	require.NoError(t, json.Unmarshal([]byte(output), &list), output)
	names := make([]string, 0, len(list.Tools))
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	return names
}

// TestForkCLIDiscoveryActiveTools answers discovery from the tools the turn
// bound. A tool outside the turn's active tools is not listed, and its help
// fails as the CLI fails for a tool it does not know, in every shell state.
func TestForkCLIDiscoveryActiveTools(t *testing.T) {
	t.Parallel()
	for _, shell := range []forkCLIShellState{forkCLIShellReady, forkCLIShellBuilding, forkCLIShellDetached} {
		t.Run(string(shell), func(t *testing.T) {
			t.Parallel()
			d, tools := newForkCLIForegroundDispatcher(t, chattool.ExecuteToolName)
			d.Env.ActiveTools = []string{chattool.ExecuteToolName, "read_file", "mcp_tool"}
			snap, err := d.snapshot()
			require.NoError(t, err)
			require.Equal(t, []string{"mcp_tool", "read_file"}, forkCLITestListed(t, snap, shell))

			code, output := forkCLITestDiscover(t, snap, shell, "coder tool read_file --help")
			require.Equal(t, forkclitool.ExitOK, code, output)
			require.Contains(t, output, "--path")

			code, output = forkCLITestDiscover(t, snap, shell, "coder tool create_workspace --help")
			require.Equal(t, forkclitool.ErrorUnknownTool.ExitCode(), code)
			require.Equal(t, "coder tool: unknown_tool: no tool named create_workspace is available in this chat\n", output)
			requireForkCLINoneRan(t, tools)
		})
	}
}

// TestForkCLIDiscoveryStep runs coder tool list and help through bash in
// each shell state. The server answers each call with the CLI's output and
// exit code, the same in every state, with the bash hooks only and no
// journal row.
//
//nolint:paralleltest,tparallel // The states run in sequence so their outputs can be compared.
func TestForkCLIDiscoveryStep(t *testing.T) {
	t.Parallel()
	commands := []string{
		"coder tool list",
		"coder tool --help",
		"coder tool read_file --help",
		"coder tool nope --help",
	}
	codes := []int{forkclitool.ExitOK, forkclitool.ExitOK, forkclitool.ExitOK, forkclitool.ErrorUnknownTool.ExitCode()}
	var events []string
	for range commands {
		events = append(events,
			forkCLIToolEvent(agenthooks.EventPreToolUse, chattool.ExecuteToolName),
			forkCLIToolEvent(agenthooks.EventPostToolUse, chattool.ExecuteToolName),
		)
	}
	states := []struct {
		name  string
		conn  bool
		ready bool
	}{
		{name: "Ready", conn: true, ready: true},
		{name: "Building", conn: true},
		{name: "Detached"},
	}
	var first []string
	for _, state := range states {
		t.Run(state.name, func(t *testing.T) {
			opts := forkCLIParkOptions{control: forkCLIControlScope(), ready: state.ready}
			var conn *forkCLIParityConn
			if state.conn {
				conn = &forkCLIParityConn{}
				opts.conn = conn
			}
			for _, command := range commands {
				opts.steps = append(opts.steps, forkCLIBashStep(t, command))
			}
			f := newForkCLIParkFixture(t, opts)
			f.wait(t, database.ChatStatusWaiting)
			require.Len(t, f.streams(), len(commands)+1)
			require.Equal(t, events, f.toolEvents())
			require.Empty(t, f.controlRows(t))
			if conn != nil {
				require.Empty(t, conn.recorded())
			}
			results := f.literalResults(t)
			require.Len(t, results, len(commands))
			var outputs []string
			for i, got := range results {
				require.Equal(t, codes[i], got.ExitCode, "%s: %s", commands[i], got.Output)
				require.NotEmpty(t, got.Output, commands[i])
				outputs = append(outputs, got.Output)
			}
			require.Contains(t, outputs[0], "read_file")
			require.Contains(t, outputs[3], "no tool named nope")
			if first == nil {
				first = outputs
				return
			}
			require.Equal(t, first, outputs)
		})
	}
}

// TestForkCLIDiscoveryTurns builds the real turn environment of chats in
// and out of plan mode, of a read-only root agent and of delegated
// children. Discovery lists only tools the turn may call.
//
//nolint:paralleltest,tparallel // The subtests spawn children onto one shared root, so they run in sequence.
func TestForkCLIDiscoveryTurns(t *testing.T) {
	t.Parallel()
	f := newAgentDefinitionsFixture(t,
		codersdk.Experiments{codersdk.ExperimentForkAgentDefinitions},
		func(database.ChatModelConfig) map[string]string { return nil },
		withInternalTestServerTransportFactory(&aibridgeTestFactory{}))
	ctx := chatdTestContext(t)
	_, err := f.fdb.InsertUserAgentDefinition(ctx, forkdb.InsertUserAgentDefinitionParams{
		OrganizationID: f.root.OrganizationID,
		UserID:         f.root.OwnerID,
		Name:           "readonly",
		Content:        agentDefinitionMarkdown("name: readonly\nreadonly: true", "ROOT-readonly"),
	})
	require.NoError(t, err)
	rootChat := func(t *testing.T, agentType string, planMode bool) database.Chat {
		t.Helper()
		opts := CreateOptions{
			OrganizationID:     f.root.OrganizationID,
			OwnerID:            f.root.OwnerID,
			Title:              "discovery",
			ModelConfigID:      f.root.LastModelConfigID,
			InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("hello")},
		}
		if planMode {
			opts.PlanMode = database.NullChatPlanMode{ChatPlanMode: database.ChatPlanModePlan, Valid: true}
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
		name string
		chat func(*testing.T) database.Chat
		// exact, when set, is the whole list. has and lacks pin a few
		// names of a larger list.
		exact []string
		has   []string
		lacks []string
	}{
		{
			name:  "Root",
			chat:  func(t *testing.T) database.Chat { return rootChat(t, "", false) },
			has:   []string{"spawn_agent", "process_signal", "write_file"},
			lacks: []string{"propose_plan"},
		},
		{
			name:  "PlanMode",
			chat:  func(t *testing.T) database.Chat { return rootChat(t, "", true) },
			has:   []string{"propose_plan", "ask_user_question"},
			lacks: []string{"process_signal", "process_list", "message_agent", "interrupt_agent"},
		},
		{
			name:  "ReadonlyRootAgent",
			chat:  func(t *testing.T) database.Chat { return rootChat(t, "readonly", false) },
			exact: []string{"read_file"},
		},
		{
			name:  "GeneralChild",
			chat:  func(t *testing.T) database.Chat { return child(t, subagentTypeGeneral) },
			exact: []string{"attach_file", "edit_files", "process_list", "process_output", "process_signal", "read_file", "write_file"},
		},
		{
			name:  "ExploreChild",
			chat:  func(t *testing.T) database.Chat { return child(t, subagentTypeExplore) },
			exact: []string{"process_output", "read_file"},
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
			snap, err := (&forkCLIDispatcher{Env: env, Classify: forkCLIBuiltinOnly}).snapshot()
			require.NoError(t, err)
			callable := env.ActiveTools
			if callable == nil {
				for _, tool := range env.Tools {
					callable = append(callable, tool.Info().Name)
				}
			}
			listed := forkCLITestListed(t, snap, forkCLIShellDetached)
			for _, name := range listed {
				require.Contains(t, callable, name, "the turn cannot call %s", name)
			}
			if tc.exact != nil {
				require.Equal(t, tc.exact, listed)
			}
			for _, name := range tc.has {
				require.Contains(t, listed, name)
			}
			for _, name := range tc.lacks {
				require.NotContains(t, listed, name)
			}
		})
	}
}

// TestForkCLICoordinatorMCPConcurrent calls two tools of one MCP server,
// one of them twice, at the same time. An MCP tool is neither serial nor
// keyed, so the calls run at once, as native MCP calls of one step do.
func TestForkCLICoordinatorMCPConcurrent(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	const calls = 3
	var (
		mu  sync.Mutex
		in  int
		met = make(chan struct{})
	)
	run := func(ctx context.Context, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
		mu.Lock()
		in++
		if in == calls {
			close(met)
		}
		mu.Unlock()
		timer := time.NewTimer(testutil.WaitShort)
		defer timer.Stop()
		select {
		case <-met:
			return fantasy.NewTextResponse("ran"), nil
		case <-ctx.Done():
			return fantasy.ToolResponse{}, ctx.Err()
		case <-timer.C:
			return fantasy.ToolResponse{}, xerrors.New("the calls did not run at the same time")
		}
	}
	server := uuid.New()
	a, b := newForkCLITestTool("mcp_a"), newForkCLITestTool("mcp_b")
	a.run, b.run = run, run
	toolA := forkCLITestMCPTool{forkCLIFakeTool: a, serverID: server}
	toolB := forkCLITestMCPTool{forkCLIFakeTool: b, serverID: server}
	c := newForkCLITestCoordinator(t, newForkCLITestDispatcher(t, nil, toolA, toolB), calls)

	outcomes := []<-chan forkCLIOutcome{
		goForkCLICall(ctx, c, forkCLITestCallID(toolA.id(), `{}`)),
		goForkCLICall(ctx, c, forkCLITestCallID(toolA.id(), `{}`)),
		goForkCLICall(ctx, c, forkCLITestCallID(toolB.id(), `{}`)),
	}
	for _, done := range outcomes {
		outcome := testutil.RequireReceive(ctx, t, done)
		require.Equal(t, forkclitool.CallCompleted, outcome.Result.Status, outcome.Result)
	}
	require.Len(t, a.calls(), 2)
	require.Len(t, b.calls(), 1)
}

// TestForkCLILiteralStepMCP runs one literal MCP call through bash. The
// server runs it under the MCP tool's name, with its hooks and its journal
// row. A call whose lease another worker takes ends uncertain, since an MCP
// call is not safe to replay.
func TestForkCLILiteralStepMCP(t *testing.T) {
	t.Parallel()
	command := `coder tool mcp_tool --json '{"q":1}'`
	t.Run("Completed", func(t *testing.T) {
		t.Parallel()
		tool := forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool("mcp_tool"), serverID: uuid.New()}
		f := newForkCLIParkFixture(t, forkCLIParkOptions{
			conn:    &forkCLIParityConn{},
			ready:   true,
			control: forkCLIControlScope(),
			mcp:     []fantasy.AgentTool{tool},
			steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, command)},
		})
		f.wait(t, database.ChatStatusWaiting)
		require.Equal(t, []string{
			forkCLIToolEvent(agenthooks.EventPreToolUse, chattool.ExecuteToolName),
			forkCLIToolEvent(agenthooks.EventPreToolUse, "mcp_tool"),
			forkCLIToolEvent(agenthooks.EventPostToolUse, "mcp_tool"),
			forkCLIToolEvent(agenthooks.EventPostToolUse, chattool.ExecuteToolName),
		}, f.toolEvents())
		rows := f.controlRows(t)
		require.Len(t, rows, 1)
		require.True(t, strings.HasPrefix(rows[0].ToolID, "mcp:"), rows[0].ToolID)
		require.False(t, rows[0].ReplaySafe)
		require.Equal(t, string(forkclitool.EventCompleted), rows[0].State)
		got := f.literalResult(t)
		require.Equal(t, forkclitool.ExitOK, got.ExitCode)
		require.Contains(t, got.Output, "ran mcp_tool")
		require.Equal(t, []string{`{"q":1}`}, tool.calls())
	})
	t.Run("Lost", func(t *testing.T) {
		t.Parallel()
		started := make(chan struct{}, 1)
		canceled := make(chan error, 1)
		tool := forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool("mcp_tool"), serverID: uuid.New()}
		tool.run = func(ctx context.Context, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			started <- struct{}{}
			<-ctx.Done()
			canceled <- ctx.Err()
			return fantasy.ToolResponse{}, ctx.Err()
		}
		f := newForkCLIParkFixture(t, forkCLIParkOptions{
			conn:    &forkCLIParityConn{},
			ready:   true,
			control: forkCLIControlScope(),
			mcp:     []fantasy.AgentTool{tool},
			steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, command)},
		})
		testutil.RequireReceive(f.ctx, t, started)
		rows := f.controlRows(t)
		require.Len(t, rows, 1)
		require.False(t, rows[0].ReplaySafe)
		f.takeLease(t, rows[0])
		require.ErrorIs(t, testutil.RequireReceive(f.ctx, t, canceled), context.Canceled)

		f.wait(t, database.ChatStatusWaiting)
		got := f.literalResult(t)
		require.Equal(t, forkclitool.ExitToolError, got.ExitCode)
		require.Contains(t, got.Output, "the outcome of the call could not be recorded")
		require.Len(t, tool.calls(), 1)
	})
}

// TestForkCLILiteralStepWorkspaceMCP runs one literal call of a workspace
// MCP tool through bash. The server calls the tool through the agent
// connection, as read_file does, so a ready shell, a building workspace and
// an agent without the bridged route all get the tool's own result, with
// its hooks and its journal row.
func TestForkCLILiteralStepWorkspaceMCP(t *testing.T) {
	t.Parallel()
	const tool = "workspace__echo"
	dialErr := xerrors.New("the agent is unreachable")
	cases := []struct {
		name string
		// unbridged dials the agent as one without the bridged route.
		unbridged bool
		ready     bool
		dialErr   error
	}{
		{name: "Ready", ready: true},
		{name: "Building", dialErr: dialErr},
		{name: "Unbridged", ready: true, unbridged: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parity := &forkCLIParityConn{}
			var conn workspacesdk.AgentConn = parity
			if tc.unbridged {
				conn = &forkCLIE2EUnbridgedConn{AgentConn: parity}
			}
			f := newForkCLIParkFixture(t, forkCLIParkOptions{
				conn:         conn,
				ready:        tc.ready,
				dialErr:      tc.dialErr,
				control:      forkCLIControlScope(),
				script:       true,
				workspaceMCP: "workspace",
				steps:        [][]chattest.AnthropicChunk{forkCLIBashStep(t, `coder tool `+tool+` --json '{"q":1}'`)},
			})
			f.wait(t, database.ChatStatusWaiting)
			require.Equal(t, []string{
				forkCLIToolEvent(agenthooks.EventPreToolUse, chattool.ExecuteToolName),
				forkCLIToolEvent(agenthooks.EventPreToolUse, tool),
				forkCLIToolEvent(agenthooks.EventPostToolUse, tool),
				forkCLIToolEvent(agenthooks.EventPostToolUse, chattool.ExecuteToolName),
			}, f.toolEvents())
			rows := f.controlRows(t)
			require.Len(t, rows, 1)
			require.Equal(t, string(forkCLISourceWorkspaceMCP)+":workspace/"+tool, rows[0].ToolID)
			require.False(t, rows[0].ReplaySafe)
			require.Equal(t, string(forkclitool.EventCompleted), rows[0].State)
			got := f.literalResult(t)
			if tc.dialErr != nil {
				require.Equal(t, forkclitool.ExitToolError, got.ExitCode, got.Output)
				require.Contains(t, got.Output, "workspace connection failed")
				require.Contains(t, got.Output, dialErr.Error())
				require.Empty(t, parity.recorded())
				return
			}
			require.Equal(t, forkclitool.ExitOK, got.ExitCode, got.Output)
			require.Contains(t, got.Output, "echoed")
			require.Equal(t, []string{"mcp " + tool + ` {"q":1}`}, parity.recorded())
		})
	}
}

// TestForkCLILiteralStepDeferredMCP calls an org MCP tool and a workspace
// MCP tool that find_tools never activated. The CLI has no find_tools, so
// list shows both as deferred without pointing at it, and a literal call of
// each runs on the server, with a ready shell and on an agent without the
// bridged route alike.
func TestForkCLILiteralStepDeferredMCP(t *testing.T) {
	t.Parallel()
	const (
		orgTool       = "mcp_tool"
		workspaceTool = "workspace__echo"
	)
	for _, unbridged := range []bool{false, true} {
		name := "Ready"
		if unbridged {
			name = "Unbridged"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			parity := &forkCLIParityConn{}
			var conn workspacesdk.AgentConn = parity
			if unbridged {
				conn = &forkCLIE2EUnbridgedConn{AgentConn: parity}
			}
			tool := forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool(orgTool), serverID: uuid.New()}
			f := newForkCLIParkFixture(t, forkCLIParkOptions{
				conn:         conn,
				ready:        true,
				control:      forkCLIControlScope(),
				script:       true,
				mcp:          []fantasy.AgentTool{tool},
				deferMCP:     true,
				workspaceMCP: "workspace",
				steps: [][]chattest.AnthropicChunk{
					forkCLIBashStep(t, "coder tool list"),
					forkCLIBashStep(t, "coder tool list --output json"),
					forkCLIBashStep(t, `coder tool `+orgTool+` --json '{"q":1}'`),
					forkCLIBashStep(t, `coder tool `+workspaceTool+` --json '{"q":1}'`),
				},
			})
			f.wait(t, database.ChatStatusWaiting)
			require.Equal(t, []string{
				forkCLIToolEvent(agenthooks.EventPreToolUse, chattool.ExecuteToolName),
				forkCLIToolEvent(agenthooks.EventPostToolUse, chattool.ExecuteToolName),
				forkCLIToolEvent(agenthooks.EventPreToolUse, chattool.ExecuteToolName),
				forkCLIToolEvent(agenthooks.EventPostToolUse, chattool.ExecuteToolName),
				forkCLIToolEvent(agenthooks.EventPreToolUse, chattool.ExecuteToolName),
				forkCLIToolEvent(agenthooks.EventPreToolUse, orgTool),
				forkCLIToolEvent(agenthooks.EventPostToolUse, orgTool),
				forkCLIToolEvent(agenthooks.EventPostToolUse, chattool.ExecuteToolName),
				forkCLIToolEvent(agenthooks.EventPreToolUse, chattool.ExecuteToolName),
				forkCLIToolEvent(agenthooks.EventPreToolUse, workspaceTool),
				forkCLIToolEvent(agenthooks.EventPostToolUse, workspaceTool),
				forkCLIToolEvent(agenthooks.EventPostToolUse, chattool.ExecuteToolName),
			}, f.toolEvents())

			results := f.literalResults(t)
			require.Len(t, results, 4)
			for _, got := range results {
				require.Equal(t, forkclitool.ExitOK, got.ExitCode, got.Output)
			}
			require.Contains(t, results[0].Output, orgTool)
			require.Contains(t, results[0].Output, workspaceTool)
			require.NotContains(t, results[0].Output, chattool.FindToolsName)
			// The full list passes the script route's output limit, which
			// cuts a long summary, so each entry is checked as text.
			for _, name := range []string{orgTool, workspaceTool} {
				_, entry, ok := strings.Cut(results[1].Output, `"name": "`+name+`"`)
				require.True(t, ok, results[1].Output)
				entry, _, _ = strings.Cut(entry, "}")
				require.Contains(t, entry, `"deferred": true`, results[1].Output)
			}
			require.Contains(t, results[2].Output, "ran "+orgTool)
			require.Contains(t, results[3].Output, "echoed")

			var ids []string
			for _, row := range f.controlRows(t) {
				require.Equal(t, string(forkclitool.EventCompleted), row.State, row.ToolID)
				ids = append(ids, row.ToolID)
			}
			require.Len(t, ids, 2)
			require.Contains(t, ids, string(forkCLISourceWorkspaceMCP)+":workspace/"+workspaceTool)
			require.True(t, slices.ContainsFunc(ids, func(id string) bool { return strings.HasPrefix(id, "mcp:") }), ids)
			require.Equal(t, []string{`{"q":1}`}, tool.calls())
			require.Equal(t, []string{"mcp " + workspaceTool + ` {"q":1}`}, parity.recorded())
		})
	}
}

// TestForkCLIDiscoveryStepWhoami runs coder tool whoami through bash in
// each shell state. The server answers it with the chat's grant, which
// names no process, no expiry and no capability, since no process runs the
// call.
func TestForkCLIDiscoveryStepWhoami(t *testing.T) {
	t.Parallel()
	states := []struct {
		name  string
		conn  bool
		ready bool
	}{
		{name: "Ready", conn: true, ready: true},
		{name: "Building", conn: true},
		{name: "Detached"},
	}
	for _, state := range states {
		t.Run(state.name, func(t *testing.T) {
			t.Parallel()
			opts := forkCLIParkOptions{
				control: forkCLIControlScope(),
				ready:   state.ready,
				steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, "coder tool whoami --output json")},
			}
			var conn *forkCLIParityConn
			if state.conn {
				conn = &forkCLIParityConn{}
				opts.conn = conn
			}
			f := newForkCLIParkFixture(t, opts)
			f.wait(t, database.ChatStatusWaiting)
			require.Equal(t, []string{
				forkCLIToolEvent(agenthooks.EventPreToolUse, chattool.ExecuteToolName),
				forkCLIToolEvent(agenthooks.EventPostToolUse, chattool.ExecuteToolName),
			}, f.toolEvents())
			require.Empty(t, f.controlRows(t))
			if conn != nil {
				require.Empty(t, conn.recorded())
			}
			got := f.literalResult(t)
			require.Equal(t, forkclitool.ExitOK, got.ExitCode, got.Output)
			var whoami forkclitool.Whoami
			require.NoError(t, json.Unmarshal([]byte(got.Output), &whoami), got.Output)
			require.Equal(t, f.chat.ID, whoami.Grant.ChatID)
			require.Equal(t, f.chat.OwnerID, whoami.Grant.ActorID)
			require.Equal(t, f.chat.OrganizationID, whoami.Grant.OrganizationID)
			require.Equal(t, f.chat.WorkspaceID.UUID, whoami.Grant.WorkspaceID)
			require.Equal(t, f.chat.AgentID.UUID, whoami.Grant.AgentID)
			require.NotEmpty(t, whoami.Grant.PolicyDigest)
			require.NotEmpty(t, whoami.Grant.ParentCallID)
			require.Empty(t, whoami.Grant.ProcessID)
			require.True(t, whoami.Grant.ExpiresAt.IsZero())
			require.Empty(t, whoami.Capabilities)
		})
	}
}
