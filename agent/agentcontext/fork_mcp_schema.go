package agentcontext

// This file is fork code for issue #600. agent/x/agentmcp keeps the JSON
// Schema keywords that local "$ref" pointers need on each MCP tool, within
// budgets of its own, but it cannot see the other context resources. This
// pass sees the whole push and fits those additions into the room that
// coderd's caps leave, so they never make coderd reject a push that the
// upstream split schemas would pass.

import (
	"maps"
	"slices"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	agentproto "github.com/coder/coder/v2/agent/proto"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

const (
	// forkPushBodyCap mirrors maxContextResourceBodyBytes in
	// coderd/agentapi/context.go.
	forkPushBodyCap = 256 * 1024
	// forkPushAggregateCap mirrors maxContextAggregateBodyBytes in
	// coderd/agentapi/context.go, which matches the 4MiB DRPC message cap.
	forkPushAggregateCap = 4 * 1024 * 1024
	// forkPushHeaderBytes covers the request fields outside the resources
	// in the binary DRPC message: the snapshot error, which
	// truncatePushError bounds to 1KiB, the hash and the counters.
	forkPushHeaderBytes = 2 * 1024
	// forkLengthSlack covers the binary length prefixes around a tool: the
	// tool, the server body and the resource can each grow by 3 bytes.
	forkLengthSlack = 9
)

// forkPushBodyJSON matches contextBodyMarshalOptions in
// coderd/agentapi/context.go, which encodes the bodies coderd counts.
var forkPushBodyJSON = protojson.MarshalOptions{UseProtoNames: true}

type forkSchemaFit struct {
	res, tool int
	forms     []MCPTool
	costs     []int
	// reserve is the cost of the marked form, kept free for this tool
	// while earlier tools choose, or 0 when the tool needs no marker.
	reserve int
}

// forkFitMCPSchemas returns resources with the schema additions of each
// MCP tool fitted into the push. It starts from the upstream split form of
// every tool and measures each body as coderd will: protojson with
// coderd's options, plus one byte for each comma that protojson may follow
// with a random space. A push already over a cap gets the split form and
// fails as it does upstream. Otherwise each tool, in resource and tool
// order, keeps its full schema if that fits the room left, or else gets
// ForkMCPSchemaIncompleteKey if its refs would dangle, so chatd skips it
// with a notice. Room for the markers of later tools is reserved first. If
// even a marker does not fit, the tool stays as upstream pushes it. A
// server whose tools change gets a new content hash. No resource is
// dropped and the caps of agent/x/agentmcp still apply.
func forkFitMCPSchemas(resources []Resource) []Resource {
	fitted := slices.Clone(resources)
	var fits []forkSchemaFit
	var touched []int
	for i, r := range fitted {
		if r.Kind != KindMCPServer {
			continue
		}
		var tools []MCPTool
		for j, tool := range r.Tools {
			split, refs, ok := forkSplitSchema(tool)
			if !ok {
				continue
			}
			if tools == nil {
				tools = slices.Clone(r.Tools)
			}
			tools[j] = split
			if r.Status != StatusOK {
				continue
			}
			fit := forkSchemaFit{res: i, tool: j, forms: []MCPTool{tool}}
			if refs && !forkHasMarker(tool) {
				fit.forms = append(fit.forms, forkMarked(split))
			}
			for _, form := range fit.forms {
				fit.costs = append(fit.costs, forkToolCost(form, split))
			}
			if refs {
				fit.reserve = max(0, fit.costs[len(fit.costs)-1])
			}
			fits = append(fits, fit)
		}
		if tools != nil {
			fitted[i].Tools = tools
			touched = append(touched, i)
		}
	}
	if len(touched) == 0 {
		return resources
	}
	forkFitRoom(fitted, fits)
	for _, i := range touched {
		fitted[i].ContentHash = hashMCPServer(fitted[i].Name, fitted[i].Tools)
	}
	return fitted
}

// forkFitRoom gives each fit in turn the first form that fits the room the
// split push leaves, and leaves the split form when none does or the split
// push is already over a cap.
func forkFitRoom(fitted []Resource, fits []forkSchemaFit) {
	req := pushRequestToProto(&PushRequest{Resources: fitted})
	bodies := make([]int, len(fitted))
	total := 0
	for i, entry := range req.GetResources() {
		bodies[i] = forkJSONBound(agentproto.ForkContextBody(entry))
		if bodies[i] > forkPushBodyCap {
			return
		}
		total += bodies[i]
	}
	room := forkPushAggregateCap - max(total, proto.Size(req)+forkPushHeaderBytes)
	if room < 0 {
		return
	}

	reserve := 0
	bodyReserve := make([]int, len(fitted))
	for _, fit := range fits {
		reserve += fit.reserve
		bodyReserve[fit.res] += fit.reserve
	}
	added := 0
	for _, fit := range fits {
		reserve -= fit.reserve
		bodyReserve[fit.res] -= fit.reserve
		for k, form := range fit.forms {
			cost := fit.costs[k]
			if added+cost+reserve > room || bodies[fit.res]+cost+bodyReserve[fit.res] > forkPushBodyCap {
				continue
			}
			fitted[fit.res].Tools[fit.tool] = form
			added += cost
			bodies[fit.res] += cost
			break
		}
	}
}

// forkSplitSchema returns tool with the schema agent/x/agentmcp built
// upstream, before it kept the ref keywords, and whether the dropped
// keywords held refs. ok is false when the tool has no additions.
func forkSplitSchema(tool MCPTool) (split MCPTool, refs, ok bool) {
	schema := maps.Clone(tool.InputSchema)
	for _, key := range slices.Concat(workspacesdk.ForkMCPSchemaKeywords, []string{workspacesdk.ForkMCPSchemaIncompleteKey}) {
		if _, found := schema[key]; found {
			delete(schema, key)
			ok, refs = true, refs || key != "$schema"
		}
	}
	if len(schema) == 0 {
		schema = nil
	}
	tool.InputSchema = schema
	return tool, refs, ok
}

func forkHasMarker(tool MCPTool) bool {
	_, ok := tool.InputSchema[workspacesdk.ForkMCPSchemaIncompleteKey]
	return ok
}

func forkMarked(split MCPTool) MCPTool {
	schema := maps.Clone(split.InputSchema)
	if schema == nil {
		schema = map[string]any{}
	}
	schema[workspacesdk.ForkMCPSchemaIncompleteKey] = true
	split.InputSchema = schema
	return split
}

// forkToolCost bounds what form adds to the push over split, in the
// protojson body coderd counts and in the binary DRPC message.
func forkToolCost(form, split MCPTool) int {
	f, s := mcpToolsToProto([]MCPTool{form})[0], mcpToolsToProto([]MCPTool{split})[0]
	return max(forkJSONBound(f)-forkJSONBound(s), proto.Size(f)-proto.Size(s)+forkLengthSlack)
}

// forkJSONBound returns an upper bound on the protojson size of msg with
// coderd's options. protojson may follow each comma between values with a
// space, and the choice differs between binaries, so each comma without a
// space counts one more byte. A tool's encoding is a contiguous part of its
// server body, so tool bounds add up to the body bound.
func forkJSONBound(msg proto.Message) int {
	if msg == nil {
		return 0
	}
	out, err := forkPushBodyJSON.Marshal(msg)
	if err != nil {
		return forkPushAggregateCap + 1
	}
	bound, inString, escaped := len(out), false, false
	for i, c := range out {
		switch {
		case escaped:
			escaped = false
		case inString && c == '\\':
			escaped = true
		case c == '"':
			inString = !inString
		case !inString && c == ',' && (i+1 == len(out) || out[i+1] != ' '):
			bound++
		}
	}
	return bound
}
