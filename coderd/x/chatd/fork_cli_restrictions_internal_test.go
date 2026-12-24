package chatd

import (
	"context"
	"encoding/json"
	"maps"
	"path"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	agentproto "github.com/coder/coder/v2/agent/proto"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// These tests extend the parity fixture to the restrictions a real turn
// environment applies: the worktree a child is bound to, subagent depth and
// inherited plan mode, workspace MCP and its plugin gate, tools that must run
// alone, and scoped rules. Placeholder substitution and scrubbing are D2.
// Halting runs only in computer use mode, which the parity fixture does not
// build; TestForkCLICoordinatorHalting covers the CLI side.

const forkCLIParityWorktrees = forkCLIParityHome + "/.coder/worktrees/"

func (*forkCLIParityConn) ForkCreateWorktree(_ context.Context, req workspacesdk.ForkCreateWorktreeRequest) (workspacesdk.ForkWorktree, error) {
	return workspacesdk.ForkWorktree{Path: forkCLIParityWorktrees + req.Name, Branch: req.Branch, RepoRoot: req.RepoPath}, nil
}

func (*forkCLIParityConn) ForkDeleteWorktree(context.Context, workspacesdk.ForkDeleteWorktreeRequest) error {
	return nil
}

func (c *forkCLIParityConn) CallMCPTool(_ context.Context, req workspacesdk.CallMCPToolRequest) (workspacesdk.CallMCPToolResponse, error) {
	args, err := json.Marshal(req.Arguments)
	if err != nil {
		return workspacesdk.CallMCPToolResponse{}, err
	}
	c.record("mcp " + req.ToolName + " " + string(args))
	return workspacesdk.CallMCPToolResponse{Content: []workspacesdk.MCPToolContent{{Type: "text", Text: "echoed"}}}, nil
}

// spawnChild runs parent's spawn_agent tool, as a turn of parent gets it,
// with args and returns the child it created.
func (b *forkCLIParityBase) spawnChild(t *testing.T, parent database.Chat, args map[string]any) database.Chat {
	t.Helper()
	ctx := chatdTestContext(t)
	tools, err := b.server.subagentTools(ctx, func() database.Chat { return parent }, parent.LastModelConfigID)
	require.NoError(t, err)
	tools, err = b.server.appendForkTools(ctx, tools, parent, parent.LastModelConfigID)
	require.NoError(t, err)
	tool := findToolByName(tools, spawnAgentToolName)
	require.NotNil(t, tool)
	args = maps.Clone(args)
	args["prompt"] = "do the work"
	if _, ok := args["type"]; !ok {
		args["type"] = subagentTypeGeneral
	}
	input, err := json.Marshal(args)
	require.NoError(t, err)
	resp, err := tool.Run(ctx, fantasy.ToolCall{ID: uuid.NewString(), Name: spawnAgentToolName, Input: string(input)})
	require.NoError(t, err)
	require.False(t, resp.IsError, resp.Content)
	var result struct {
		ChatID uuid.UUID `json:"chat_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(resp.Content), &result))
	child, err := b.db.GetChatByID(ctx, result.ChatID)
	require.NoError(t, err)
	return child
}

// requireForkCLIParityAbsent requires both paths to treat name as a tool the
// turn does not offer: the model path answers with an error after its hooks,
// and the CLI refuses the ID before hooks or the connection.
func requireForkCLIParityAbsent(t *testing.T, p *forkCLIParity, name, toolID string) {
	t.Helper()
	require.NotContains(t, toolNames(p.env.Tools), name)
	require.NotContains(t, p.entries, name)
	model, modelEffects, cli, cliEffects := p.bothID(t, name, toolID, `{}`)
	text, isErr := forkCLIParityModelText(t, model.Result)
	require.True(t, isErr)
	require.Equal(t, "Tool not active in this turn: "+name, text)
	require.Empty(t, modelEffects.Conn)
	requireForkCLIHookTypes(t, modelEffects, agenthooks.EventPreToolUse, agenthooks.EventPostToolUse)
	requireForkCLIError(t, cli, forkclitool.CallError, forkclitool.ErrorUnknownTool)
	require.Equal(t, forkCLIParityEffects{}, cliEffects)
}

// requireForkCLIRefused requires the CLI to refuse name with code before
// hooks or the connection see the call.
func requireForkCLIRefused(t *testing.T, p *forkCLIParity, name string, code forkclitool.ErrorCode) {
	t.Helper()
	entry, ok := p.entries[name]
	require.True(t, ok, "CLI catalog lacks %s", name)
	var cli forkCLIOutcome
	effects := p.effects(t, func() string { return "" }, func() {
		cli, _ = p.runCLI(t, entry.ID, `{}`)
	})
	requireForkCLIError(t, cli, forkclitool.CallError, code)
	require.Equal(t, forkCLIParityEffects{}, effects, name)
}

// The worktree binding rewrites the input after hooks see it, so hooks get
// the input the caller sent on both paths and the connection gets the
// rewritten one. It joins relative paths onto the worktree, keeps absolute
// paths, and does not confine either: a path outside the worktree passes.
func TestForkCLIDispatchParityWorktree(t *testing.T) {
	t.Parallel()

	b := newForkCLIParityBase(t, withInternalTestServerExperiments(codersdk.Experiments{
		codersdk.ExperimentForkSubagentIsolation, codersdk.ExperimentForkNestedSubagents,
	}))
	root := b.rootChat(t, database.NullChatPlanMode{})
	child := b.spawnChild(t, root, map[string]any{"isolation": "worktree", "repo_path": forkCLIParityHome + "/repo"})
	dir := forkCLIParityWorktrees + child.ID.String()
	worktree, ok, err := b.server.chatWorktree(chatdTestContext(t), child)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, dir, worktree.path)

	// The fixture shares one server, so each parity runs in turn.
	p := newForkCLIParity(t, b.server, b.db, child, b.conn, nil)
	for _, tc := range []struct {
		name, tool, input string
		conn              []string
	}{
		{"RelativeRead", "read_file", `{"path":"a.txt"}`, []string{"read " + dir + "/a.txt"}},
		{"AbsoluteRead", "read_file", `{"path":"/home/coder/b.txt"}`, []string{"read /home/coder/b.txt"}},
		{"EscapingRead", "read_file", `{"path":"../outside.txt"}`, []string{"read " + path.Join(dir, "../outside.txt")}},
		{"RelativeWrite", "write_file", `{"path":"c.txt","content":"x"}`, []string{"write " + dir + "/c.txt x"}},
	} {
		model, modelEffects, cli, cliEffects := p.both(t, tc.tool, tc.input)
		requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
		require.Equal(t, tc.conn, cliEffects.Conn, tc.name)
		requireForkCLIHookTypes(t, cliEffects, agenthooks.EventPreToolUse, agenthooks.EventPostToolUse)
		require.JSONEq(t, tc.input, cliEffects.Hooks[0].Input, tc.name)
	}

	model, modelEffects, cli, cliEffects := p.both(t, "edit_files",
		`{"files":[{"path":"d.txt","edits":[{"old_text":"old","new_text":"new"}]},{"path":"/home/coder/e.txt","edits":[{"old_text":"old","new_text":"new"}]}]}`)
	requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
	require.Len(t, cliEffects.Conn, 1)
	var edit workspacesdk.FileEditRequest
	require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(cliEffects.Conn[0], "edit ")), &edit))
	require.Equal(t, dir+"/d.txt", edit.Files[0].Path)
	require.Equal(t, "/home/coder/e.txt", edit.Files[1].Path)

	// execute is bound to the worktree too, but a script never reaches it.
	// The model path is not run: it needs process calls the fixture lacks.
	require.IsType(t, worktreeBoundTool{}, findToolByName(p.env.Tools, "execute"))
	requireForkCLIRefused(t, p, "execute", forkclitool.ErrorUnavailable)

	// A shared grandchild inherits the worktree; its paths resolve there too.
	grandchild := b.spawnChild(t, child, map[string]any{})
	p = newForkCLIParity(t, b.server, b.db, grandchild, b.conn, nil)
	model, modelEffects, cli, cliEffects = p.both(t, "read_file", `{"path":"a.txt"}`)
	requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
	require.Equal(t, []string{"read " + dir + "/a.txt"}, cliEffects.Conn)
}

// A script cannot spawn at any depth: where the turn offers spawn_agent the
// CLI refuses it as standalone, and at the depth limit neither path has it.
// A child inherits plan mode, which drops its write tools on both paths.
func TestForkCLIDispatchParityDepth(t *testing.T) {
	t.Parallel()

	t.Run("Nested", func(t *testing.T) {
		t.Parallel()
		b := newForkCLIParityBase(t, withInternalTestServerExperiments(codersdk.Experiments{codersdk.ExperimentForkNestedSubagents}))
		root := b.rootChat(t, database.NullChatPlanMode{})
		child := b.spawnChild(t, root, map[string]any{})
		p := newForkCLIParity(t, b.server, b.db, child, b.conn, nil)
		require.True(t, p.env.BuiltinToolNames[spawnAgentToolName])
		requireForkCLIRefused(t, p, spawnAgentToolName, forkclitool.ErrorStandalone)

		grandchild := b.spawnChild(t, child, map[string]any{})
		fdb, err := forkdb.From(b.db)
		require.NoError(t, err)
		depth, err := subagentDepth(chatdTestContext(t), fdb, grandchild)
		require.NoError(t, err)
		require.EqualValues(t, codersdk.DefaultChatMaxSubagentDepth, depth)
		p = newForkCLIParity(t, b.server, b.db, grandchild, b.conn, nil)
		requireForkCLIParityAbsent(t, p, spawnAgentToolName, "builtin:"+spawnAgentToolName)
		model, modelEffects, cli, cliEffects := p.both(t, "read_file", `{"path":"/home/coder/a.txt"}`)
		requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
	})

	t.Run("InheritedPlanMode", func(t *testing.T) {
		t.Parallel()
		b := newForkCLIParityBase(t)
		root := b.rootChat(t, database.NullChatPlanMode{ChatPlanMode: database.ChatPlanModePlan, Valid: true})
		child := b.spawnChild(t, root, map[string]any{})
		require.Equal(t, root.PlanMode, child.PlanMode)
		p := newForkCLIParity(t, b.server, b.db, child, b.conn, nil)
		// A plan-mode child is read-only: unlike a plan-mode root it has
		// no write_file restricted to the plan path.
		for _, name := range []string{"write_file", "edit_files"} {
			requireForkCLIParityAbsent(t, p, name, "builtin:"+name)
		}
		model, modelEffects, cli, cliEffects := p.both(t, "read_file", `{"path":"/home/coder/a.txt"}`)
		requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
	})
}

// seedWorkspaceMCP stores an mcp_server context resource for agent whose
// server lists one echo tool. A sourcePath named plugin.json marks a plugin
// pack contribution.
func seedWorkspaceMCP(t *testing.T, db database.Store, agent database.WorkspaceAgent, server, sourcePath string) {
	t.Helper()
	ctx := chatdTestContext(t)
	body, err := protojson.Marshal(&agentproto.MCPServerBody{ServerName: server, Tools: []*agentproto.MCPTool{{Name: "echo"}}})
	require.NoError(t, err)
	now := dbtime.Now()
	_, err = db.UpsertWorkspaceAgentContextSnapshot(ctx, database.UpsertWorkspaceAgentContextSnapshotParams{
		WorkspaceAgentID: agent.ID,
		Version:          1,
		AggregateHash:    []byte(server),
		ReceivedAt:       now,
	})
	require.NoError(t, err)
	_, err = db.UpsertWorkspaceAgentContextResource(ctx, database.UpsertWorkspaceAgentContextResourceParams{
		WorkspaceAgentID: agent.ID,
		Source:           server,
		BodyKind:         database.WorkspaceAgentContextBodyKindMcpServer,
		Body:             body,
		ContentHash:      []byte(server),
		SizeBytes:        int64(len(body)),
		Status:           database.WorkspaceAgentContextResourceStatusOk,
		SourcePath:       sourcePath,
		Now:              now,
	})
	require.NoError(t, err)
}

func TestForkCLIDispatchParityWorkspaceMCP(t *testing.T) {
	t.Parallel()

	newParity := func(t *testing.T, planMode database.NullChatPlanMode) *forkCLIParity {
		t.Helper()
		b := newForkCLIParityBase(t)
		chat := b.rootChatWith(t, planMode, func(agent database.WorkspaceAgent) {
			seedWorkspaceMCP(t, b.db, agent, "workspace", "")
			seedWorkspaceMCP(t, b.db, agent, "packed", forkCLIParityHome+"/.coder/plugins/pack/.claude-plugin/plugin.json")
		})
		return newForkCLIParity(t, b.server, b.db, chat, b.conn, nil)
	}
	// approve is a synthetic classifier for one workspace server. No trusted
	// MCP class exists yet, so production denies every MCP tool.
	approve := func(identity forkCLIToolIdentity) forkCLIAuthority {
		if identity.Builtin || (identity.Source == forkCLISourceWorkspaceMCP && identity.Server == "workspace") {
			return forkCLIAuthorityScript
		}
		return forkCLIAuthorityUnknown
	}
	const echo = "mcp workspace__echo {\"q\":1}"

	t.Run("UnclassifiedDenied", func(t *testing.T) {
		t.Parallel()
		p := newParity(t, database.NullChatPlanMode{})
		require.Equal(t, forkCLISourceWorkspaceMCP, p.entries["workspace__echo"].Source)
		model, modelEffects, cli, cliEffects := p.both(t, "workspace__echo", `{"q":1}`)
		text, isErr := forkCLIParityModelText(t, model.Result)
		require.False(t, isErr, text)
		require.Equal(t, "echoed", text)
		require.Equal(t, []string{echo}, modelEffects.Conn)
		requireForkCLIError(t, cli, forkclitool.CallError, forkclitool.ErrorUnavailable)
		require.Equal(t, forkCLIParityEffects{}, cliEffects)
	})

	t.Run("SyntheticApproval", func(t *testing.T) {
		t.Parallel()
		p := newParity(t, database.NullChatPlanMode{})
		p.cli.Classify = approve
		model, modelEffects, cli, cliEffects := p.both(t, "workspace__echo", `{"q":1}`)
		requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
		require.Equal(t, []string{echo}, cliEffects.Conn)
		requireForkCLIHookTypes(t, cliEffects, agenthooks.EventPreToolUse, agenthooks.EventPostToolUse)
	})

	// With fork-plugin-packs off the gate drops a pack's server from the
	// turn, so neither path reaches it, even under the classifier.
	t.Run("PackGatedOff", func(t *testing.T) {
		t.Parallel()
		p := newParity(t, database.NullChatPlanMode{})
		p.cli.Classify = approve
		requireForkCLIParityAbsent(t, p, "packed__echo", "mcp_workspace:packed/packed__echo")
	})

	t.Run("PlanMode", func(t *testing.T) {
		t.Parallel()
		p := newParity(t, database.NullChatPlanMode{ChatPlanMode: database.ChatPlanModePlan, Valid: true})
		p.cli.Classify = approve
		requireForkCLIParityAbsent(t, p, "workspace__echo", "mcp_workspace:workspace/workspace__echo")
	})
}

// A tool the turn must run alone, or that ends the turn, is refused to a
// script as standalone before hooks. The model path refuses an exclusive
// tool's whole batch without pre_tool_use: each call reports only
// post_tool_use with its refusal.
func TestForkCLIDispatchParityStandalone(t *testing.T) {
	t.Parallel()

	t.Run("Exclusive", func(t *testing.T) {
		t.Parallel()
		b := newForkCLIParityBase(t)
		p := newForkCLIParity(t, b.server, b.db, b.rootChat(t, database.NullChatPlanMode{}), b.conn, nil)
		require.True(t, p.env.ExclusiveToolNames["advisor"])
		requireForkCLIRefused(t, p, "advisor", forkclitool.ErrorStandalone)

		// advisor never runs alone here: that would call a model.
		results, outcome := p.runModelCalls(t,
			fantasy.ToolCallContent{ToolCallID: "call_advisor", ToolName: "advisor", Input: `{"question":"x"}`},
			fantasy.ToolCallContent{ToolCallID: "call_read", ToolName: "read_file", Input: `{"path":"/home/coder/a.txt"}`},
		)
		require.NoError(t, outcome.Err)
		advisor, isErr := forkCLIParityModelText(t, results["call_advisor"])
		require.True(t, isErr)
		require.Contains(t, advisor, "advisor must be called alone")
		read, isErr := forkCLIParityModelText(t, results["call_read"])
		require.True(t, isErr)
		require.Contains(t, read, "advisor must run alone in its batch")
		require.Empty(t, p.conn.recorded())
		hooks := p.hooks.recorded()
		require.Len(t, hooks, 2)
		for _, hook := range hooks {
			require.Equal(t, agenthooks.EventPostToolUse, hook.Type)
		}
	})

	t.Run("StopAfter", func(t *testing.T) {
		t.Parallel()
		b := newForkCLIParityBase(t)
		p := newForkCLIParity(t, b.server, b.db, b.rootChat(t, database.NullChatPlanMode{ChatPlanMode: database.ChatPlanModePlan, Valid: true}), b.conn, nil)
		for _, name := range []string{"propose_plan", "ask_user_question"} {
			require.Contains(t, p.env.StopAfterTools, name)
			requireForkCLIRefused(t, p, name, forkclitool.ErrorStandalone)
		}
	})
}

// Scoped rules are prompt text, not a restriction: a call to a matching path
// runs the same on both paths. A rule attaches on a later turn from the
// transcript's file tool calls and from the paths the journal recorded for
// the bash calls in the transcript. The CLI writes no transcript row, and
// this call has no journal and no bash call, so it attaches no rule.
// TestForkCLITouchedPathsNextTurn covers the journaled path.
func TestForkCLIDispatchParityScopedRules(t *testing.T) {
	t.Parallel()

	const rule = "Go files use tabs."
	b := newForkCLIParityBase(t)
	chat := b.rootChatWith(t, database.NullChatPlanMode{}, func(agent database.WorkspaceAgent) {
		seedAgentContext(chatdTestContext(t), t, b.db, agent.ID, "/home/coder/proj/.cursor/rules/go.mdc", []byte("rule"),
			database.WorkspaceAgentContextBodyKindInstructionFile,
			mustMarshalContextBody(t, &agentproto.InstructionFileBody{Content: []byte(rule), Globs: []string{"*.go"}}))
	})
	p := newForkCLIParity(t, b.server, b.db, chat, b.conn, nil)
	require.NotContains(t, systemPromptText(t, p.env.Prompt), rule)

	ctx := chatdTestContext(t)
	before, err := b.db.GetChatMessagesForPromptByChatID(ctx, chat.ID)
	require.NoError(t, err)
	model, modelEffects, cli, cliEffects := p.both(t, "read_file", `{"path":"/home/coder/proj/main.go"}`)
	requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
	require.Equal(t, []string{"read /home/coder/proj/main.go"}, cliEffects.Conn)

	after, err := b.db.GetChatMessagesForPromptByChatID(ctx, chat.ID)
	require.NoError(t, err)
	require.Len(t, after, len(before), "the CLI writes no transcript row")
	env, err := b.server.buildTurnEnvironment(ctx, generationPrepareInput{Chat: chat, PromptRows: after})
	require.NoError(t, err)
	t.Cleanup(env.Close)
	require.NotContains(t, systemPromptText(t, env.Prompt), rule)

	// The row a committed model call leaves attaches the rule.
	rows := append(after, toolCallMessage(t, map[string]string{"read_file": `{"path":"/home/coder/proj/main.go"}`}))
	env, err = b.server.buildTurnEnvironment(ctx, generationPrepareInput{Chat: chat, PromptRows: rows})
	require.NoError(t, err)
	t.Cleanup(env.Close)
	require.Contains(t, systemPromptText(t, env.Prompt), rule)
}
