package chatd

// forkCLIClassifyTool is the production classifier for calls from a bash
// script. Every MCP tool the turn offers is script, from any of the four MCP
// sources: the catalog lists only tools that passed the server allow and
// deny lists and are active or allowed while inactive. A builtin keeps its
// catalog disposition, and a native builtin such as attach_file is also a
// script command. Everything else is refused. Hooks, grants and the
// policy digest apply to every call as before, and the dispatcher's own
// refusals run before this classifier, so it can only narrow them.
func forkCLIClassifyTool(identity forkCLIToolIdentity) forkCLIAuthority {
	switch identity.Source {
	case forkCLISourceBuiltin:
		switch identity.Disposition {
		case forkCLIWorkspaceCLI, forkCLINative:
			return forkCLIAuthorityScript
		case forkCLIStandaloneCLI:
			return forkCLIAuthorityStandalone
		}
	case forkCLISourceMCP, forkCLISourceMCPInline, forkCLISourceMCPInternal, forkCLISourceWorkspaceMCP:
		if identity.Disposition == forkCLIWorkspaceCLI {
			return forkCLIAuthorityScript
		}
	}
	return forkCLIAuthorityUnknown
}
