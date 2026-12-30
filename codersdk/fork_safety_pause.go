package codersdk

// This file is fork code: it names the safety pause of the fork-runaway-guard
// experiment in the last error of a chat.

// ChatErrorKindSafetyPause means that the chat is paused because it repeated
// the same tool calls. Only a message of the user continues it.
const ChatErrorKindSafetyPause ChatErrorKind = "safety_pause"
