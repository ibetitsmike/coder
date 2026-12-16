package agentmcp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/agent/agentexec"
	agentproto "github.com/coder/coder/v2/agent/proto"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
)

const forkAggregateCap = 4 * 1024 * 1024 // maxContextAggregateBodyBytes in coderd/agentapi.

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
	catalog := forkCatalog(map[string][]*mcp.Tool{"server": listed})

	forkKeepSchemaKeywords(catalog, map[string][]*mcp.Tool{"server": listed})

	tools := catalog[0].Tools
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
	listed := make([]*mcp.Tool, 0, 4)
	for range 3 {
		listed = append(listed, &mcp.Tool{InputSchema: map[string]any{
			"type":  "object",
			"$defs": map[string]any{"d": map[string]any{"description": big}},
		}})
	}
	// A lone $schema has no refs to break, so it is never marked.
	listed = append(listed, &mcp.Tool{InputSchema: map[string]any{
		"type":    "object",
		"$schema": strings.Repeat("s", forkMaxKeptSchemaBytes),
	}})
	catalog := forkCatalog(map[string][]*mcp.Tool{"server": listed})

	forkKeepSchemaKeywords(catalog, map[string][]*mcp.Tool{"server": listed})

	// Each tool needs a little over half the budget, so only the first fits.
	// The others are marked so chatd skips them instead of exposing a
	// partial schema.
	tools := catalog[0].Tools
	require.Contains(t, tools[0].InputSchema, "$defs")
	require.NotContains(t, tools[0].InputSchema, workspacesdk.ForkMCPSchemaIncompleteKey)
	for _, tool := range tools[1:3] {
		require.Equal(t, map[string]any{"type": "object", workspacesdk.ForkMCPSchemaIncompleteKey: true}, tool.InputSchema)
	}
	require.Equal(t, map[string]any{"type": "object"}, tools[3].InputSchema)
}

// TestForkKeepSchemaKeywordsServerBody covers a catalog that is already
// close to coderd's 256KiB body cap: kept keywords must never push the
// whole server body past it, or coderd rejects the entire context push.
func TestForkKeepSchemaKeywordsServerBody(t *testing.T) {
	t.Parallel()

	const bodyCap = 256 * 1024 // maxContextResourceBodyBytes in coderd/agentapi.
	// The descriptions are full of commas inside strings, which protojson
	// does not pad, so the estimate must not count them. 34KiB and 4KiB of
	// $defs fit the 64KiB keyword budget, but kept together they would
	// push the body past the cap.
	listed := map[string][]*mcp.Tool{"server": forkBigServer("", 20, 34*1024, 4*1024)}
	catalog := forkCatalog(listed)
	base := forkServerBodyBytes(t, catalog[0])
	require.Less(t, base, bodyCap)
	require.Greater(t, forkServerBodyBytes(t, forkNaive(catalog, listed)[0]), bodyCap, "the case must cross the cap without the body budget")

	forkKeepSchemaKeywords(catalog, listed)

	tools := catalog[0].Tools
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

	body := forkServerBodyBytes(t, catalog[0])
	require.LessOrEqual(t, body, bodyCap)
	estimate := 0
	for _, tool := range tools {
		estimate += forkWireSize(tool)
	}
	require.LessOrEqual(t, estimate, forkMaxServerBodyBytes)
	require.LessOrEqual(t, body, estimate+len(`{"server_name":"server","tools":[]}`), "the estimate is an upper bound on the wire size")
}

// TestForkKeepSchemaKeywordsAggregate covers many servers whose bodies
// each fit coderd's caps: the kept keywords of all servers together must
// not push a valid snapshot past the 4MiB aggregate cap.
func TestForkKeepSchemaKeywordsAggregate(t *testing.T) {
	t.Parallel()

	// 20 servers with 16 tools of 10KiB descriptions, 6 of them with 9KiB
	// of $defs: about 3.2MiB split and 4.3MiB with every keyword kept.
	listed := map[string][]*mcp.Tool{}
	for s := range 20 {
		listed[fmt.Sprintf("server%02d", s)] = forkBigServer(fmt.Sprintf("s%02d_", s), 10, 9*1024, 9*1024, 9*1024, 9*1024, 9*1024, 9*1024)
	}
	catalog := forkCatalog(listed)
	upstream := forkAggregateBytes(t, catalog)
	require.Less(t, upstream, forkAggregateCap)
	require.Greater(t, forkAggregateBytes(t, forkNaive(catalog, listed)), forkAggregateCap, "the case must cross the cap with per-server budgets")

	forkKeepSchemaKeywords(catalog, listed)

	kept := forkAggregateBytes(t, catalog)
	require.LessOrEqual(t, kept, upstream+forkMaxKeptSchemaBytes)
	require.Less(t, kept, forkAggregateCap)
	full, marked := 0, 0
	for _, server := range catalog {
		for i, tool := range server.Tools {
			_, refs := forkRefKeywords(listed[server.Name], i)
			switch {
			case tool.InputSchema["$defs"] != nil:
				full++
			case tool.InputSchema[workspacesdk.ForkMCPSchemaIncompleteKey] != nil:
				marked++
			default:
				require.False(t, refs, "%s/%s: a tool with refs is split without a marker", server.Name, tool.Name)
			}
		}
	}
	require.Equal(t, 6, full, "server00 keeps all of its defs")
	require.Equal(t, 6*19, marked)
	require.Contains(t, catalog[0].Tools[0].InputSchema, "$defs", "catalog order decides who keeps keywords")

	// Listing order does not change the result.
	var reversed forkListedTools
	for s := 19; s >= 0; s-- {
		name := fmt.Sprintf("server%02d", s)
		reversed.record(name, listed[name])
	}
	again := forkCatalog(listed)
	reversed.keep(again)
	require.Equal(t, catalog, again)
}

// TestForkKeepSchemaKeywordsManager drives the hook through refreshCatalog
// with two live servers that share the catalog-wide budget.
func TestForkKeepSchemaKeywordsManager(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	entries := map[string]mcpServerEntry{}
	for _, name := range []string{"alpha", "beta"} {
		server := mcp.NewServer(&mcp.Implementation{Name: name, Version: "1.0.0"}, nil)
		server.AddTool(forkBigServer("", 0, 40*1024)[0], func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{}, nil
		})
		handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		entries[name] = mcpServerEntry{Type: "http", URL: srv.URL}
	}
	m := NewManager(ctx, slogtest.Make(t, nil), agentexec.DefaultExecer, nil, nil, nil, nil)
	t.Cleanup(func() { _ = m.Close() })
	require.NoError(t, m.Reload(ctx, []string{writeMCPConfig(t, t.TempDir(), entries)}))

	catalog := m.Catalog()
	require.Len(t, catalog, 2)
	require.Equal(t, "alpha", catalog[0].Name)
	require.Len(t, catalog[0].Tools, 1)
	require.Contains(t, catalog[0].Tools[0].InputSchema, "$defs")
	require.Len(t, catalog[1].Tools, 1)
	require.NotContains(t, catalog[1].Tools[0].InputSchema, "$defs")
	require.Equal(t, true, catalog[1].Tools[0].InputSchema[workspacesdk.ForkMCPSchemaIncompleteKey])
}

// forkBigServer lists len(defsBytes) tools with $defs of the given sizes,
// then plain more tools, each with a 10KiB description when plain > 0.
func forkBigServer(prefix string, plain int, defsBytes ...int) []*mcp.Tool {
	listed := make([]*mcp.Tool, 0, len(defsBytes)+plain)
	for i := range len(defsBytes) + plain {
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
		tool := &mcp.Tool{Name: fmt.Sprintf("%stool%02d", prefix, i), InputSchema: schema}
		if plain > 0 {
			tool.Description = strings.Repeat("a, ", 10*1024/3)
		}
		listed = append(listed, tool)
	}
	return listed
}

// forkCatalog builds the split catalog refreshCatalog builds, sorted by
// server name.
func forkCatalog(listed map[string][]*mcp.Tool) []ServerStatus {
	catalog := make([]ServerStatus, 0, len(listed))
	for name, tools := range listed {
		st := ServerStatus{Name: name, Connected: true}
		for _, tool := range tools {
			if tool == nil {
				st.Tools = append(st.Tools, ToolInfo{})
				continue
			}
			st.Tools = append(st.Tools, ToolInfo{Name: tool.Name, Description: tool.Description, InputSchema: toolInputSchemaMap(tool.InputSchema)})
		}
		catalog = append(catalog, st)
	}
	slices.SortFunc(catalog, func(a, b ServerStatus) int { return strings.Compare(a.Name, b.Name) })
	return catalog
}

// forkNaive keeps every ref keyword with no budget, as the per-server
// budget did for servers that each fit it.
func forkNaive(catalog []ServerStatus, listed map[string][]*mcp.Tool) []ServerStatus {
	out := make([]ServerStatus, len(catalog))
	for s, server := range catalog {
		out[s] = server
		out[s].Tools = make([]ToolInfo, len(server.Tools))
		for i, tool := range server.Tools {
			kept, _ := forkRefKeywords(listed[server.Name], i)
			out[s].Tools[i] = forkWithKeywords(tool, kept)
		}
	}
	return out
}

func forkAggregateBytes(t *testing.T, catalog []ServerStatus) int {
	t.Helper()
	total := 0
	for _, server := range catalog {
		total += forkServerBodyBytes(t, server)
	}
	return total
}

// forkServerBodyBytes returns the size of the body coderd checks against
// its caps, built the way agent/agentcontext/drpc.go builds it.
func forkServerBodyBytes(t *testing.T, server ServerStatus) int {
	t.Helper()
	body := &agentproto.MCPServerBody{ServerName: server.Name}
	for _, tool := range server.Tools {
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
