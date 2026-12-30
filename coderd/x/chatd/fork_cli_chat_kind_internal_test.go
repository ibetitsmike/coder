package chatd

import (
	"context"
	"encoding/json"
	"io"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	agentproto "github.com/coder/coder/v2/agent/proto"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// These tests extend the parity fixture to the chat kinds that narrow a
// turn's tools: Explore chats, plan mode, plugin packs and custom agents.
// They classify with forkCLIClassifyTool, the production classifier, so a
// denial comes from the restriction of the chat and not from the classifier.
// Each denied tool is paired with a tool the same turn allows. The children
// of one base share its server and connection, so they run in turn.

const (
	forkCLIChatKindRead    = `{"path":"/home/coder/a.txt"}`
	forkCLIChatKindProcess = `{"process_id":"proc-1","wait_timeout":"0s"}`
)

// forkCLIChatKindConn adds to the parity connection what these chats need:
// process_output, recorded like the other calls, and a workspace without
// pack markers, so building the turn writes the packs of the chat to it.
type forkCLIChatKindConn struct {
	workspacesdk.AgentConn
	record func(string)
}

func (c forkCLIChatKindConn) ProcessOutput(_ context.Context, id string, _ *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
	c.record("process_output " + id)
	exitCode := 0
	return workspacesdk.ProcessOutputResponse{Output: "done\n", ExitCode: &exitCode}, nil
}

func (forkCLIChatKindConn) ReadFile(context.Context, string, int64, int64) (io.ReadCloser, string, error) {
	return nil, "", xerrors.New("no such file")
}

func newForkCLIChatKindBase(t *testing.T, experiments ...codersdk.Experiment) *forkCLIParityBase {
	t.Helper()
	b := newForkCLIParityBase(t, withInternalTestServerExperiments(append(codersdk.Experiments{}, experiments...)))
	b.conn.AgentConn = forkCLIChatKindConn{record: b.conn.record}
	return b
}

func (b *forkCLIParityBase) chatKindParity(t *testing.T, chat database.Chat) *forkCLIParity {
	t.Helper()
	p := newForkCLIParity(t, b.server, b.db, chat, b.conn, nil)
	p.cli.Classify = forkCLIClassifyTool
	return p
}

// chatKindMCP registers an org MCP server whose echo tool answers "echoed".
func (b *forkCLIParityBase) chatKindMCP(t *testing.T, slug string, allowInPlanMode bool) (uuid.UUID, *atomic.Int32) {
	t.Helper()
	return b.mcpServer(t, b.org.ID, slug, allowInPlanMode,
		&mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "echoed"}}})
}

// requireForkCLIChatKindAllowed requires both paths to run the call the same
// way, with its hooks, and to make the connection calls conn.
func requireForkCLIChatKindAllowed(t *testing.T, p *forkCLIParity, name, input string, conn ...string) {
	t.Helper()
	model, modelEffects, cli, cliEffects := p.both(t, name, input)
	requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
	require.ElementsMatch(t, conn, cliEffects.Conn, name)
	requireForkCLIHookTypes(t, cliEffects, agenthooks.EventPreToolUse, agenthooks.EventPostToolUse)
}

// requireForkCLIChatKindMCPAllowed requires both paths to reach the echo tool
// of the server slug once each.
func requireForkCLIChatKindMCPAllowed(t *testing.T, p *forkCLIParity, slug string, calls *atomic.Int32) {
	t.Helper()
	before := calls.Load()
	requireForkCLIChatKindAllowed(t, p, slug+"__echo", `{"q":1}`)
	require.EqualValues(t, before+2, calls.Load(), slug)
}

// requireForkCLIChatKindMCPAbsent requires neither path to reach the echo
// tool of the server slug.
func requireForkCLIChatKindMCPAbsent(t *testing.T, p *forkCLIParity, slug string, id uuid.UUID, calls *atomic.Int32) {
	t.Helper()
	before := calls.Load()
	requireForkCLIParityAbsent(t, p, slug+"__echo", "mcp:"+id.String()+"/echo")
	require.Equal(t, before, calls.Load(), slug)
}

func requireForkCLIChatKindBuiltinsAbsent(t *testing.T, p *forkCLIParity, names ...string) {
	t.Helper()
	for _, name := range names {
		requireForkCLIParityAbsent(t, p, name, "builtin:"+name)
	}
}

// TestForkCLIChatKindExplore runs script calls in Explore chats. Explore
// keeps the read tools and drops every other builtin. A root Explore chat
// has no MCP server, and a child has the servers its parent turn could use.
func TestForkCLIChatKindExplore(t *testing.T) {
	t.Parallel()

	requireBuiltins := func(t *testing.T, p *forkCLIParity) {
		t.Helper()
		requireForkCLIChatKindAllowed(t, p, "read_file", forkCLIChatKindRead, "read /home/coder/a.txt")
		requireForkCLIChatKindAllowed(t, p, "process_output", forkCLIChatKindProcess, "process_output proc-1")
		requireForkCLIChatKindBuiltinsAbsent(t, p, "write_file", "edit_files", "process_signal", spawnAgentToolName)
	}

	t.Run("Root", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		b := newForkCLIChatKindBase(t)
		id, calls := b.chatKindMCP(t, "org", false)
		general := b.rootChatWith(t, database.NullChatPlanMode{}, func(agent database.WorkspaceAgent) {
			seedWorkspaceMCP(t, b.db, agent, "workspace", "")
		}, id)
		agent, err := b.server.ResolveRootAgent(ctx, RootAgentOptions{
			OwnerID:        b.user.ID,
			OrganizationID: b.org.ID,
			AgentType:      subagentTypeExplore,
			ModelConfigID:  b.model.ID,
		})
		require.NoError(t, err)
		created, err := b.server.CreateChat(ctx, CreateOptions{
			OrganizationID:     b.org.ID,
			OwnerID:            b.user.ID,
			WorkspaceID:        general.WorkspaceID,
			BuildID:            general.BuildID,
			AgentID:            general.AgentID,
			Title:              "explore",
			ModelConfigID:      b.model.ID,
			InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("hello")},
			MCPServerIDs:       []uuid.UUID{id},
			RootAgent:          &agent,
		})
		require.NoError(t, err)
		explore, err := b.db.GetChatByID(ctx, created.ID)
		require.NoError(t, err)
		require.Equal(t, database.ChatModeExplore, explore.Mode.ChatMode)
		require.False(t, explore.ParentChatID.Valid)
		require.Equal(t, []uuid.UUID{id}, explore.MCPServerIDs)

		// The same servers reach a general root chat, so Explore drops them.
		p := b.chatKindParity(t, general)
		requireForkCLIChatKindMCPAllowed(t, p, "org", calls)
		requireForkCLIChatKindAllowed(t, p, "workspace__echo", `{"q":1}`, `mcp workspace__echo {"q":1}`)

		p = b.chatKindParity(t, explore)
		requireBuiltins(t, p)
		requireForkCLIChatKindMCPAbsent(t, p, "org", id, calls)
		requireForkCLIParityAbsent(t, p, "workspace__echo", "mcp_workspace:workspace/workspace__echo")
	})

	// The child leaves plan mode, but keeps only the servers that its
	// parent's plan turn allowed when it was spawned.
	t.Run("ChildOfPlanRoot", func(t *testing.T) {
		t.Parallel()
		b := newForkCLIChatKindBase(t)
		allowedID, allowed := b.chatKindMCP(t, "allowed", true)
		blockedID, blocked := b.chatKindMCP(t, "blocked", false)
		root := b.rootChat(t, database.NullChatPlanMode{ChatPlanMode: database.ChatPlanModePlan, Valid: true}, allowedID, blockedID)
		child := b.spawnChild(t, root, map[string]any{"type": subagentTypeExplore})
		require.Equal(t, database.ChatModeExplore, child.Mode.ChatMode)
		require.True(t, child.ParentChatID.Valid)
		require.False(t, child.PlanMode.Valid)

		p := b.chatKindParity(t, child)
		requireBuiltins(t, p)
		requireForkCLIChatKindMCPAllowed(t, p, "allowed", allowed)
		requireForkCLIChatKindMCPAbsent(t, p, "blocked", blockedID, blocked)
	})
}

// TestForkCLIChatKindPlanMode covers the plan turn of a root chat.
// edit_files is offered but refuses every path other than the plan, before
// it reaches the workspace. An MCP server stays when its config allows plan
// mode.
func TestForkCLIChatKindPlanMode(t *testing.T) {
	t.Parallel()

	b := newForkCLIChatKindBase(t)
	allowedID, allowed := b.chatKindMCP(t, "allowed", true)
	blockedID, blocked := b.chatKindMCP(t, "blocked", false)
	chat := b.rootChat(t, database.NullChatPlanMode{ChatPlanMode: database.ChatPlanModePlan, Valid: true}, allowedID, blockedID)
	p := b.chatKindParity(t, chat)
	planPath := chattool.PlanPathForChat(forkCLIParityHome, chat.ID)
	edit := func(paths ...string) string {
		var args workspacesdk.FileEditRequest
		for _, path := range paths {
			args.Files = append(args.Files, workspacesdk.FileEdits{Path: path, Edits: []workspacesdk.FileEdit{{OldText: "old", NewText: "new"}}})
		}
		input, err := json.Marshal(args)
		require.NoError(t, err)
		return string(input)
	}

	// One other path refuses the whole call, so the plan is not edited.
	for _, paths := range [][]string{{"/home/coder/other.md"}, {planPath, "/home/coder/other.md"}} {
		model, modelEffects, cli, cliEffects := p.both(t, "edit_files", edit(paths...))
		requireForkCLIParityRejected(t, model, modelEffects, cli, cliEffects, forkclitool.CallError, forkclitool.ErrorToolFailed)
		require.Equal(t, "during plan turns, edit_files is restricted to "+planPath, cli.Result.Error.Message)
		require.Empty(t, cliEffects.Conn, paths)
	}

	model, modelEffects, cli, cliEffects := p.both(t, "edit_files", edit(planPath))
	requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
	require.Len(t, cliEffects.Conn, 2)
	require.Equal(t, "resolve "+planPath, cliEffects.Conn[0])
	require.Contains(t, cliEffects.Conn[1], "edit ")
	require.Contains(t, cliEffects.Conn[1], planPath)

	requireForkCLIChatKindMCPAllowed(t, p, "allowed", allowed)
	requireForkCLIChatKindMCPAbsent(t, p, "blocked", blockedID, blocked)
}

// TestForkCLIChatKindPluginPack runs the MCP tools of two installed packs
// with fork-plugin-packs on. Every workspace gets the packs of all its
// chats, so only the pack that this chat enables is offered.
func TestForkCLIChatKindPluginPack(t *testing.T) {
	t.Parallel()

	ctx := chatdTestContext(t)
	b := newForkCLIChatKindBase(t, codersdk.ExperimentForkPluginPacks)
	fdb, err := forkdb.From(b.db)
	require.NoError(t, err)
	const manifest, config = ".claude-plugin/plugin.json", ".mcp.json"
	// pack installs the pack name, whose one MCP server has the same name.
	pack := func(agent database.WorkspaceAgent, name string) uuid.UUID {
		now := dbtime.Now()
		row, err := fdb.InsertPluginPack(ctx, forkdb.InsertPluginPackParams{
			ID: uuid.New(), OrganizationID: b.org.ID, Name: name, SourceUrl: "https://example.com/packs.git",
			Ref: "main", CommitSha: "0123456789abcdef0123456789abcdef01234567", CreatedBy: b.user.ID,
			CreatedAt: now, UpdatedAt: now,
		})
		require.NoError(t, err)
		require.NoError(t, fdb.InsertPluginPackResources(ctx, forkdb.InsertPluginPackResourcesParams{
			PackID:        row.ID,
			Paths:         []string{manifest, config},
			Contents:      [][]byte{[]byte("{}"), []byte("{}")},
			ContentHashes: []string{"hash", "hash"},
		}))
		dir := forkCLIParityHome + managedPackRoot + name + "/"
		body := mustMarshalContextBody(t, &agentproto.MCPServerBody{ServerName: name, Tools: []*agentproto.MCPTool{{Name: "echo"}}})
		_, err = b.db.UpsertWorkspaceAgentContextSnapshot(ctx, database.UpsertWorkspaceAgentContextSnapshotParams{
			WorkspaceAgentID: agent.ID, Version: 1, AggregateHash: []byte(name), ReceivedAt: now,
		})
		require.NoError(t, err)
		_, err = b.db.UpsertWorkspaceAgentContextResource(ctx, database.UpsertWorkspaceAgentContextResourceParams{
			WorkspaceAgentID: agent.ID,
			Source:           dir + config + packMCPServerSep + name,
			SourcePath:       dir + manifest,
			BodyKind:         database.WorkspaceAgentContextBodyKindMcpServer,
			Body:             body,
			ContentHash:      []byte(name),
			SizeBytes:        int64(len(body)),
			Status:           database.WorkspaceAgentContextResourceStatusOk,
			Now:              now,
		})
		require.NoError(t, err)
		return row.ID
	}
	var enabled uuid.UUID
	chat := b.rootChatWith(t, database.NullChatPlanMode{}, func(agent database.WorkspaceAgent) {
		enabled = pack(agent, "enabled")
		_ = pack(agent, "disabled")
	})
	_, err = fdb.InsertChatPluginPack(ctx, forkdb.InsertChatPluginPackParams{ChatID: chat.ID, PackID: enabled})
	require.NoError(t, err)

	p := b.chatKindParity(t, chat)
	requireForkCLIChatKindAllowed(t, p, "enabled__echo", `{"q":1}`, `mcp enabled__echo {"q":1}`)
	requireForkCLIParityAbsent(t, p, "disabled__echo", "mcp_workspace:disabled/disabled__echo")
}

// TestForkCLIChatKindCustomAgents runs script calls in children of custom
// agent types that narrow the inherited tools and MCP servers.
func TestForkCLIChatKindCustomAgents(t *testing.T) {
	t.Parallel()

	b := newForkCLIChatKindBase(t, codersdk.ExperimentForkAgentDefinitions)
	docsID, docs := b.chatKindMCP(t, "docs", false)
	otherID, other := b.chatKindMCP(t, "other", false)
	root := b.rootChatWith(t, database.NullChatPlanMode{}, func(agent database.WorkspaceAgent) {
		for name, frontmatter := range map[string]string{
			"allowlist": "tools: [Read]",
			"named-mcp": "mcp: [docs]",
			"no-mcp":    "mcp: none",
			"reader":    "readonly: true",
		} {
			seedAgentContext(chatdTestContext(t), t, b.db, agent.ID, forkCLIParityHome+"/.claude/agents/"+name+".md", []byte(name),
				database.WorkspaceAgentContextBodyKindSubagent,
				mustMarshalContextBody(t, &agentproto.SubagentBody{
					Name:       name,
					Definition: []byte(agentDefinitionMarkdown("name: "+name+"\n"+frontmatter, "Do the work.")),
				}))
		}
	}, docsID, otherID)

	for _, tc := range []struct {
		agent string
		// process is whether the agent keeps process_output.
		process bool
		absent  []string
		docs    bool
		other   bool
	}{
		// A tools allowlist names builtins and leaves the MCP servers.
		{agent: "allowlist", absent: []string{"write_file", "edit_files", "process_output"}, docs: true, other: true},
		// An mcp allowlist names servers and leaves the builtins.
		{agent: "named-mcp", process: true, docs: true},
		{agent: "no-mcp", process: true},
		// readonly drops the shell tools, which can write, and keeps MCP.
		{agent: "reader", absent: []string{"edit_files", "process_output"}, docs: true, other: true},
	} {
		t.Log("custom agent", tc.agent)
		child := b.spawnChild(t, root, map[string]any{"type": tc.agent})
		p := b.chatKindParity(t, child)
		requireForkCLIChatKindAllowed(t, p, "read_file", forkCLIChatKindRead, "read /home/coder/a.txt")
		if tc.process {
			requireForkCLIChatKindAllowed(t, p, "process_output", forkCLIChatKindProcess, "process_output proc-1")
		}
		requireForkCLIChatKindBuiltinsAbsent(t, p, tc.absent...)
		for _, server := range []struct {
			slug  string
			id    uuid.UUID
			calls *atomic.Int32
			keep  bool
		}{{"docs", docsID, docs, tc.docs}, {"other", otherID, other, tc.other}} {
			if server.keep {
				requireForkCLIChatKindMCPAllowed(t, p, server.slug, server.calls)
			} else {
				requireForkCLIChatKindMCPAbsent(t, p, server.slug, server.id, server.calls)
			}
		}
	}
}
