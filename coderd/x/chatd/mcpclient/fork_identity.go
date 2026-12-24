package mcpclient

// ForkOriginalName returns the tool name the server listed, which tools/call
// sends. Unlike the model-facing name, it does not carry the server slug and
// is neither sanitized nor truncated.
func (t *mcpToolWrapper) ForkOriginalName() string {
	return t.originalName
}
