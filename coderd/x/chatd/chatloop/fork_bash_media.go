package chatloop

import "charm.land/fantasy"

// ForkBashMediaKey marks a user message that chatd adds to a prompt after
// the tool messages of a step, for the images that bash calls attached
// (#726). It exists only in the prompt.
const ForkBashMediaKey = "coder_fork_bash_media"

// forkTrailingBashMedia returns messages without the marked bash media
// messages at their end, and the bytes of those messages. The tool results
// before them are still the trailing results of the step.
func forkTrailingBashMedia(messages []fantasy.Message) ([]fantasy.Message, int) {
	total := 0
	for len(messages) > 0 {
		last := messages[len(messages)-1]
		if _, ok := last.ProviderOptions[ForkBashMediaKey]; !ok || last.Role != fantasy.MessageRoleUser {
			break
		}
		for _, part := range last.Content {
			switch p := part.(type) {
			case fantasy.TextPart:
				total += len(p.Text)
			case fantasy.FilePart:
				total += len(p.Data)
			}
		}
		messages = messages[:len(messages)-1]
	}
	return messages, total
}
