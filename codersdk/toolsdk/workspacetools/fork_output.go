package workspacetools

// This file is fork code: it keeps the end of a long command output, which
// upstream cuts off (#914).

import "github.com/coder/coder/v2/codersdk/workspacesdk"

// forkTruncatedSlack is how much longer than MaxOutputBytes an output that
// the agent already truncated may be. The agent keeps 32 KiB and adds an
// omission marker of at most 47 bytes, and a character that one of its cuts
// split grows by at most 6 bytes in JSON.
const forkTruncatedSlack = 256

// forkTruncateOutput returns the output of resp for a model. An output that
// the agent truncated to its head and tail stays whole, because truncateOutput
// would cut the end of the tail. Any other output, and one that is longer than
// an agent sends, is truncated.
func forkTruncateOutput(resp workspacesdk.ProcessOutputResponse) string {
	if resp.Truncated != nil && len(resp.Output) <= MaxOutputBytes+forkTruncatedSlack {
		return resp.Output
	}
	return truncateOutput(resp.Output)
}
