package chatloop

import (
	"cmp"

	"charm.land/fantasy"
)

// forkToolInputDelta returns the argument fragment of a tool input delta
// part. Most fantasy providers put the fragment in Delta. The Anthropic
// provider of the pinned coder/fantasy fork puts it in ToolCallInput and
// leaves Delta empty, so live tool-call arguments never streamed for
// Anthropic models. Delta wins when a provider sets both.
func forkToolInputDelta(part fantasy.StreamPart) string {
	return cmp.Or(part.Delta, part.ToolCallInput)
}
