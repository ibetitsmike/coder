package db2sdk_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/db2sdk"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
)

func TestChatMessageBashIntent(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		tool, args, want string
	}{
		"Bash": {
			tool: "bash",
			args: `{"command":"ls","description":"List \"files\" <here>","async_after_ms":0}`,
			want: `{"command":"ls","description":"List \"files\" <here>","async_after_ms":0,"model_intent":"List \"files\" <here>"}`,
		},
		"OwnIntent":        {tool: "bash", args: `{"command":"ls","description":"a","model_intent":"b"}`},
		"NoDescription":    {tool: "bash", args: `{"command":"ls"}`},
		"EmptyDescription": {tool: "bash", args: `{"command":"ls","description":""}`},
		"NotText":          {tool: "bash", args: `{"command":"ls","description":1}`},
		"NotAnObject":      {tool: "bash", args: `"ls"`},
		"OtherTool":        {tool: "execute", args: `{"command":"ls","description":"List"}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			content, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{
				codersdk.ChatMessageToolCall("call", tc.tool, json.RawMessage(tc.args)),
			})
			require.NoError(t, err)
			row := database.ChatMessage{
				ID:             1,
				ChatID:         uuid.New(),
				Role:           database.ChatMessageRoleAssistant,
				Content:        content,
				ContentVersion: chatprompt.CurrentContentVersion,
				CreatedAt:      time.Now(),
			}
			stored := string(row.Content.RawMessage)

			got := db2sdk.ChatMessage(row).Content
			require.Len(t, got, 1)
			want := tc.want
			if want == "" {
				want = tc.args
			}
			require.JSONEq(t, want, string(got[0].Args))
			require.JSONEq(t, tc.args, string(db2sdk.ForkBashStoredArgs(got[0])), "a model reads the stored args")
			require.Equal(t, stored, string(row.Content.RawMessage), "the row does not change")
		})
	}
}
