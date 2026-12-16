package agentmcp

// This file is fork code: it keeps the JSON Schema keywords that the
// properties and required split in toolInputSchemaMap drops, so chatd can
// resolve local "$ref" pointers before it sends a tool to a model.

import (
	"encoding/json"
	"maps"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

// forkMaxKeptSchemaBytes bounds what the kept keywords and markers add to
// the whole catalog, across every server, so the additions stay small next
// to coderd's 4MiB aggregate push cap (maxContextAggregateBodyBytes in
// coderd/agentapi/context.go). The catalog cannot see the other context
// resources, so agent/agentcontext/fork_mcp_schema.go fits the additions
// into the room the whole push leaves before each push.
const forkMaxKeptSchemaBytes = 64 * 1024

// forkMaxServerBodyBytes bounds the estimated wire size of a server's whole
// context resource body once keywords are kept. coderd rejects the entire
// push when one body passes 256KiB (maxContextResourceBodyBytes in
// coderd/agentapi/context.go). The 16KiB headroom covers the server name
// and the body's own fields.
const forkMaxServerBodyBytes = 240 * 1024

// forkListedTools collects the listed tools of each server while
// refreshCatalog lists them in parallel, so the keyword pass can run once
// over the whole sorted catalog.
type forkListedTools struct {
	mu    sync.Mutex
	tools map[string][]*mcp.Tool
}

func (l *forkListedTools) record(server string, tools []*mcp.Tool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.tools == nil {
		l.tools = map[string][]*mcp.Tool{}
	}
	l.tools[server] = tools
}

func (l *forkListedTools) keep(catalog []ServerStatus) {
	l.mu.Lock()
	defer l.mu.Unlock()
	forkKeepSchemaKeywords(catalog, l.tools)
}

type forkSchemaCandidate struct {
	server, tool       int
	full, marked       ToolInfo
	fullGrow, markGrow int
}

// forkKeepSchemaKeywords copies the ref keywords of each listed tool's
// input schema into the matching ToolInfo of catalog. listed maps a server
// name to its listed tools, which share an index with the ToolInfos. One
// forkMaxKeptSchemaBytes budget covers the whole catalog, and each server
// body stays under forkMaxServerBodyBytes. A tool whose ref keywords do
// not fit keeps the split schema and gets ForkMCPSchemaIncompleteKey, so
// chatd skips it with a notice instead of exposing refs that point at
// nothing. Room for the markers of every later tool is reserved before a
// tool keeps its keywords. The catalog order decides who keeps keywords,
// so the result does not depend on listing order.
func forkKeepSchemaKeywords(catalog []ServerStatus, listed map[string][]*mcp.Tool) {
	totals := make([]int, len(catalog))
	serverReserve := make([]int, len(catalog))
	reserve := 0
	var candidates []forkSchemaCandidate
	for s := range catalog {
		raw := listed[catalog[s].Name]
		for i, tool := range catalog[s].Tools {
			size := forkWireSize(tool)
			totals[s] += size
			kept, refs := forkRefKeywords(raw, i)
			if len(kept) == 0 {
				continue
			}
			c := forkSchemaCandidate{server: s, tool: i, full: forkWithKeywords(tool, kept)}
			c.fullGrow = forkWireSize(c.full) - size
			if refs {
				// Only a schema with refs needs the marker. Dropping a lone
				// $schema is the upstream behavior and breaks nothing.
				c.marked = forkWithKeywords(tool, map[string]any{workspacesdk.ForkMCPSchemaIncompleteKey: true})
				c.markGrow = forkWireSize(c.marked) - size
			}
			reserve += c.markGrow
			serverReserve[s] += c.markGrow
			candidates = append(candidates, c)
		}
	}
	added := 0
	fits := func(c forkSchemaCandidate, grow int) bool {
		return added+grow+reserve <= forkMaxKeptSchemaBytes &&
			totals[c.server]+grow+serverReserve[c.server] <= forkMaxServerBodyBytes
	}
	for _, c := range candidates {
		reserve -= c.markGrow
		serverReserve[c.server] -= c.markGrow
		switch {
		case fits(c, c.fullGrow):
			catalog[c.server].Tools[c.tool] = c.full
			added += c.fullGrow
			totals[c.server] += c.fullGrow
		case c.markGrow > 0 && fits(c, c.markGrow):
			catalog[c.server].Tools[c.tool] = c.marked
			added += c.markGrow
			totals[c.server] += c.markGrow
		}
	}
}

// forkRefKeywords returns the kept keywords of listed[i] and whether they
// include a ref keyword.
func forkRefKeywords(listed []*mcp.Tool, i int) (map[string]any, bool) {
	if i >= len(listed) || listed[i] == nil {
		return nil, false
	}
	schema, ok := listed[i].InputSchema.(map[string]any)
	if !ok {
		return nil, false
	}
	kept := map[string]any{}
	refs := false
	for _, key := range workspacesdk.ForkMCPSchemaKeywords {
		if value, ok := schema[key]; ok {
			kept[key] = value
			refs = refs || key != "$schema"
		}
	}
	return kept, refs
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
