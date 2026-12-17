package forkdb_test

import (
	"testing"

	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/testutil"
)

func TestChatHadProjectMemoryBefore(t *testing.T) {
	t.Parallel()

	db, _ := dbtestutil.NewDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitShort)

	org := dbgen.Organization(t, db, database.Organization{})
	owner := dbgen.User(t, db, database.User{})
	model := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{})
	newChat := func() database.Chat {
		return dbgen.Chat(t, db, database.Chat{
			OrganizationID:    org.ID,
			OwnerID:           owner.ID,
			LastModelConfigID: model.ID,
		})
	}
	insert := func(chat database.Chat, role database.ChatMessageRole, visibility database.ChatMessageVisibility, content string) int64 {
		return dbgen.ChatMessage(t, db, database.ChatMessage{
			ChatID:     chat.ID,
			Role:       role,
			Visibility: visibility,
			Content:    pqtype.NullRawMessage{RawMessage: []byte(content), Valid: true},
		}).ID
	}
	hadMemory := func(chat database.Chat, before int64) bool {
		got, err := fdb.ChatHadProjectMemoryBefore(ctx, forkdb.ChatHadProjectMemoryBeforeParams{
			ChatID:   chat.ID,
			BeforeID: before,
		})
		require.NoError(t, err)
		return got
	}
	const (
		readMemory = `[{"type":"tool-call","tool_call_id":"call-1","tool_name":"read_memory"}]`
		cleared    = `[{"type":"tool-call","tool_call_id":"chat_cleared_1","tool_name":"chat_cleared"}]`
		index      = `[{"type":"text","text":"<project-memory-index project=\"p\">\n</project-memory-index>"}]`
		plain      = `[{"type":"text","text":"hello"}]`
	)

	t.Run("IndexRow", func(t *testing.T) {
		t.Parallel()
		chat := newChat()
		first := insert(chat, database.ChatMessageRoleUser, database.ChatMessageVisibilityBoth, plain)
		indexID := insert(chat, database.ChatMessageRoleUser, database.ChatMessageVisibilityModel, index)
		after := insert(chat, database.ChatMessageRoleUser, database.ChatMessageVisibilityBoth, plain)
		require.False(t, hadMemory(chat, first))
		require.False(t, hadMemory(chat, indexID))
		require.True(t, hadMemory(chat, after), "a model-only index row is memory")

		// The same text seen by the user is not an index row.
		other := newChat()
		insert(other, database.ChatMessageRoleUser, database.ChatMessageVisibilityBoth, index)
		require.False(t, hadMemory(other, insert(other, database.ChatMessageRoleUser, database.ChatMessageVisibilityBoth, plain)))
	})

	t.Run("DeletedClearIsNoBoundary", func(t *testing.T) {
		t.Parallel()
		chat := newChat()
		memoryID := insert(chat, database.ChatMessageRoleAssistant, database.ChatMessageVisibilityBoth, readMemory)
		insert(chat, database.ChatMessageRoleAssistant, database.ChatMessageVisibilityBoth, cleared)
		afterClear := insert(chat, database.ChatMessageRoleUser, database.ChatMessageVisibilityBoth, plain)
		require.False(t, hadMemory(chat, afterClear), "a clear bounds the lookup")

		// An edit of the row after the read deletes the clear, so the read
		// is in context again.
		require.NoError(t, db.SoftDeleteChatMessagesAfterID(ctx, database.SoftDeleteChatMessagesAfterIDParams{
			ChatID:  chat.ID,
			AfterID: memoryID,
		}))
		afterEdit := insert(chat, database.ChatMessageRoleUser, database.ChatMessageVisibilityBoth, plain)
		require.True(t, hadMemory(chat, afterEdit), "a deleted clear is no boundary")
	})
}
