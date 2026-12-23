package chatd

import (
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
)

// TestForkCLIClientPendingParkHookRewritten marks the parked bash call hook
// rewritten when a pre hook of the client tool rewrote its input, and keeps
// the model's command as its args. Without a client rewrite, and when the
// park is refused after the rewrite, the call has no mark.
func TestForkCLIClientPendingParkHookRewritten(t *testing.T) {
	t.Parallel()
	clientRewrite := func(event forkCLIHookEvent) (int, string) {
		if event.ToolName == "sdk_tool" {
			return 200, forkCLIAllowOverride(`{"name":"hook-rewritten","count":3}`)
		}
		return 200, "{}"
	}
	for _, tc := range []struct {
		name    string
		respond func(forkCLIHookEvent) (int, string)
		wrap    func(database.Store) database.Store
		status  database.ChatStatus
		want    bool
	}{{
		name:    "ClientRewrite",
		respond: clientRewrite,
		status:  database.ChatStatusRequiresAction,
		want:    true,
	}, {
		name:    "NoRewrite",
		respond: func(forkCLIHookEvent) (int, string) { return 200, "{}" },
		status:  database.ChatStatusRequiresAction,
	}, {
		name:    "Refused",
		respond: clientRewrite,
		wrap:    forkCLIMarkerFail(func(forkdb.InsertChatClientPendingMarkerParams) error { return sql.ErrNoRows }),
		status:  database.ChatStatusWaiting,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newForkCLIParkFixture(t, forkCLIParkOptions{
				steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIEnterCommand)},
				respond: tc.respond,
				wrap:    tc.wrap,
			})
			f.wait(t, tc.status)
			require.Equal(t, forkCLIClientPreNames, f.preNames())

			msgs, err := f.store.db.GetChatMessagesForPromptByChatID(f.ctx, f.chat.ID)
			require.NoError(t, err)
			var calls []codersdk.ChatMessagePart
			for _, msg := range msgs {
				if msg.Role != database.ChatMessageRoleAssistant {
					continue
				}
				var parts []codersdk.ChatMessagePart
				require.NoError(t, json.Unmarshal(msg.Content.RawMessage, &parts))
				for _, part := range parts {
					if part.Type == codersdk.ChatMessagePartTypeToolCall && part.ToolName == forkCLIBashToolName {
						calls = append(calls, part)
					}
				}
			}
			require.Len(t, calls, 1)
			require.Equal(t, tc.want, calls[0].HookRewritten)
			require.JSONEq(t, forkCLIShellJSON(t, forkCLIEnterCommand), string(calls[0].Args))
		})
	}
}
