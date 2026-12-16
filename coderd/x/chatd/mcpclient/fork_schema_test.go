package mcpclient_test

import (
	"context"
	"encoding/json"
	"testing"

	"charm.land/fantasy"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/x/chatd/mcpclient"
	"github.com/coder/coder/v2/testutil"
)

// TestForkInputSchema checks that the full input schema survives discovery
// and that the server still validates arguments against its own schema.
func TestForkInputSchema(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	logger := slogtest.Make(t, &slogtest.Options{IgnoreErrors: true})

	const raw = `{
		"type": "object",
		"properties": {"level": {"$ref": "#/$defs/level"}},
		"required": ["level"],
		"$defs": {"level": {"type": "string", "enum": ["low", "high"]}}
	}`
	var schema jsonschema.Schema
	require.NoError(t, json.Unmarshal([]byte(raw), &schema))
	srv := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "set", InputSchema: &schema},
		func(_ context.Context, _ *mcp.CallToolRequest, in map[string]any) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "set " + in["level"].(string)}}}, nil, nil
		})
	cfg := mcpclient.InProcessServer{ID: uuid.New(), Slug: "bot", Server: srv}

	tools, _, cleanup := mcpclient.ConnectInProcess(ctx, logger, []mcpclient.InProcessServer{cfg})
	t.Cleanup(cleanup)
	require.Len(t, tools, 1)

	full, ok := tools[0].(interface{ ForkInputSchema() map[string]any })
	require.True(t, ok)
	var want map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &want))
	require.Equal(t, want, full.ForkInputSchema())
	require.NotContains(t, tools[0].Info().Parameters, "$defs", "the model schema is unchanged")

	resp, err := tools[0].Run(ctx, fantasy.ToolCall{ID: "call-1", Input: `{"level":"medium"}`})
	require.NoError(t, err)
	require.True(t, resp.IsError, "the server rejects a value outside the enum in $defs")

	resp, err = tools[0].Run(ctx, fantasy.ToolCall{ID: "call-2", Input: `{"level":"high"}`})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.Equal(t, "set high", resp.Content)
}
