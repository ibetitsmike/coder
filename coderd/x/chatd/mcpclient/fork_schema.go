package mcpclient

// This file is fork code: it keeps the full input schema of an MCP tool,
// which splitInputSchema reduces to properties and required, so chatd can
// build a provider copy that keeps "$defs" and the other root keywords.

// forkFullInputSchema returns the redacted full input schema, or nil when
// the server sent no schema object.
func forkFullInputSchema(redactor secretRedactor, schema any) map[string]any {
	m, ok := schema.(map[string]any)
	if !ok {
		return nil
	}
	return redactor.redactMap(m)
}

// ForkInputSchema returns the full input schema the server listed, with
// secrets redacted. Callers must not modify it. The server validates call
// arguments against its own copy of this schema.
func (t *mcpToolWrapper) ForkInputSchema() map[string]any {
	return t.forkInputSchema
}
