package chatd

import (
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatd/forkmcpschema"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
)

func forkWorkspaceSchemaTool(t *testing.T, schema map[string]any) fantasy.AgentTool {
	t.Helper()
	tools := chattool.NewWorkspaceMCPTools([]workspacesdk.MCPToolInfo{{
		ServerName: "ws",
		Name:       "ws__tool",
		Schema:     map[string]any{"a": map[string]any{"$ref": "#/$defs/a"}},
	}}, nil)
	tools = chattool.ForkWithInputSchemas(tools, map[string]map[string]any{"ws__tool": schema})
	require.Len(t, tools, 1)
	return tools[0]
}

func TestForkAdaptMCPTool(t *testing.T) {
	t.Parallel()

	t.Run("InlinesLocalRefs", func(t *testing.T) {
		t.Parallel()
		tool := forkWorkspaceSchemaTool(t, map[string]any{
			"type":       "object",
			"$defs":      map[string]any{"a": map[string]any{"type": "string"}},
			"properties": map[string]any{"a": map[string]any{"$ref": "#/$defs/a"}},
		})
		adapted, reason := forkAdaptMCPTool(tool, forkmcpschema.FamilyOpenAI)
		require.Empty(t, reason)
		require.Equal(t, map[string]any{"a": map[string]any{"type": "string"}}, adapted.Info().Parameters)
		require.Equal(t, []string{}, adapted.Info().Required)
		// The original keeps the schema the server sent.
		require.Equal(t, map[string]any{"a": map[string]any{"$ref": "#/$defs/a"}}, tool.Info().Parameters)
	})

	t.Run("SkipsIncompleteMarker", func(t *testing.T) {
		t.Parallel()
		tool := forkWorkspaceSchemaTool(t, map[string]any{
			"type":                                  "object",
			workspacesdk.ForkMCPSchemaIncompleteKey: true,
		})
		adapted, reason := forkAdaptMCPTool(tool, forkmcpschema.FamilyOpenAI)
		require.Nil(t, adapted)
		require.Contains(t, reason, "could not send the full input schema")
	})

	// A budget that drops $defs without the marker must not offer the
	// split schema with its dangling $ref.
	t.Run("SkipsDanglingRefWithoutMarker", func(t *testing.T) {
		t.Parallel()
		tool := forkWorkspaceSchemaTool(t, map[string]any{
			"type":       "object",
			"properties": map[string]any{"a": map[string]any{"$ref": "#/$defs/a"}},
		})
		adapted, reason := forkAdaptMCPTool(tool, forkmcpschema.FamilyAnthropic)
		require.Nil(t, adapted)
		require.NotEmpty(t, reason)
	})

	t.Run("KeepsToolWithoutFullSchema", func(t *testing.T) {
		t.Parallel()
		tool := forkWorkspaceSchemaTool(t, nil)
		adapted, reason := forkAdaptMCPTool(tool, forkmcpschema.FamilyGoogle)
		require.Empty(t, reason)
		require.Same(t, tool, adapted)
	})
}

func TestForkWithSchemaNotice(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitShort)
	const notice = "notice"
	text := func(role database.ChatMessageRole, vis database.ChatMessageVisibility, s string) database.ChatMessage {
		content, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{codersdk.ChatMessageText(s)})
		require.NoError(t, err)
		return database.ChatMessage{Role: role, Visibility: vis, Content: content, ContentVersion: chatprompt.CurrentContentVersion}
	}
	user := text(database.ChatMessageRoleUser, database.ChatMessageVisibilityBoth, "hi")
	shown := text(database.ChatMessageRoleSystem, database.ChatMessageVisibilityUser, notice)
	p := &Server{}

	out := p.forkWithSchemaNotice(ctx, turnEnvironment{Messages: []database.ChatMessage{user}}, nil)
	require.Empty(t, out, "no notice, no row")

	env := turnEnvironment{Messages: []database.ChatMessage{user}, forkSchemaNotice: notice}
	out = p.forkWithSchemaNotice(ctx, env, nil)
	require.Len(t, out, 1)
	require.Equal(t, database.ChatMessageRoleSystem, out[0].Role)
	require.Equal(t, database.ChatMessageVisibilityUser, out[0].Visibility)

	env.Messages = []database.ChatMessage{user, shown}
	require.Empty(t, p.forkWithSchemaNotice(ctx, env, nil), "the turn already shows it")

	env.Messages = []database.ChatMessage{shown, user}
	require.Len(t, p.forkWithSchemaNotice(ctx, env, nil), 1, "a new turn shows it again")
}
