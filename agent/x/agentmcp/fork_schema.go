package agentmcp

// This file is fork code: it keeps the JSON Schema keywords that the
// properties and required split in toolInputSchemaMap drops, so chatd can
// resolve local "$ref" pointers before it sends a tool to a model.

import (
	"encoding/json"
	"maps"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

// forkSchemaKeywords are the root keywords that local "$ref" pointers
// depend on.
var forkSchemaKeywords = []string{"$schema", "$ref", "$defs", "definitions"}

// forkMaxKeptSchemaBytes bounds the kept keywords per server, so the
// additions stay small next to the 4MiB aggregate push cap.
const forkMaxKeptSchemaBytes = 64 * 1024

// forkMaxServerBodyBytes bounds the estimated wire size of a server's whole
// context resource body once keywords are kept. coderd rejects the entire
// push when one body passes 256KiB (maxContextResourceBodyBytes in
// coderd/agentapi/context.go). The 16KiB headroom covers the server name
// and the body's own fields.
const forkMaxServerBodyBytes = 240 * 1024

// forkKeepSchemaKeywords copies the ref keywords of each listed tool's
// input schema into the matching ToolInfo. tools and listed share an index.
// A tool whose keywords do not fit the budgets keeps the split schema and
// gets ForkMCPSchemaIncompleteKey, so chatd skips it with a notice instead
// of exposing a schema whose refs point at nothing.
func forkKeepSchemaKeywords(tools []ToolInfo, listed []*mcp.Tool) {
	total := 0
	for _, tool := range tools {
		total += forkWireSize(tool)
	}
	added := 0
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
		size := forkWireSize(tools[i])
		full := forkWithKeywords(tools[i], kept)
		if grow := forkWireSize(full) - size; added+grow <= forkMaxKeptSchemaBytes && total+grow <= forkMaxServerBodyBytes {
			tools[i] = full
			added += grow
			total += grow
			continue
		}
		marked := forkWithKeywords(tools[i], map[string]any{workspacesdk.ForkMCPSchemaIncompleteKey: true})
		if grow := forkWireSize(marked) - size; total+grow <= forkMaxServerBodyBytes {
			tools[i] = marked
			total += grow
		}
	}
}

func forkWithKeywords(tool ToolInfo, keywords map[string]any) ToolInfo {
	schema := maps.Clone(tool.InputSchema)
	if schema == nil {
		schema = map[string]any{}
	}
	maps.Copy(schema, keywords)
	tool.InputSchema = schema
	return tool
}

// forkWireSize returns an upper bound on the bytes a tool adds to the
// protojson server body. encoding/json escapes at least as much as
// protojson, and protojson may add a space after every comma between
// values. The two extra bytes are the comma and space between tools.
func forkWireSize(tool ToolInfo) int {
	encoded, err := json.Marshal(struct {
		Name        string         `json:"name,omitempty"`
		Description string         `json:"description,omitempty"`
		InputSchema map[string]any `json:"input_schema,omitempty"`
	}{tool.Name, tool.Description, tool.InputSchema})
	if err != nil {
		return forkMaxServerBodyBytes + 1
	}
	return len(encoded) + forkSeparatorCommas(encoded) + 2
}

// forkSeparatorCommas counts the commas of encoded outside strings.
func forkSeparatorCommas(encoded []byte) int {
	count, inString, escaped := 0, false, false
	for _, c := range encoded {
		switch {
		case escaped:
			escaped = false
		case inString && c == '\\':
			escaped = true
		case c == '"':
			inString = !inString
		case !inString && c == ',':
			count++
		}
	}
	return count
}
