package agentmcp

import (
	"fmt"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"

	agentproto "github.com/coder/coder/v2/agent/proto"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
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
	// The others are marked so chatd skips them instead of exposing a
	// partial schema.
	require.Contains(t, tools[0].InputSchema, "$defs")
	require.NotContains(t, tools[0].InputSchema, workspacesdk.ForkMCPSchemaIncompleteKey)
	for _, tool := range tools[1:] {
		require.Equal(t, map[string]any{"type": "object", workspacesdk.ForkMCPSchemaIncompleteKey: true}, tool.InputSchema)
	}
}

// TestForkKeepSchemaKeywordsServerBody covers a catalog that is already
// close to coderd's 256KiB body cap: kept keywords must never push the
// whole server body past it, or coderd rejects the entire context push.
func TestForkKeepSchemaKeywordsServerBody(t *testing.T) {
	t.Parallel()

	const bodyCap = 256 * 1024 // maxContextResourceBodyBytes in coderd/agentapi.
	build := func(defsBytes ...int) ([]ToolInfo, []*mcp.Tool) {
		// 22 tools with 10KiB descriptions make a body of about 220KiB.
		listed := make([]*mcp.Tool, 0, 22)
		for i := range 22 {
			schema := map[string]any{
				"type":       "object",
				"properties": map[string]any{"item": map[string]any{"$ref": "#/$defs/item"}},
			}
			if i < len(defsBytes) {
				schema["$defs"] = map[string]any{"item": map[string]any{
					"type":        "string",
					"description": strings.Repeat("d, ", defsBytes[i]/3),
				}}
			}
			listed = append(listed, &mcp.Tool{
				Name:        fmt.Sprintf("tool%02d", i),
				Description: strings.Repeat("a, ", 10*1024/3),
				InputSchema: schema,
			})
		}
		tools := make([]ToolInfo, 0, len(listed))
		for _, tool := range listed {
			tools = append(tools, ToolInfo{Name: tool.Name, Description: tool.Description, InputSchema: toolInputSchemaMap(tool.InputSchema)})
		}
		return tools, listed
	}

	// The descriptions are full of commas inside strings, which protojson
	// does not pad, so the estimate must not count them. 34KiB and 4KiB of
	// $defs fit the 64KiB keyword budget, but kept together they would
	// push the body past the cap.
	tools, listed := build(34*1024, 4*1024)
	base := forkServerBodyBytes(t, tools)
	require.Less(t, base, bodyCap)
	naive := make([]ToolInfo, len(tools))
	for i, tool := range tools {
		naive[i] = forkWithKeywords(tool, map[string]any{})
		if defs, ok := listed[i].InputSchema.(map[string]any)["$defs"]; ok {
			naive[i].InputSchema["$defs"] = defs
		}
	}
	require.Greater(t, forkServerBodyBytes(t, naive), bodyCap, "the case must cross the cap without the body budget")

	forkKeepSchemaKeywords(tools, listed)

	require.Equal(t, map[string]any{
		"type":                                  "object",
		"properties":                            map[string]any{"item": map[string]any{"$ref": "#/$defs/item"}},
		workspacesdk.ForkMCPSchemaIncompleteKey: true,
	}, tools[0].InputSchema, "the tool over the body budget is marked, not silently split")
	require.Contains(t, tools[1].InputSchema, "$defs", "a tool that still fits keeps its defs")
	require.NotContains(t, tools[1].InputSchema, workspacesdk.ForkMCPSchemaIncompleteKey)
	for _, tool := range tools[2:] {
		require.NotContains(t, tool.InputSchema, "$defs")
		require.NotContains(t, tool.InputSchema, workspacesdk.ForkMCPSchemaIncompleteKey)
	}

	body := forkServerBodyBytes(t, tools)
	require.LessOrEqual(t, body, bodyCap)
	estimate := 0
	for _, tool := range tools {
		estimate += forkWireSize(tool)
	}
	require.LessOrEqual(t, estimate, forkMaxServerBodyBytes)
	require.LessOrEqual(t, body, estimate+len(`{"server_name":"server","tools":[]}`), "the estimate is an upper bound on the wire size")
}

// forkServerBodyBytes returns the size of the body coderd checks against
// its cap, built the way agent/agentcontext/drpc.go builds it.
func forkServerBodyBytes(t *testing.T, tools []ToolInfo) int {
	t.Helper()
	body := &agentproto.MCPServerBody{ServerName: "server"}
	for _, tool := range tools {
		entry := &agentproto.MCPTool{Name: tool.Name, Description: tool.Description}
		if len(tool.InputSchema) > 0 {
			s, err := structpb.NewStruct(tool.InputSchema)
			require.NoError(t, err)
			entry.InputSchema = s
		}
		body.Tools = append(body.Tools, entry)
	}
	out, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(body)
	require.NoError(t, err)
	return len(out)
}
