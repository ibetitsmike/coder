package codersdk

// This file is fork code: it holds the activity of a chat for the
// fork-chat-activity experiment.

// ForkChatActivity is the work below a chat that is not done, whatever the
// status of the chat itself is. It covers only descendants that the requester
// may read.
type ForkChatActivity struct {
	// ActiveSubagents counts the unarchived descendants, at any depth, that
	// are running, interrupting, requires_action or paused, or idle while
	// they wait for an event, such as the exit of a background command.
	ActiveSubagents int64 `json:"active_subagents" example:"2"`
	// BackgroundCommands counts the running commands of this chat that it
	// waits for with wait_for_events.
	BackgroundCommands int64 `json:"background_commands" example:"1"`
	// UnansweredQuestions counts the unarchived descendants that wait for
	// the user's answer. An idle one is not an active subagent.
	UnansweredQuestions int64 `json:"unanswered_questions" example:"0"`
	// WaitsForAnswer is true while this chat itself waits for the user to
	// answer its question or its request to use a workspace. It changes none
	// of the counts of this chat.
	WaitsForAnswer bool `json:"waits_for_answer"`
	// Working is true while a descendant is running or interrupting, or this
	// chat or a descendant waits for a running command.
	Working bool `json:"working"`
	// Active is true while this chat counts in ActiveSubagents of the chats
	// above it. An idle chat that waits only for a pull request is active,
	// although it has no count of its own.
	Active bool `json:"active"`
}
