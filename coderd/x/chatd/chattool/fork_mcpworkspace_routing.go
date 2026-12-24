package chattool

// ForkRoutingName returns the unsanitized "<server>__<tool>" name. Unlike the
// model-facing name, it does not change when other tools of the workspace
// inventory collide with it.
func (t *WorkspaceMCPTool) ForkRoutingName() string {
	return t.routingName
}
