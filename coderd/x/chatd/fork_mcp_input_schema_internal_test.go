package chatd

import (
	"context"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"golang.org/x/xerrors"

	agentproto "github.com/coder/coder/v2/agent/proto"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbmock"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

type forkInputSchemaTool interface {
	ForkInputSchema() map[string]any
}

func TestForkPinnedWorkspaceMCPInputSchemas(t *testing.T) {
	t.Parallel()

	full := map[string]any{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"type":    "object",
		"$defs": map[string]any{
			"Level": map[string]any{"type": "string", "enum": []any{"low", "high"}},
		},
		"properties": map[string]any{
			"level": map[string]any{"$ref": "#/$defs/Level"},
		},
		"required": []any{"level"},
	}
	ctrl := gomock.NewController(t)
	db := dbmock.NewMockStore(ctrl)
	chatID := uuid.New()
	db.EXPECT().ListChatContextResourcesByChatID(gomock.Any(), chatID).
		Return([]database.ChatContextResource{
			mcpServerResource(t, "github", &agentproto.MCPServerBody{
				ServerName: "github",
				Tools: []*agentproto.MCPTool{
					{Name: "set_level", InputSchema: mustStruct(t, full)},
					{Name: "no_schema"},
				},
			}, database.WorkspaceAgentContextResourceStatusOk),
			mcpServerResource(t, "broken", &agentproto.MCPServerBody{
				ServerName: "broken",
				Tools:      []*agentproto.MCPTool{{Name: "x", InputSchema: mustStruct(t, full)}},
			}, database.WorkspaceAgentContextResourceStatusUnreadable),
		}, nil)
	server := newPinServer(t, db)
	getConn := func(context.Context) (workspacesdk.AgentConn, error) {
		return nil, xerrors.New("not dialed in this test")
	}

	tools, err := server.pinnedWorkspaceMCPTools(context.Background(), database.Chat{ID: chatID}, getConn)
	require.NoError(t, err)
	require.Len(t, tools, 2)
	byName := map[string]fantasy.AgentTool{}
	for _, tool := range tools {
		byName[tool.Info().Name] = tool
	}

	setLevel := byName["github__set_level"]
	require.NotNil(t, setLevel)
	require.Equal(t, full, setLevel.(forkInputSchemaTool).ForkInputSchema())
	// The model-facing parameters are unchanged: only properties travel.
	require.NotContains(t, setLevel.Info().Parameters, "$defs")
	require.Contains(t, setLevel.Info().Parameters, "level")

	noSchema := byName["github__no_schema"]
	require.NotNil(t, noSchema)
	require.Nil(t, noSchema.(forkInputSchemaTool).ForkInputSchema())
}
