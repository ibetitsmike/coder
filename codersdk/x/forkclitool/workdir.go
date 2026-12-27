package forkclitool

import (
	"fmt"
	"strings"
)

const (
	missingDirPrefix = `[coder] The working directory "`
	missingDirMiddle = `" does not exist, so this command ran in "`
)

// MissingDirNotice is the first line of the output of a bash command whose
// working directory dir does not exist and which the agent ran in ranIn
// instead. The notice is text and not a field, so a server from before it
// shows it to the model too.
func MissingDirNotice(dir, ranIn string) string {
	return fmt.Sprintf("[coder] The working directory %q does not exist, so this command ran in %q.", dir, ranIn)
}

// FindMissingDirNotice returns the MissingDirNotice that starts output, or
// "". A command can print such a line itself, so the notice is as
// trustworthy as the rest of the output.
func FindMissingDirNotice(output string) string {
	line, _, _ := strings.Cut(output, "\n")
	if !strings.HasPrefix(line, missingDirPrefix) || !strings.Contains(line, missingDirMiddle) {
		return ""
	}
	return line
}
