package forkdb_test

import (
	"crypto/sha256"
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/testutil"
)

func pendingCallParams(chat database.Chat, msg database.ChatMessage, args string) forkdb.InsertChatClientPendingCallParams {
	digest := sha256.Sum256([]byte(`{"command":"coder navigate /"}`))
	return forkdb.InsertChatClientPendingCallParams{
		ProviderCallID:      "call_1",
		ToolName:            "coder_navigate",
		Args:                args,
		OriginalInputDigest: digest[:],
		Now:                 dbtime.Now(),
		ChatID:              chat.ID,
		AssistantMessageID:  msg.ID,
	}
}

// TestChatClientPendingCallInsert proves the insert keeps the exact args
// bytes, never overwrites a row, binds only a live assistant message of the
// chat, and leaves the chat and message versions as they are.
func TestChatClientPendingCallInsert(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitLong)
	chat := wakeupTestChat(t, db)
	msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})

	versions := func() (history, snapshot, revision int64) {
		t.Helper()
		require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT history_version, snapshot_version FROM chats WHERE id = $1", chat.ID).Scan(&history, &snapshot))
		require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT revision FROM chat_messages WHERE id = $1", msg.ID).Scan(&revision))
		return history, snapshot, revision
	}
	historyBefore, snapshotBefore, revisionBefore := versions()

	// The args are not normalized: spacing and key order survive.
	const args = `{"b": 1,  "a":[2]}`
	params := pendingCallParams(chat, msg, args)
	row, err := fdb.InsertChatClientPendingCall(ctx, params)
	require.NoError(t, err)
	require.Equal(t, args, row.Args)
	require.False(t, row.ArgsKeyID.Valid)
	got, err := fdb.GetChatClientPendingCall(ctx, forkdb.GetChatClientPendingCallParams{ChatID: chat.ID, AssistantMessageID: msg.ID})
	require.NoError(t, err)
	require.Equal(t, args, got.Args)
	require.Equal(t, params.ToolName, got.ToolName)
	require.Equal(t, params.ProviderCallID, got.ProviderCallID)
	require.Equal(t, params.OriginalInputDigest, got.OriginalInputDigest)

	historyAfter, snapshotAfter, revisionAfter := versions()
	require.Equal(t, historyBefore, historyAfter, "history_version")
	require.Equal(t, snapshotBefore, snapshotAfter, "snapshot_version")
	require.Equal(t, revisionBefore, revisionAfter, "message revision")

	// A retry and every conflicting insert return no row, and the first
	// row holds, so the caller tells them apart by reading it back.
	_, err = fdb.InsertChatClientPendingCall(ctx, params)
	require.ErrorIs(t, err, sql.ErrNoRows, "a retry inserts nothing")
	conflicts := map[string]func(p *forkdb.InsertChatClientPendingCallParams){
		"args":             func(p *forkdb.InsertChatClientPendingCallParams) { p.Args = `{"a":[2],"b":1}` },
		"tool name":        func(p *forkdb.InsertChatClientPendingCallParams) { p.ToolName = "coder_open" },
		"digest":           func(p *forkdb.InsertChatClientPendingCallParams) { p.OriginalInputDigest = make([]byte, 32) },
		"provider call id": func(p *forkdb.InsertChatClientPendingCallParams) { p.ProviderCallID = "call_2" },
	}
	for name, mutate := range conflicts {
		conflict := params
		mutate(&conflict)
		_, err = fdb.InsertChatClientPendingCall(ctx, conflict)
		require.ErrorIs(t, err, sql.ErrNoRows, "a conflicting %s inserts nothing", name)
	}
	got, err = fdb.GetChatClientPendingCall(ctx, forkdb.GetChatClientPendingCallParams{ChatID: chat.ID, AssistantMessageID: msg.ID})
	require.NoError(t, err)
	require.Equal(t, row, got, "the first row holds")

	// The message must be a live assistant message of the named chat.
	other := wakeupTestChat(t, db)
	crossChat := pendingCallParams(other, msg, args)
	_, err = fdb.InsertChatClientPendingCall(ctx, crossChat)
	require.ErrorIs(t, err, sql.ErrNoRows, "the message of another chat")
	user := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleUser})
	_, err = fdb.InsertChatClientPendingCall(ctx, pendingCallParams(chat, user, args))
	require.ErrorIs(t, err, sql.ErrNoRows, "a user message holds no bash call")
	deleted := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	_, err = sqlDB.ExecContext(ctx, "UPDATE chat_messages SET deleted = true WHERE id = $1", deleted.ID)
	require.NoError(t, err)
	_, err = fdb.InsertChatClientPendingCall(ctx, pendingCallParams(chat, deleted, args))
	require.ErrorIs(t, err, sql.ErrNoRows, "a deleted message")
}

// TestChatClientPendingCallArgsCheck proves plaintext args must be a JSON
// object of at most 256 KiB, and that every valid JSON object passes with
// its bytes kept, including values that jsonb rejects.
func TestChatClientPendingCallArgsCheck(t *testing.T) {
	t.Parallel()

	db, _ := dbtestutil.NewDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitLong)
	chat := wakeupTestChat(t, db)

	for name, args := range map[string]string{
		"array":     `[1]`,
		"string":    `"x"`,
		"oversized": `{"a":"` + strings.Repeat("x", 262144) + `"}`,
	} {
		msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
		_, err := fdb.InsertChatClientPendingCall(ctx, pendingCallParams(chat, msg, args))
		require.True(t, database.IsCheckViolation(err), "%s: %v", name, err)
	}

	malformed := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	_, err := fdb.InsertChatClientPendingCall(ctx, pendingCallParams(chat, malformed, `{"a":`))
	require.Error(t, err, "malformed JSON")

	// jsonb rejects an escaped U+0000 and a number outside the numeric
	// range. Both are valid JSON, so the row keeps them byte for byte.
	for name, args := range map[string]string{
		"escaped nul":  `{"s":"a\u0000b"}`,
		"huge number":  `{"n":1e200000}`,
		"both, spaced": `{ "s" : "\u0000", "n" : -1e-200000 }`,
	} {
		msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
		row, err := fdb.InsertChatClientPendingCall(ctx, pendingCallParams(chat, msg, args))
		require.NoError(t, err, name)
		require.Equal(t, args, row.Args, name)
		got, err := fdb.GetChatClientPendingCall(ctx, forkdb.GetChatClientPendingCallParams{ChatID: chat.ID, AssistantMessageID: msg.ID})
		require.NoError(t, err, name)
		require.Equal(t, args, got.Args, name)
	}

	msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	_, err = fdb.InsertChatClientPendingCall(ctx, pendingCallParams(chat, msg, `{"a":"`+strings.Repeat("x", 262144-8)+`"}`))
	require.NoError(t, err, "an object of exactly 256 KiB")
}

// TestChatClientPendingCallLifecycle proves a deleted message hides its row
// from reads but not from cleanup, and that deleting the message or the chat
// removes the rows.
func TestChatClientPendingCallLifecycle(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitLong)
	chat := wakeupTestChat(t, db)
	count := func(chatID any) (n int) {
		t.Helper()
		require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT count(*) FROM chat_client_pending_calls WHERE chat_id = $1", chatID).Scan(&n))
		return n
	}

	// A soft delete hides the row, and Delete still removes it.
	edited := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	_, err := fdb.InsertChatClientPendingCall(ctx, pendingCallParams(chat, edited, `{}`))
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(ctx, "UPDATE chat_messages SET deleted = true WHERE id = $1", edited.ID)
	require.NoError(t, err)
	_, err = fdb.GetChatClientPendingCall(ctx, forkdb.GetChatClientPendingCallParams{ChatID: chat.ID, AssistantMessageID: edited.ID})
	require.ErrorIs(t, err, sql.ErrNoRows, "the row of a deleted message is hidden")
	n, err := fdb.DeleteChatClientPendingCall(ctx, forkdb.DeleteChatClientPendingCallParams{ChatID: chat.ID, AssistantMessageID: edited.ID, ProviderCallID: "call_1"})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	n, err = fdb.DeleteChatClientPendingCall(ctx, forkdb.DeleteChatClientPendingCallParams{ChatID: chat.ID, AssistantMessageID: edited.ID, ProviderCallID: "call_1"})
	require.NoError(t, err)
	require.EqualValues(t, 0, n, "a second delete removes nothing")

	// Deleting the message removes its row.
	removed := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	_, err = fdb.InsertChatClientPendingCall(ctx, pendingCallParams(chat, removed, `{}`))
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(ctx, "DELETE FROM chat_messages WHERE id = $1", removed.ID)
	require.NoError(t, err)
	require.Zero(t, count(chat.ID), "deleting the message removes its row")

	// Deleting the chat removes its rows.
	kept := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	_, err = fdb.InsertChatClientPendingCall(ctx, pendingCallParams(chat, kept, `{}`))
	require.NoError(t, err)
	require.Equal(t, 1, count(chat.ID))
	_, err = sqlDB.ExecContext(ctx, "DELETE FROM chats WHERE id = $1", chat.ID)
	require.NoError(t, err)
	require.Zero(t, count(chat.ID), "deleting the chat removes its rows")
}

// TestDeleteChatClientPendingCalls proves the chat-wide delete removes every
// row of the chat, the row of a deleted message too, and keeps the rows of
// other chats.
func TestDeleteChatClientPendingCalls(t *testing.T) {
	t.Parallel()

	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitLong)
	chat := wakeupTestChat(t, db)
	other := wakeupTestChat(t, db)
	count := func(chatID any) (n int) {
		t.Helper()
		require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT count(*) FROM chat_client_pending_calls WHERE chat_id = $1", chatID).Scan(&n))
		return n
	}
	insert := func(c database.Chat) database.ChatMessage {
		t.Helper()
		msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: c.ID, Role: database.ChatMessageRoleAssistant})
		_, err := fdb.InsertChatClientPendingCall(ctx, pendingCallParams(c, msg, `{}`))
		require.NoError(t, err)
		return msg
	}

	insert(chat)
	deleted := insert(chat)
	_, err := sqlDB.ExecContext(ctx, "UPDATE chat_messages SET deleted = true WHERE id = $1", deleted.ID)
	require.NoError(t, err)
	insert(other)

	n, err := fdb.DeleteChatClientPendingCalls(ctx, chat.ID)
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	require.Zero(t, count(chat.ID))
	require.Equal(t, 1, count(other.ID), "the rows of another chat stay")

	n, err = fdb.DeleteChatClientPendingCalls(ctx, chat.ID)
	require.NoError(t, err)
	require.EqualValues(t, 0, n, "a second delete removes nothing")
}

// TestValidateChatClientPendingCallArgs proves the Go validator, which
// dbcrypt runs before it encrypts the args, accepts exactly what the
// plaintext CHECK accepts.
func TestValidateChatClientPendingCallArgs(t *testing.T) {
	t.Parallel()

	db, _ := dbtestutil.NewDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitLong)
	chat := wakeupTestChat(t, db)

	pad := func(n int) string { return `{"a":"` + strings.Repeat("x", n-8) + `"}` }
	for name, args := range map[string]string{
		"empty object":    `{}`,
		"spaced":          " \t\r\n{ \"a\" : [1, 2] }\n ",
		"escaped nul":     `{"s":"a\u0000b"}`,
		"huge number":     `{"n":1e200000}`,
		"lone surrogates": `{"s":"\ud800\udc00\udfff"}`,
		"duplicate keys":  `{"a":1,"a":2}`,
		"escaped slash":   `{"a":"\/"}`,
		"unicode":         `{"é":"日本"}`,
		"exactly 256 KiB": pad(forkdb.MaxChatClientPendingCallArgsBytes),
		"over 256 KiB":    pad(forkdb.MaxChatClientPendingCallArgsBytes + 1),
		"empty":           ``,
		"blank":           ` `,
		"null":            `null`,
		"array":           `[{}]`,
		"string":          `"{}"`,
		"number":          `1`,
		"bad escape":      `{"a":"\u00zz"}`,
		"trailing comma":  `{"a":1,}`,
		"leading zero":    `{"a":01}`,
		"trailing value":  `{} {}`,
		"raw tab":         "{\"a\":\"\t\"}",
		"nan":             `{"a":NaN}`,
		"hex escape":      `{"a":"\x41"}`,
		"form feed":       "\f{}",
		"vertical tab":    "{}\v",
		"single quotes":   `{'a':1}`,
		"invalid utf8":    "{\"a\":\"\xff\"}",
		"raw nul":         "{\"a\":\"\x00\"}",
	} {
		msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
		_, insertErr := fdb.InsertChatClientPendingCall(ctx, pendingCallParams(chat, msg, args))
		validateErr := forkdb.ValidateChatClientPendingCallArgs(args)
		require.Equal(t, insertErr == nil, validateErr == nil, "%s: insert %v, validate %v", name, insertErr, validateErr)
		if validateErr != nil {
			require.ErrorIs(t, validateErr, forkdb.ErrInvalidChatClientPendingCallArgs, name)
		}
	}
}
