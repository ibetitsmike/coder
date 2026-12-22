package dbcrypt_test

// This file is fork code: it checks that the key commands handle
// chat_secret_answers, plugins, chat_client_pending_calls and
// chat_nested_call_effective_inputs, whose key references would otherwise
// block revoking the key.

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/enterprise/dbcrypt"
)

// insertChatSecretAnswers stores n answers with value through store, so they
// are encrypted when store is a dbcrypt store, and returns the chat's ID.
func insertChatSecretAnswers(t *testing.T, rawDB, store database.Store, value string, n int) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	org, err := rawDB.GetDefaultOrganization(ctx)
	require.NoError(t, err)
	owner := dbgen.User(t, rawDB, database.User{})
	model := dbgen.ChatModelConfig(t, rawDB, database.ChatModelConfig{OrganizationID: org.ID})
	chat := dbgen.Chat(t, rawDB, database.Chat{OrganizationID: org.ID, OwnerID: owner.ID, LastModelConfigID: model.ID})
	fdb, err := forkdb.From(store)
	require.NoError(t, err)
	for i := range n {
		require.NoError(t, fdb.InsertChatSecretAnswer(ctx, forkdb.InsertChatSecretAnswerParams{
			ChatID: chat.ID, ToolCallID: fmt.Sprintf("call_%d", i), Value: value,
		}))
	}
	return chat.ID
}

func rawChatSecretAnswers(t *testing.T, rawDB database.Store, chatID uuid.UUID) []forkdb.ChatSecretAnswer {
	t.Helper()
	fdb, err := forkdb.From(rawDB)
	require.NoError(t, err)
	answers, err := fdb.GetChatSecretAnswersByChatID(t.Context(), chatID)
	require.NoError(t, err)
	return answers
}

func TestChatSecretAnswersKeyCommands(t *testing.T) {
	t.Parallel()
	const value = "chat-secret-answer"

	t.Run("Rotate", func(t *testing.T) {
		t.Parallel()
		f := newRotateFixture(t)
		// More answers than one page of the key commands.
		const count = 101
		chatID := insertChatSecretAnswers(t, f.rawDB, f.cryptDBA, value, count)

		f.rotate(t)

		answers := rawChatSecretAnswers(t, f.rawDB, chatID)
		require.Len(t, answers, count)
		for _, answer := range answers {
			require.Equal(t, f.cipherB.HexDigest(), answer.ValueKeyID.String)
			require.Equal(t, value, decryptRawString(t, f.cipherB, answer.Value))
		}
	})

	t.Run("Decrypt", func(t *testing.T) {
		t.Parallel()
		f := newDecryptFixture(t)
		chatID := insertChatSecretAnswers(t, f.rawDB, f.cryptDBA, value, 1)

		f.decrypt(t)

		answers := rawChatSecretAnswers(t, f.rawDB, chatID)
		require.Len(t, answers, 1)
		require.False(t, answers[0].ValueKeyID.Valid)
		require.Equal(t, value, answers[0].Value)
	})

	t.Run("Delete", func(t *testing.T) {
		t.Parallel()
		f := newDeleteFixture(t)
		encryptedChatID := insertChatSecretAnswers(t, f.rawDB, f.cryptDBA, value, 1)
		plainChatID := insertChatSecretAnswers(t, f.rawDB, f.rawDB, value, 1)

		f.delete(t)

		require.Empty(t, rawChatSecretAnswers(t, f.rawDB, encryptedChatID))
		require.Len(t, rawChatSecretAnswers(t, f.rawDB, plainChatID), 1)
	})
}

// insertPlugins stores n plugins with config through store, so their configs
// are encrypted when store is a dbcrypt store, and returns their
// organization's ID.
func insertPlugins(t *testing.T, rawDB, store database.Store, config string, n int) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	org := dbgen.Organization(t, rawDB, database.Organization{})
	owner := dbgen.User(t, rawDB, database.User{})
	file := dbgen.File(t, rawDB, database.File{CreatedBy: owner.ID})
	fdb, err := forkdb.From(store)
	require.NoError(t, err)
	for i := range n {
		_, err := fdb.InsertPlugin(ctx, forkdb.InsertPluginParams{
			ID:             uuid.New(),
			OrganizationID: org.ID,
			Name:           fmt.Sprintf("plugin-%d", i),
			FileID:         file.ID,
			Manifest:       []byte("{}"),
			Grants:         []byte("{}"),
			Config:         config,
			Enabled:        true,
			CreatedBy:      owner.ID,
			CreatedAt:      dbtime.Now(),
			UpdatedAt:      dbtime.Now(),
		})
		require.NoError(t, err)
	}
	return org.ID
}

func rawPlugins(t *testing.T, rawDB database.Store, orgID uuid.UUID) []forkdb.Plugin {
	t.Helper()
	fdb, err := forkdb.From(rawDB)
	require.NoError(t, err)
	plugins, err := fdb.GetPluginsByOrganizationID(t.Context(), orgID)
	require.NoError(t, err)
	return plugins
}

func TestPluginConfigsKeyCommands(t *testing.T) {
	t.Parallel()
	const config = `{"token":"plugin-secret"}`

	t.Run("Rotate", func(t *testing.T) {
		t.Parallel()
		f := newRotateFixture(t)
		// More plugins than one page of the key commands.
		const count = 101
		orgID := insertPlugins(t, f.rawDB, f.cryptDBA, config, count)
		blankOrgID := insertPlugins(t, f.rawDB, f.cryptDBA, "", 1)
		before := rawPlugins(t, f.rawDB, orgID)

		f.rotate(t)

		plugins := rawPlugins(t, f.rawDB, orgID)
		require.Len(t, plugins, count)
		for i, plugin := range plugins {
			require.Equal(t, f.cipherB.HexDigest(), plugin.ConfigKeyID.String)
			require.Equal(t, config, decryptRawString(t, f.cipherB, plugin.Config))
			// An unchanged config must not restart the plugin.
			require.True(t, before[i].UpdatedAt.Equal(plugin.UpdatedAt))
		}
		blank := rawPlugins(t, f.rawDB, blankOrgID)
		require.Len(t, blank, 1)
		require.False(t, blank[0].ConfigKeyID.Valid)
		require.Empty(t, blank[0].Config)
	})

	t.Run("Decrypt", func(t *testing.T) {
		t.Parallel()
		f := newDecryptFixture(t)
		orgID := insertPlugins(t, f.rawDB, f.cryptDBA, config, 1)

		f.decrypt(t)

		plugins := rawPlugins(t, f.rawDB, orgID)
		require.Len(t, plugins, 1)
		require.False(t, plugins[0].ConfigKeyID.Valid)
		require.Equal(t, config, plugins[0].Config)
	})

	t.Run("Delete", func(t *testing.T) {
		t.Parallel()
		f := newDeleteFixture(t)
		encryptedOrgID := insertPlugins(t, f.rawDB, f.cryptDBA, config, 1)
		plainOrgID := insertPlugins(t, f.rawDB, f.rawDB, config, 1)
		before := rawPlugins(t, f.rawDB, encryptedOrgID)

		f.delete(t)

		requireAllKeysRevoked(f.ctx, t, f.rawDB)
		encrypted := rawPlugins(t, f.rawDB, encryptedOrgID)
		require.Len(t, encrypted, 1)
		require.False(t, encrypted[0].ConfigKeyID.Valid)
		require.Empty(t, encrypted[0].Config)
		// A changed config restarts the plugin.
		require.True(t, encrypted[0].UpdatedAt.After(before[0].UpdatedAt))
		plain := rawPlugins(t, f.rawDB, plainOrgID)
		require.Len(t, plain, 1)
		require.Equal(t, config, plain[0].Config)
	})
}

// insertPendingCalls stores n pending calls with args through store, so they
// are encrypted when store is a dbcrypt store, and returns the chat's ID. The
// message of the first call is deleted afterwards: readers hide its row, but
// it still references the key.
func insertPendingCalls(t *testing.T, rawDB database.Store, sqlDB *sql.DB, store database.Store, args string, n int) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	org, err := rawDB.GetDefaultOrganization(ctx)
	require.NoError(t, err)
	owner := dbgen.User(t, rawDB, database.User{})
	model := dbgen.ChatModelConfig(t, rawDB, database.ChatModelConfig{OrganizationID: org.ID})
	chat := dbgen.Chat(t, rawDB, database.Chat{OrganizationID: org.ID, OwnerID: owner.ID, LastModelConfigID: model.ID})
	fdb, err := forkdb.From(store)
	require.NoError(t, err)
	digest := sha256.Sum256([]byte(`{"command":"coder navigate /"}`))
	var first int64
	for i := range n {
		msg := dbgen.ChatMessage(t, rawDB, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
		if i == 0 {
			first = msg.ID
		}
		_, err := fdb.InsertChatClientPendingCall(ctx, forkdb.InsertChatClientPendingCallParams{
			ProviderCallID:      fmt.Sprintf("call_%d", i),
			ToolName:            "coder_navigate",
			Args:                args,
			OriginalInputDigest: digest[:],
			Now:                 dbtime.Now(),
			ChatID:              chat.ID,
			AssistantMessageID:  msg.ID,
		})
		require.NoError(t, err)
	}
	_, err = sqlDB.ExecContext(ctx, "UPDATE chat_messages SET deleted = true WHERE id = $1", first)
	require.NoError(t, err)
	return chat.ID
}

// rawPendingCalls returns the stored pending calls of the chat, including
// the rows of deleted messages.
func rawPendingCalls(t *testing.T, sqlDB *sql.DB, chatID uuid.UUID) []forkdb.ChatClientPendingCall {
	t.Helper()
	rows, err := sqlDB.QueryContext(t.Context(),
		"SELECT assistant_message_id, args, args_key_id FROM chat_client_pending_calls WHERE chat_id = $1 ORDER BY assistant_message_id", chatID)
	require.NoError(t, err)
	defer rows.Close()
	var calls []forkdb.ChatClientPendingCall
	for rows.Next() {
		var call forkdb.ChatClientPendingCall
		require.NoError(t, rows.Scan(&call.AssistantMessageID, &call.Args, &call.ArgsKeyID))
		calls = append(calls, call)
	}
	require.NoError(t, rows.Err())
	return calls
}

func TestChatClientPendingCallsKeyCommands(t *testing.T) {
	t.Parallel()
	// The largest args, with an escaped U+0000 and spacing that must
	// survive byte for byte.
	args := `{ "s":"\u0000", "pad":"` + strings.Repeat("x", forkdb.MaxChatClientPendingCallArgsBytes-26) + `" }`
	require.Len(t, args, forkdb.MaxChatClientPendingCallArgsBytes)

	t.Run("Rotate", func(t *testing.T) {
		t.Parallel()
		f := newRotateFixture(t)
		// More calls than one page of the key commands.
		const count = 17
		chatID := insertPendingCalls(t, f.rawDB, f.sqlDB, f.cryptDBA, args, count)

		f.rotate(t)

		calls := rawPendingCalls(t, f.sqlDB, chatID)
		require.Len(t, calls, count)
		for _, call := range calls {
			require.Equal(t, f.cipherB.HexDigest(), call.ArgsKeyID.String)
			require.Equal(t, args, decryptRawString(t, f.cipherB, call.Args))
		}
	})

	// DecryptErr: a call encrypted with a key that Rotate is not given
	// fails the rotation, which keeps the row and names no args.
	t.Run("DecryptErr", func(t *testing.T) {
		t.Parallel()
		f := newRotateFixture(t)
		cipherC := newCipher(t)
		const args = `{"command":"secret-args"}`
		chatID := insertPendingCalls(t, f.rawDB, f.sqlDB, f.registerCipher(t, cipherC), args, 1)

		err := f.rotateErr(t)
		var derr *dbcrypt.DecryptFailedError
		require.ErrorAs(t, err, &derr)
		require.NotContains(t, err.Error(), "secret-args")

		calls := rawPendingCalls(t, f.sqlDB, chatID)
		require.Len(t, calls, 1)
		require.Equal(t, cipherC.HexDigest(), calls[0].ArgsKeyID.String)
		require.Equal(t, args, decryptRawString(t, cipherC, calls[0].Args))
	})

	t.Run("Decrypt", func(t *testing.T) {
		t.Parallel()
		f := newDecryptFixture(t)
		chatID := insertPendingCalls(t, f.rawDB, f.sqlDB, f.cryptDBA, args, 2)

		f.decrypt(t)

		calls := rawPendingCalls(t, f.sqlDB, chatID)
		require.Len(t, calls, 2)
		for _, call := range calls {
			require.False(t, call.ArgsKeyID.Valid)
			require.Equal(t, args, call.Args)
		}
	})

	t.Run("Delete", func(t *testing.T) {
		t.Parallel()
		f := newDeleteFixture(t)
		encryptedChatID := insertPendingCalls(t, f.rawDB, f.sqlDB, f.cryptDBA, args, 2)
		plainChatID := insertPendingCalls(t, f.rawDB, f.sqlDB, f.rawDB, args, 2)
		markPendingCalls(t, f.sqlDB, encryptedChatID)
		markPendingCalls(t, f.sqlDB, plainChatID)
		require.Equal(t, 2, rawPendingMarkers(t, f.sqlDB, encryptedChatID))

		f.delete(t)

		requireAllKeysRevoked(f.ctx, t, f.rawDB)
		require.Empty(t, rawPendingCalls(t, f.sqlDB, encryptedChatID))
		plain := rawPendingCalls(t, f.sqlDB, plainChatID)
		require.Len(t, plain, 2)
		for _, call := range plain {
			require.Equal(t, args, call.Args)
		}
		// The markers hold no secret, so they survive and tell the chat
		// that the encrypted payload is gone.
		require.Equal(t, 2, rawPendingMarkers(t, f.sqlDB, encryptedChatID))
		require.Equal(t, 2, rawPendingMarkers(t, f.sqlDB, plainChatID))
	})

	// DeleteKeepsPostClaim: the delete keeps a claimed marker and its claim,
	// and a marker whose payload it removed can no longer be claimed.
	t.Run("DeleteKeepsPostClaim", func(t *testing.T) {
		t.Parallel()
		f := newDeleteFixture(t)
		chatID := insertPendingCalls(t, f.rawDB, f.sqlDB, f.cryptDBA, args, 3)
		markPendingCalls(t, f.sqlDB, chatID)
		live := livePendingClaims(t, f.sqlDB, chatID)
		require.Len(t, live, 2)

		cryptFDB, err := forkdb.From(f.cryptDBA)
		require.NoError(t, err)
		claimed := live[0]
		claimed.PostClaimID = uuid.New()
		row, err := cryptFDB.ClaimChatClientPendingMarkerPost(f.ctx, claimed)
		require.NoError(t, err)
		require.Equal(t, claimed.PostClaimID, row.PostClaimID.UUID)

		f.delete(t)

		requireAllKeysRevoked(f.ctx, t, f.rawDB)
		require.Empty(t, rawPendingCalls(t, f.sqlDB, chatID))
		require.Equal(t, 3, rawPendingMarkers(t, f.sqlDB, chatID))
		var kept uuid.NullUUID
		require.NoError(t, f.sqlDB.QueryRowContext(f.ctx,
			"SELECT post_claim_id FROM chat_client_pending_markers WHERE chat_id = $1 AND assistant_message_id = $2",
			chatID, claimed.AssistantMessageID).Scan(&kept))
		require.Equal(t, uuid.NullUUID{UUID: claimed.PostClaimID, Valid: true}, kept, "the claim survives the delete")

		rawFDB, err := forkdb.From(f.rawDB)
		require.NoError(t, err)
		unclaimed := live[1]
		unclaimed.PostClaimID = uuid.New()
		_, err = rawFDB.ClaimChatClientPendingMarkerPost(f.ctx, unclaimed)
		require.ErrorIs(t, err, sql.ErrNoRows, "a marker without its payload cannot be claimed")
	})
}

// livePendingClaims returns claim params, without a claim id, for the
// markers of the live messages of the chat.
func livePendingClaims(t *testing.T, sqlDB *sql.DB, chatID uuid.UUID) []forkdb.ClaimChatClientPendingMarkerPostParams {
	t.Helper()
	rows, err := sqlDB.QueryContext(t.Context(), `SELECT k.assistant_message_id, k.provider_call_id, k.original_input_digest
		FROM chat_client_pending_markers k
		JOIN chat_messages m ON m.id = k.assistant_message_id
		WHERE k.chat_id = $1 AND NOT m.deleted
		ORDER BY k.assistant_message_id`, chatID)
	require.NoError(t, err)
	defer rows.Close()
	var claims []forkdb.ClaimChatClientPendingMarkerPostParams
	for rows.Next() {
		claim := forkdb.ClaimChatClientPendingMarkerPostParams{ChatID: chatID}
		require.NoError(t, rows.Scan(&claim.AssistantMessageID, &claim.ProviderCallID, &claim.OriginalInputDigest))
		claims = append(claims, claim)
	}
	require.NoError(t, rows.Err())
	return claims
}

// markPendingCalls stores a marker for every pending call of the chat,
// including the calls of deleted messages.
func markPendingCalls(t *testing.T, sqlDB *sql.DB, chatID uuid.UUID) {
	t.Helper()
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO chat_client_pending_markers
		(chat_id, assistant_message_id, provider_call_id, original_input_digest)
		SELECT chat_id, assistant_message_id, provider_call_id, original_input_digest
		FROM chat_client_pending_calls WHERE chat_id = $1`, chatID)
	require.NoError(t, err)
}

// rawPendingMarkers counts the stored markers of the chat.
func rawPendingMarkers(t *testing.T, sqlDB *sql.DB, chatID uuid.UUID) (n int) {
	t.Helper()
	require.NoError(t, sqlDB.QueryRowContext(t.Context(),
		"SELECT count(*) FROM chat_client_pending_markers WHERE chat_id = $1", chatID).Scan(&n))
	return n
}

// insertEffectiveInputs stores n rewritten nested calls with input through
// store, so their effective inputs are encrypted when store is a dbcrypt
// store, and one rewritten call whose input was too large to store. It
// returns the chat's ID.
func insertEffectiveInputs(t *testing.T, rawDB, store database.Store, input string, n int) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	org, err := rawDB.GetDefaultOrganization(ctx)
	require.NoError(t, err)
	owner := dbgen.User(t, rawDB, database.User{})
	model := dbgen.ChatModelConfig(t, rawDB, database.ChatModelConfig{OrganizationID: org.ID})
	chat := dbgen.Chat(t, rawDB, database.Chat{OrganizationID: org.ID, OwnerID: owner.ID, LastModelConfigID: model.ID})
	raw, err := forkdb.From(rawDB)
	require.NoError(t, err)
	fdb, err := forkdb.From(store)
	require.NoError(t, err)
	for i := range n + 1 {
		now := dbtime.Now()
		requestID := uuid.New()
		digest := sha256.Sum256(requestID[:])
		msg := dbgen.ChatMessage(t, rawDB, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
		call, err := raw.InsertChatNestedCall(ctx, forkdb.InsertChatNestedCallParams{
			RequestID:          requestID,
			ProviderCallID:     fmt.Sprintf("call_%d", i),
			ActorID:            owner.ID,
			ToolID:             "coder:write_file",
			InputDigest:        digest[:],
			Input:              pqtype.NullRawMessage{RawMessage: json.RawMessage(`{}`), Valid: true},
			State:              "started",
			LeaseOwner:         uuid.NullUUID{UUID: uuid.New(), Valid: true},
			LeaseExpiresAt:     sql.NullTime{Time: now.Add(time.Minute), Valid: true},
			Now:                now,
			ChatID:             chat.ID,
			OrganizationID:     org.ID,
			AssistantMessageID: msg.ID,
		})
		require.NoError(t, err)
		params := forkdb.RecordChatNestedCallAdmissionParams{
			TouchedPaths: []string{}, RequestID: call.RequestID, ChatID: chat.ID, Fence: call.Fence,
			Rewritten: true, RewrittenBy: "pre_tool_use", Now: now,
			Input:      sql.NullString{String: input, Valid: true},
			InputBytes: int32(len(input)), //nolint:gosec // Test inputs fit.
		}
		if i == n {
			params.Input = sql.NullString{}
			params.InputBytes = forkdb.MaxChatNestedCallEffectiveInputBytes + 1
		}
		_, err = fdb.RecordChatNestedCallAdmission(ctx, params)
		require.NoError(t, err)
	}
	return chat.ID
}

// rawEffectiveInputs returns the stored effective inputs of the chat, the
// oversized one with no value.
func rawEffectiveInputs(t *testing.T, sqlDB *sql.DB, chatID uuid.UUID) (stored, oversized []forkdb.ChatNestedCallEffectiveInput) {
	t.Helper()
	rows, err := sqlDB.QueryContext(t.Context(),
		"SELECT request_id, input, input_key_id, input_bytes FROM chat_nested_call_effective_inputs WHERE chat_id = $1 ORDER BY request_id", chatID)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var in forkdb.ChatNestedCallEffectiveInput
		require.NoError(t, rows.Scan(&in.RequestID, &in.Input, &in.InputKeyID, &in.InputBytes))
		if in.Input.Valid {
			stored = append(stored, in)
		} else {
			oversized = append(oversized, in)
		}
	}
	require.NoError(t, rows.Err())
	return stored, oversized
}

// rawRewrittenCalls counts the calls of the chat that a hook rewrote.
func rawRewrittenCalls(t *testing.T, sqlDB *sql.DB, chatID uuid.UUID) (n int) {
	t.Helper()
	require.NoError(t, sqlDB.QueryRowContext(t.Context(),
		"SELECT count(*) FROM chat_nested_calls WHERE chat_id = $1 AND rewritten_by <> ''", chatID).Scan(&n))
	return n
}

func TestChatNestedCallEffectiveInputsKeyCommands(t *testing.T) {
	t.Parallel()
	// The largest stored input, with an escaped U+0000 and spacing that must
	// survive byte for byte.
	input := `{ "s":"\u0000", "pad":"` + strings.Repeat("x", forkdb.MaxChatNestedCallEffectiveInputBytes-26) + `" }`
	require.Len(t, input, forkdb.MaxChatNestedCallEffectiveInputBytes)

	t.Run("Rotate", func(t *testing.T) {
		t.Parallel()
		f := newRotateFixture(t)
		// More inputs than one page of the key commands.
		const count = 17
		chatID := insertEffectiveInputs(t, f.rawDB, f.cryptDBA, input, count)

		f.rotate(t)

		stored, oversized := rawEffectiveInputs(t, f.sqlDB, chatID)
		require.Len(t, stored, count)
		for _, in := range stored {
			require.Equal(t, f.cipherB.HexDigest(), in.InputKeyID.String)
			require.Equal(t, input, decryptRawString(t, f.cipherB, in.Input.String))
		}
		require.Len(t, oversized, 1, "an oversized input is skipped and kept")
		require.False(t, oversized[0].InputKeyID.Valid)
	})

	t.Run("DecryptErr", func(t *testing.T) {
		t.Parallel()
		f := newRotateFixture(t)
		cipherC := newCipher(t)
		const effective = `{"path":"secret-input"}`
		chatID := insertEffectiveInputs(t, f.rawDB, f.registerCipher(t, cipherC), effective, 1)

		err := f.rotateErr(t)
		var derr *dbcrypt.DecryptFailedError
		require.ErrorAs(t, err, &derr)
		require.NotContains(t, err.Error(), "secret-input")

		stored, _ := rawEffectiveInputs(t, f.sqlDB, chatID)
		require.Len(t, stored, 1)
		require.Equal(t, cipherC.HexDigest(), stored[0].InputKeyID.String)
		require.Equal(t, effective, decryptRawString(t, cipherC, stored[0].Input.String))
	})

	t.Run("Decrypt", func(t *testing.T) {
		t.Parallel()
		f := newDecryptFixture(t)
		chatID := insertEffectiveInputs(t, f.rawDB, f.cryptDBA, input, 2)

		f.decrypt(t)

		stored, oversized := rawEffectiveInputs(t, f.sqlDB, chatID)
		require.Len(t, stored, 2)
		for _, in := range stored {
			require.False(t, in.InputKeyID.Valid)
			require.Equal(t, input, in.Input.String)
		}
		require.Len(t, oversized, 1)
	})

	t.Run("Delete", func(t *testing.T) {
		t.Parallel()
		f := newDeleteFixture(t)
		encryptedChatID := insertEffectiveInputs(t, f.rawDB, f.cryptDBA, input, 2)
		plainChatID := insertEffectiveInputs(t, f.rawDB, f.rawDB, input, 2)

		f.delete(t)

		requireAllKeysRevoked(f.ctx, t, f.rawDB)
		stored, oversized := rawEffectiveInputs(t, f.sqlDB, encryptedChatID)
		require.Empty(t, stored)
		require.Len(t, oversized, 1, "an oversized input holds no secret")
		stored, oversized = rawEffectiveInputs(t, f.sqlDB, plainChatID)
		require.Len(t, stored, 2)
		require.Len(t, oversized, 1)
		// The calls stay, and rewritten_by tells a reader the input is gone.
		require.Equal(t, 3, rawRewrittenCalls(t, f.sqlDB, encryptedChatID))
	})
}
