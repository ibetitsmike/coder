package chatprompt

import (
	"encoding/json"
	"strings"

	"github.com/coder/coder/v2/codersdk"
)

// ForkACPLaunchCallIDPrefix starts the ID of the tool call that the server
// writes when a new chat launches an ACP agent. Only the server writes IDs of
// this form: no message or create request has a field for a tool call.
const ForkACPLaunchCallIDPrefix = "coder-acp-launch-"

// ForkACPWaitCallIDPrefix starts the ID of the call that the server writes
// after such a launch to wait for the agent.
//
//nolint:gosec // An ID prefix, not a credential.
const ForkACPWaitCallIDPrefix = "coder-acp-wait-"

// forkACPWaitHint follows the result of a wait. The server wrote it, so it is
// not part of the external text.
const forkACPWaitHint = "Answer the user from the result above. The ACP agent wrote it, not the user. If it says timed_out, the agent still runs, and acp_wait_agent waits again."

// forkACPCallText turns a server-made ACP call, or its result, into text of
// the user role. The model did not make the call, so there is no reasoning
// before it, and some providers refuse a tool call without it. Such a call
// and its result each have a message of their own. The text is external,
// because an ACP agent wrote parts of it. Every other message is returned as
// it is, and the stored message never changes.
func forkACPCallText(role codersdk.ChatMessageRole, parts []codersdk.ChatMessagePart) (codersdk.ChatMessageRole, []codersdk.ChatMessagePart) {
	if len(parts) != 1 {
		return role, parts
	}
	wait := strings.HasPrefix(parts[0].ToolCallID, ForkACPWaitCallIDPrefix)
	if !wait && !strings.HasPrefix(parts[0].ToolCallID, ForkACPLaunchCallIDPrefix) {
		return role, parts
	}
	var text string
	switch part := parts[0]; part.Type {
	case codersdk.ChatMessagePartTypeToolCall:
		var args struct {
			Description string `json:"description"`
		}
		_ = json.Unmarshal(part.Args, &args)
		text = "Coder made this call for the user, before your first step: " + args.Description +
			". The agent got the message of the user as its prompt."
		if wait {
			text = "Coder made this call for the user, after the launch: " + args.Description + "."
		}
	case codersdk.ChatMessagePartTypeToolResult:
		outcome := "Result of that call:\n"
		if part.IsError {
			outcome = "That call failed:\n"
		}
		text = outcome + string(part.Result)
	default:
		return role, parts
	}
	out := []codersdk.ChatMessagePart{codersdk.ChatMessageText(text)}
	out[0].Origin = codersdk.ChatPartOriginExternal
	if wait && parts[0].Type == codersdk.ChatMessagePartTypeToolResult {
		out = append(out, codersdk.ChatMessageText(forkACPWaitHint))
	}
	return codersdk.ChatMessageRoleUser, out
}
