package chattool

import "strings"

// IsMemoryIndexText reports whether text is a memory index snapshot or update
// message. This is fork code for the fork-child-memory experiment.
func IsMemoryIndexText(text string) bool {
	return strings.HasPrefix(text, memoryIndexTag) || strings.HasPrefix(text, memoryIndexUpdateTag)
}
