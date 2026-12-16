package agentmcp

import (
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestForkKeepSchemaKeywords(t *testing.T) {
	t.Parallel()

	defs := map[string]any{"item": map[string]any{"type": "string"}}
	listed := []*mcp.Tool{
		{Name: "refs", InputSchema: map[string]any{
			"$schema":    "https://json-schema.org/draft/2020-12/schema",
			"type":       "object",
			"properties": map[string]any{"item": map[string]any{"$ref": "#/$defs/item"}},
			"$defs":      defs,
			"allOf":      []any{map[string]any{"required": []any{"item"}}},
		}},
		{Name: "draft07", InputSchema: map[string]any{
			"$ref":        "#/definitions/root",
			"definitions": map[string]any{"root": map[string]any{"type": "object"}},
		}},
		{Name: "plain", InputSchema: map[string]any{"type": "object"}},
		nil,
	}
	tools := make([]ToolInfo, 0, len(listed))
	for _, tool := range listed {
		if tool == nil {
			tools = append(tools, ToolInfo{})
			continue
		}
		tools = append(tools, ToolInfo{Name: tool.Name, InputSchema: toolInputSchemaMap(tool.InputSchema)})
	}

	forkKeepSchemaKeywords(tools, listed)

	require.Equal(t, map[string]any{
		"$schema":    "https://json-schema.org/draft/2020-12/schema",
		"type":       "object",
		"properties": map[string]any{"item": map[string]any{"$ref": "#/$defs/item"}},
		"$defs":      defs,
	}, tools[0].InputSchema)
	require.Equal(t, map[string]any{
		"$ref":        "#/definitions/root",
		"definitions": map[string]any{"root": map[string]any{"type": "object"}},
	}, tools[1].InputSchema, "a schema without properties still gets its ref keywords")
	require.Equal(t, map[string]any{"type": "object"}, tools[2].InputSchema)
	require.Nil(t, tools[3].InputSchema)
}

func TestForkKeepSchemaKeywordsBudget(t *testing.T) {
	t.Parallel()

	big := strings.Repeat("x", forkMaxKeptSchemaBytes/2)
	listed := make([]*mcp.Tool, 3)
	tools := make([]ToolInfo, 3)
	for i := range listed {
		listed[i] = &mcp.Tool{InputSchema: map[string]any{
			"type":  "object",
			"$defs": map[string]any{"d": map[string]any{"description": big}},
		}}
		tools[i] = ToolInfo{InputSchema: toolInputSchemaMap(listed[i].InputSchema)}
	}

	forkKeepSchemaKeywords(tools, listed)

	// Each tool needs a little over half the budget, so only the first fits.
	require.Contains(t, tools[0].InputSchema, "$defs")
	require.NotContains(t, tools[1].InputSchema, "$defs")
	require.NotContains(t, tools[2].InputSchema, "$defs")
}
