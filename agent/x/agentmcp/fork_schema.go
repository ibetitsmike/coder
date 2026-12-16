package agentmcp

// This file is fork code: it keeps the JSON Schema keywords that the
// properties and required split in toolInputSchemaMap drops, so chatd can
// resolve local "$ref" pointers before it sends a tool to a model.

import (
	"encoding/json"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// forkSchemaKeywords are the root keywords that local "$ref" pointers
// depend on.
var forkSchemaKeywords = []string{"$schema", "$ref", "$defs", "definitions"}

// forkMaxKeptSchemaBytes bounds the kept keywords per server, so one
// server cannot push its context resource past the control plane's body
// cap. Tools past the budget keep the split schema; chatd then skips them
// because their refs do not resolve.
const forkMaxKeptSchemaBytes = 64 * 1024

// forkKeepSchemaKeywords copies the ref keywords of each listed tool's
// input schema into the matching ToolInfo. tools and listed share an index.
func forkKeepSchemaKeywords(tools []ToolInfo, listed []*mcp.Tool) {
	budget := forkMaxKeptSchemaBytes
	for i := range tools {
		if i >= len(listed) || listed[i] == nil {
			continue
		}
		schema, ok := listed[i].InputSchema.(map[string]any)
		if !ok {
			continue
		}
		kept := map[string]any{}
		for _, key := range forkSchemaKeywords {
			if value, ok := schema[key]; ok {
				kept[key] = value
			}
		}
		if len(kept) == 0 {
			continue
		}
		encoded, err := json.Marshal(kept)
		if err != nil || len(encoded) > budget {
			continue
		}
		budget -= len(encoded)
		if tools[i].InputSchema == nil {
			tools[i].InputSchema = map[string]any{}
		}
		for key, value := range kept {
			tools[i].InputSchema[key] = value
		}
	}
}
