package chatprompt

// ForkToolCallID is the tool call ID that a prompt gives the stored ID id.
// It is fork code for the Bash CLI (#726): a prompt build matches a tool
// result of the prompt to its row with it.
func ForkToolCallID(id string) string {
	return sanitizeToolCallID(id)
}
