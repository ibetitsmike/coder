package chatd

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/messagepartbuffer"
	"github.com/coder/coder/v2/codersdk"
)

// An interrupted stream of two parallel calls whose argument fragments
// interleave keeps each call's own arguments and answers each call.
func TestForkBufferedPartsInterleavedToolCallDeltas(t *testing.T) {
	t.Parallel()

	deltas := []struct{ id, delta string }{
		{"call-a", `{"pa`},
		{"call-b", `{"path":`},
		{"call-a", `th":"/tmp/`},
		{"call-b", `"/tmp/b.txt"}`},
		{"call-a", `a.txt"}`},
	}
	parts := make([]messagepartbuffer.Part, 0, len(deltas))
	for i, d := range deltas {
		parts = append(parts, messagepartbuffer.Part{
			Seq:  int64(i + 1),
			Role: codersdk.ChatMessageRoleAssistant,
			MessagePart: codersdk.ChatMessagePart{
				Type:       codersdk.ChatMessagePartTypeToolCall,
				ToolCallID: d.id,
				ToolName:   "read_file",
				ArgsDelta:  d.delta,
			},
		})
	}
	got, err := bufferedPartsToPartialMessages(bufferedPartsToPartialMessagesInput{
		parts:          parts,
		modelConfigID:  uuid.New(),
		contentVersion: chatprompt.CurrentContentVersion,
		logger:         slog.Make(),
	})
	require.NoError(t, err)
	require.Len(t, got, 3, "one assistant message and one result message per call")

	calls := parseMessageParts(t, got[0].Role, got[0].Content)
	require.Len(t, calls, 2)
	require.Equal(t, "call-a", calls[0].ToolCallID)
	require.JSONEq(t, `{"path":"/tmp/a.txt"}`, string(calls[0].Args))
	require.Equal(t, "call-b", calls[1].ToolCallID)
	require.JSONEq(t, `{"path":"/tmp/b.txt"}`, string(calls[1].Args))
	for _, call := range calls {
		require.Empty(t, call.ArgsDelta)
	}

	for i, id := range []string{"call-a", "call-b"} {
		results := parseMessageParts(t, got[i+1].Role, got[i+1].Content)
		require.Len(t, results, 1)
		require.Equal(t, id, results[0].ToolCallID)
		require.True(t, results[0].IsError)
	}
}
