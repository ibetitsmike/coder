package chatd

// This file is fork code: it asks the workspace agent for a scratch directory
// per chat behind the fork-chat-scratch experiment. turn_environment.go calls
// forkChatScratchHeaders where it sets the chat headers of the agent
// connection. Upstream does not have it.

import (
	"net/http"

	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

// forkChatScratchHeaders adds ForkChatScratchHeader to h while the
// fork-chat-scratch experiment is on, so the agent points TMPDIR of the
// chat's commands at the chat's own scratch directory. It returns h.
func (p *Server) forkChatScratchHeaders(h http.Header) http.Header {
	if p.experiments.Enabled(codersdk.ExperimentForkChatScratch) {
		h.Set(workspacesdk.ForkChatScratchHeader, "1")
	}
	return h
}
