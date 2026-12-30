package workspacesdk

// This file is fork code: it names the header of the fork-chat-scratch
// experiment. Upstream does not have it.

// ForkChatScratchHeader asks the agent to give the chat in CoderChatIDHeader
// its own scratch directory and to point TMPDIR of the commands that the chat
// starts at it. coderd sets it to "1" on chatd's agent connections while the
// fork-chat-scratch experiment is on. An agent without the fork ignores it.
const ForkChatScratchHeader = "Coder-Fork-Chat-Scratch"
