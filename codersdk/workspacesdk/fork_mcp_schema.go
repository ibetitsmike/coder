package workspacesdk

// This file is fork code for the MCP schema compatibility work of issue
// #600. Upstream does not have it.

// ForkMCPSchemaIncompleteKey is set to true in a workspace MCP tool's input
// schema when the agent dropped the tool's "$ref" keywords to keep its
// context push under the control plane's body cap. The refs of such a
// schema do not resolve, so chatd must skip the tool instead of sending
// the split schema to a model.
const ForkMCPSchemaIncompleteKey = "x-coder-schema-incomplete"

// ForkMCPSchemaKeywords are the root keywords of a tool's input schema that
// local "$ref" pointers depend on. The agent keeps them next to the
// properties and required split that upstream pushes.
var ForkMCPSchemaKeywords = []string{"$schema", "$ref", "$defs", "definitions"}
