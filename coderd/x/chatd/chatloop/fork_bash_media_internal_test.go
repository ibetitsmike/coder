package chatloop

import (
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
)

type forkTestBashMediaMark struct{}

func (*forkTestBashMediaMark) Options()                     {}
func (*forkTestBashMediaMark) MarshalJSON() ([]byte, error) { return []byte("{}"), nil }
func (*forkTestBashMediaMark) UnmarshalJSON([]byte) error   { return nil }

// A bash media message after the tool messages of a step must not hide the
// tool results from the estimate, and its own bytes count too.
func TestForkTrailingToolResultTokensBashMedia(t *testing.T) {
	t.Parallel()

	toolText := strings.Repeat("a", 300)
	note := strings.Repeat("b", 30)
	image := strings.Repeat("c", 600)
	messages := []fantasy.Message{
		{
			Role:    fantasy.MessageRoleUser,
			Content: []fantasy.MessagePart{fantasy.TextPart{Text: "run it"}},
		},
		{
			Role: fantasy.MessageRoleAssistant,
			Content: []fantasy.MessagePart{fantasy.ToolCallPart{
				ToolCallID: "call-1",
				ToolName:   "execute",
				Input:      "{}",
			}},
		},
		{
			Role: fantasy.MessageRoleTool,
			Content: []fantasy.MessagePart{fantasy.ToolResultPart{
				ToolCallID: "call-1",
				Output:     fantasy.ToolResultOutputContentText{Text: toolText},
			}},
		},
		{
			Role: fantasy.MessageRoleUser,
			Content: []fantasy.MessagePart{
				fantasy.TextPart{Text: note},
				fantasy.FilePart{Data: []byte(image), MediaType: "image/png"},
			},
			ProviderOptions: fantasy.ProviderOptions{
				ForkBashMediaKey: &forkTestBashMediaMark{},
			},
		},
	}

	want := int64((len(toolText) + len(note) + len(image)) / bytesPerTokenEstimate)
	require.Equal(t, want, trailingToolResultTokens(messages))

	// A user message without the mark still ends the trailing results.
	messages[3].ProviderOptions = nil
	require.Zero(t, trailingToolResultTokens(messages))
}
