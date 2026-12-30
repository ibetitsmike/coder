package chatloop

import (
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
)

func TestForkToolInputDelta(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		part fantasy.StreamPart
		want string
	}{
		{
			name: "Delta",
			part: fantasy.StreamPart{Type: fantasy.StreamPartTypeToolInputDelta, Delta: `{"pa`},
			want: `{"pa`,
		},
		{
			name: "AnthropicToolCallInput",
			part: fantasy.StreamPart{Type: fantasy.StreamPartTypeToolInputDelta, ToolCallInput: `{"pa`},
			want: `{"pa`,
		},
		{
			name: "DeltaWins",
			part: fantasy.StreamPart{Type: fantasy.StreamPartTypeToolInputDelta, Delta: `th"`, ToolCallInput: `{"path"`},
			want: `th"`,
		},
		{
			name: "Empty",
			part: fantasy.StreamPart{Type: fantasy.StreamPartTypeToolInputDelta},
			want: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, forkToolInputDelta(tc.part))
		})
	}
}
