package dbcrypt

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
)

// TestForkQueries checks that fork queries run through dbCrypt, which wraps
// the store in deployments with encryption keys.
func TestForkQueries(t *testing.T) {
	t.Parallel()

	_, crypt, _ := setup(t)
	fdb, err := forkdb.From(crypt)
	require.NoError(t, err)
	_, err = fdb.GetChatSubagentByChatID(context.Background(), uuid.New())
	require.ErrorIs(t, err, sql.ErrNoRows)
}

func TestPlugins(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const config = `{"token":"plugin-secret"}`

	// setupFork returns the fork queries of the raw store and of the
	// encrypting store.
	setupFork := func(t *testing.T) (database.Store, forkdb.Store, *dbCrypt, forkdb.Store, []Cipher) {
		t.Helper()
		db, crypt, ciphers := setup(t)
		raw, err := forkdb.From(db)
		require.NoError(t, err)
		fcrypt, err := forkdb.From(crypt)
		require.NoError(t, err)
		return db, raw, crypt, fcrypt, ciphers
	}
	insertPlugin := func(t *testing.T, db database.Store, crypt *dbCrypt, ciphers []Cipher) forkdb.Plugin {
		t.Helper()
		org := dbgen.Organization(t, db, database.Organization{})
		user := dbgen.User(t, db, database.User{})
		file := dbgen.File(t, db, database.File{CreatedBy: user.ID})
		plugin := dbgen.Plugin(t, crypt, forkdb.Plugin{
			OrganizationID: org.ID,
			FileID:         file.ID,
			CreatedBy:      user.ID,
			Config:         config,
			Enabled:        true,
		})
		requirePluginDecrypted(t, plugin, ciphers, config)
		return plugin
	}
	requireRawEncrypted := func(t *testing.T, raw forkdb.Store, id uuid.UUID, ciphers []Cipher, want string) {
		t.Helper()
		got, err := raw.GetPluginByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, ciphers[0].HexDigest(), got.ConfigKeyID.String)
		requireEncryptedEquals(t, ciphers[0], got.Config, want)
	}

	t.Run("InsertPlugin", func(t *testing.T) {
		t.Parallel()
		db, raw, crypt, _, ciphers := setupFork(t)
		plugin := insertPlugin(t, db, crypt, ciphers)
		requireRawEncrypted(t, raw, plugin.ID, ciphers, config)
	})

	t.Run("InsertPluginEmptyConfig", func(t *testing.T) {
		t.Parallel()
		db, raw, crypt, _, _ := setupFork(t)
		org := dbgen.Organization(t, db, database.Organization{})
		user := dbgen.User(t, db, database.User{})
		file := dbgen.File(t, db, database.File{CreatedBy: user.ID})
		plugin := dbgen.Plugin(t, crypt, forkdb.Plugin{OrganizationID: org.ID, FileID: file.ID, CreatedBy: user.ID})
		got, err := raw.GetPluginByID(ctx, plugin.ID)
		require.NoError(t, err)
		require.Empty(t, got.Config)
		require.False(t, got.ConfigKeyID.Valid)
	})

	t.Run("GetPluginByID", func(t *testing.T) {
		t.Parallel()
		db, _, crypt, fcrypt, ciphers := setupFork(t)
		plugin := insertPlugin(t, db, crypt, ciphers)
		got, err := fcrypt.GetPluginByID(ctx, plugin.ID)
		require.NoError(t, err)
		requirePluginDecrypted(t, got, ciphers, config)
	})

	t.Run("GetPluginsByOrganizationID", func(t *testing.T) {
		t.Parallel()
		db, _, crypt, fcrypt, ciphers := setupFork(t)
		plugin := insertPlugin(t, db, crypt, ciphers)
		got, err := fcrypt.GetPluginsByOrganizationID(ctx, plugin.OrganizationID)
		require.NoError(t, err)
		require.Len(t, got, 1)
		requirePluginDecrypted(t, got[0], ciphers, config)
	})

	t.Run("AcquirePluginLeases", func(t *testing.T) {
		t.Parallel()
		db, _, crypt, fcrypt, ciphers := setupFork(t)
		plugin := insertPlugin(t, db, crypt, ciphers)
		got, err := fcrypt.AcquirePluginLeases(ctx, forkdb.AcquirePluginLeasesParams{
			RunnerID:     uuid.New(),
			LeaseSeconds: 30,
			MaxPlugins:   10,
		})
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Equal(t, plugin.ID, got[0].ID)
		requirePluginDecrypted(t, got[0], ciphers, config)
	})

	t.Run("UpdatePluginConfig", func(t *testing.T) {
		t.Parallel()
		db, raw, crypt, fcrypt, ciphers := setupFork(t)
		plugin := insertPlugin(t, db, crypt, ciphers)
		const updated = `{"token":"rotated-secret"}`
		got, err := fcrypt.UpdatePluginConfig(ctx, forkdb.UpdatePluginConfigParams{
			ID:        plugin.ID,
			Config:    updated,
			UpdatedAt: dbtime.Now(),
		})
		require.NoError(t, err)
		requirePluginDecrypted(t, got, ciphers, updated)
		requireRawEncrypted(t, raw, plugin.ID, ciphers, updated)
	})

	t.Run("UpdatePluginEnabled", func(t *testing.T) {
		t.Parallel()
		db, _, crypt, fcrypt, ciphers := setupFork(t)
		plugin := insertPlugin(t, db, crypt, ciphers)
		got, err := fcrypt.UpdatePluginEnabled(ctx, forkdb.UpdatePluginEnabledParams{
			ID:        plugin.ID,
			Enabled:   false,
			UpdatedAt: dbtime.Now(),
		})
		require.NoError(t, err)
		require.False(t, got.Enabled)
		requirePluginDecrypted(t, got, ciphers, config)
	})

	t.Run("InTx", func(t *testing.T) {
		t.Parallel()
		db, raw, crypt, _, ciphers := setupFork(t)
		plugin := insertPlugin(t, db, crypt, ciphers)
		const updated = `{"token":"tx-secret"}`
		err := forkdb.InTx(crypt, func(_ database.Store, ftx forkdb.Store) error {
			got, err := ftx.UpdatePluginConfig(ctx, forkdb.UpdatePluginConfigParams{
				ID:        plugin.ID,
				Config:    updated,
				UpdatedAt: dbtime.Now(),
			})
			if err != nil {
				return err
			}
			requirePluginDecrypted(t, got, ciphers, updated)
			return nil
		}, nil)
		require.NoError(t, err)
		requireRawEncrypted(t, raw, plugin.ID, ciphers, updated)
	})
}

func requirePluginDecrypted(t *testing.T, plugin forkdb.Plugin, ciphers []Cipher, want string) {
	t.Helper()
	require.Equal(t, want, plugin.Config)
	require.Equal(t, ciphers[0].HexDigest(), plugin.ConfigKeyID.String)
}

func TestChatSecretAnswers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const value = "chat-secret-answer"
	db, crypt, ciphers := setup(t)
	raw, err := forkdb.From(db)
	require.NoError(t, err)
	fcrypt, err := forkdb.From(crypt)
	require.NoError(t, err)

	org, err := db.GetDefaultOrganization(ctx)
	require.NoError(t, err)
	owner := dbgen.User(t, db, database.User{})
	model := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{OrganizationID: org.ID})
	chat := dbgen.Chat(t, db, database.Chat{OrganizationID: org.ID, OwnerID: owner.ID, LastModelConfigID: model.ID})

	err = fcrypt.InsertChatSecretAnswer(ctx, forkdb.InsertChatSecretAnswerParams{
		ChatID:     chat.ID,
		ToolCallID: "call_1",
		Value:      value,
	})
	require.NoError(t, err)

	stored, err := raw.GetChatSecretAnswersByChatID(ctx, chat.ID)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	require.Equal(t, ciphers[0].HexDigest(), stored[0].ValueKeyID.String)
	requireEncryptedEquals(t, ciphers[0], stored[0].Value, value)

	answers, err := fcrypt.GetChatSecretAnswersByChatID(ctx, chat.ID)
	require.NoError(t, err)
	require.Len(t, answers, 1)
	require.Equal(t, value, answers[0].Value)
	require.Equal(t, "call_1", answers[0].ToolCallID)
}

// pendingCallFixture holds a chat with an encrypting and a raw fork store
// over one isolated database. crypt has no cipher when ciphers is empty.
type pendingCallFixture struct {
	rawDB   database.Store
	sqlDB   *sql.DB
	raw     forkdb.Store
	fcrypt  forkdb.Store
	crypt   *dbCrypt
	ciphers []Cipher
	chat    database.Chat
}

func newPendingCallFixture(t *testing.T, ciphers ...Cipher) *pendingCallFixture {
	t.Helper()
	rawDB, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	store, err := New(context.Background(), rawDB, ciphers...)
	require.NoError(t, err)
	crypt, ok := store.(*dbCrypt)
	require.True(t, ok)
	raw, err := forkdb.From(rawDB)
	require.NoError(t, err)
	fcrypt, err := forkdb.From(crypt)
	require.NoError(t, err)
	org, err := rawDB.GetDefaultOrganization(context.Background())
	require.NoError(t, err)
	owner := dbgen.User(t, rawDB, database.User{})
	model := dbgen.ChatModelConfig(t, rawDB, database.ChatModelConfig{OrganizationID: org.ID})
	chat := dbgen.Chat(t, rawDB, database.Chat{OrganizationID: org.ID, OwnerID: owner.ID, LastModelConfigID: model.ID})
	return &pendingCallFixture{rawDB: rawDB, sqlDB: sqlDB, raw: raw, fcrypt: fcrypt, crypt: crypt, ciphers: ciphers, chat: chat}
}

func (f *pendingCallFixture) message(t *testing.T) database.ChatMessage {
	t.Helper()
	return dbgen.ChatMessage(t, f.rawDB, database.ChatMessage{ChatID: f.chat.ID, Role: database.ChatMessageRoleAssistant})
}

func (f *pendingCallFixture) params(msg database.ChatMessage, args string) forkdb.InsertChatClientPendingCallParams {
	digest := sha256.Sum256([]byte(`{"command":"coder navigate /"}`))
	return forkdb.InsertChatClientPendingCallParams{
		ProviderCallID:      "call_1",
		ToolName:            "coder_navigate",
		Args:                args,
		OriginalInputDigest: digest[:],
		Now:                 dbtime.Now(),
		ChatID:              f.chat.ID,
		AssistantMessageID:  msg.ID,
	}
}

func getPendingCall(store forkdb.Store, chatID uuid.UUID, msg database.ChatMessage) (forkdb.ChatClientPendingCall, error) {
	return store.GetChatClientPendingCall(context.Background(), forkdb.GetChatClientPendingCallParams{ChatID: chatID, AssistantMessageID: msg.ID})
}

// requireStoredEncrypted checks that the raw row holds args encrypted with
// the primary cipher.
func (f *pendingCallFixture) requireStoredEncrypted(t *testing.T, msg database.ChatMessage, args string) {
	t.Helper()
	stored, err := getPendingCall(f.raw, f.chat.ID, msg)
	require.NoError(t, err)
	require.Equal(t, f.ciphers[0].HexDigest(), stored.ArgsKeyID.String)
	require.NotEqual(t, args, stored.Args)
	requireEncryptedEquals(t, f.ciphers[0], stored.Args, args)
}

func TestChatClientPendingCalls(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Every valid JSON object keeps its exact bytes, including values that
	// jsonb rejects, a lone surrogate, duplicate keys and outer spacing.
	accepted := map[string]string{
		"spaced":          `{"b": 1,  "a":[2]}`,
		"escaped nul":     `{"s":"a\u0000b"}`,
		"huge number":     `{"n":1e200000}`,
		"lone surrogate":  `{"s":"\ud800"}`,
		"duplicate keys":  `{"a":1,"a":2}`,
		"outer spacing":   " \t\r\n{\"a\":\"\\/\"} \n",
		"exactly 256 KiB": `{"a":"` + strings.Repeat("x", forkdb.MaxChatClientPendingCallArgsBytes-8) + `"}`,
	}

	t.Run("EncryptedRoundtrip", func(t *testing.T) {
		t.Parallel()
		f := newPendingCallFixture(t, initCipher(t))
		for name, args := range accepted {
			msg := f.message(t)
			call, err := f.fcrypt.InsertChatClientPendingCall(ctx, f.params(msg, args))
			require.NoError(t, err, name)
			require.Equal(t, args, call.Args, name)
			require.Equal(t, f.ciphers[0].HexDigest(), call.ArgsKeyID.String, name)
			f.requireStoredEncrypted(t, msg, args)
			got, err := getPendingCall(f.fcrypt, f.chat.ID, msg)
			require.NoError(t, err, name)
			require.Equal(t, call, got, name)
		}
	})

	t.Run("PlaintextRoundtrip", func(t *testing.T) {
		t.Parallel()
		f := newPendingCallFixture(t)
		for name, args := range accepted {
			msg := f.message(t)
			params := f.params(msg, args)
			// A key the caller sets is dropped, so plaintext never claims
			// one. This key is not in dbcrypt_keys, so keeping it would
			// fail the insert.
			params.ArgsKeyID = sql.NullString{String: "caller-key", Valid: true}
			call, err := f.fcrypt.InsertChatClientPendingCall(ctx, params)
			require.NoError(t, err, name)
			require.Equal(t, args, call.Args, name)
			require.False(t, call.ArgsKeyID.Valid, name)
			stored, err := getPendingCall(f.raw, f.chat.ID, msg)
			require.NoError(t, err, name)
			require.Equal(t, call, stored, name)
		}
	})

	// The args are checked before encryption, with or without a cipher,
	// and the error never holds them.
	t.Run("InvalidArgs", func(t *testing.T) {
		t.Parallel()
		for _, ciphers := range [][]Cipher{{initCipher(t)}, nil} {
			withCipher := len(ciphers) > 0
			f := newPendingCallFixture(t, ciphers...)
			for name, args := range map[string]string{
				"empty":        ``,
				"blank":        ` `,
				"null":         `null`,
				"array":        `[{"a":1}]`,
				"string":       `"{}"`,
				"malformed":    `{"secret":`,
				"trailing":     `{"secret":1} x`,
				"invalid utf8": "{\"secret\":\"\xff\"}",
				"raw nul":      "{\"secret\":\"\x00\"}",
				"oversized":    `{"secret":"` + strings.Repeat("x", forkdb.MaxChatClientPendingCallArgsBytes-12) + `"}`,
			} {
				msg := f.message(t)
				_, err := f.fcrypt.InsertChatClientPendingCall(ctx, f.params(msg, args))
				require.ErrorIs(t, err, forkdb.ErrInvalidChatClientPendingCallArgs, "%s, cipher %t", name, withCipher)
				require.NotContains(t, err.Error(), "secret", name)
				_, err = getPendingCall(f.raw, f.chat.ID, msg)
				require.ErrorIs(t, err, sql.ErrNoRows, "%s inserts no row", name)
			}
		}
	})

	t.Run("ConflictAndCleanup", func(t *testing.T) {
		t.Parallel()
		f := newPendingCallFixture(t, initCipher(t))
		msg := f.message(t)
		const args = `{"command":"first"}`
		first, err := f.fcrypt.InsertChatClientPendingCall(ctx, f.params(msg, args))
		require.NoError(t, err)

		// A retry and a conflict return no row, and the first row holds.
		_, err = f.fcrypt.InsertChatClientPendingCall(ctx, f.params(msg, args))
		require.ErrorIs(t, err, sql.ErrNoRows, "a retry")
		_, err = f.fcrypt.InsertChatClientPendingCall(ctx, f.params(msg, `{"command":"second"}`))
		require.ErrorIs(t, err, sql.ErrNoRows, "a conflict")
		got, err := getPendingCall(f.fcrypt, f.chat.ID, msg)
		require.NoError(t, err)
		require.Equal(t, first, got)
		f.requireStoredEncrypted(t, msg, args)

		// A deleted message hides its row, and Delete still removes it.
		_, err = f.sqlDB.ExecContext(ctx, "UPDATE chat_messages SET deleted = true WHERE id = $1", msg.ID)
		require.NoError(t, err)
		_, err = getPendingCall(f.fcrypt, f.chat.ID, msg)
		require.ErrorIs(t, err, sql.ErrNoRows)
		n, err := f.fcrypt.DeleteChatClientPendingCall(ctx, forkdb.DeleteChatClientPendingCallParams{ChatID: f.chat.ID, AssistantMessageID: msg.ID, ProviderCallID: "call_1"})
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		var left int
		require.NoError(t, f.sqlDB.QueryRowContext(ctx, "SELECT count(*) FROM chat_client_pending_calls WHERE assistant_message_id = $1", msg.ID).Scan(&left))
		require.Zero(t, left)
	})

	// A row the cipher cannot decrypt fails the read, and the error holds
	// neither the stored bytes nor plaintext.
	t.Run("DecryptFailure", func(t *testing.T) {
		t.Parallel()
		f := newPendingCallFixture(t, initCipher(t))
		for name, stored := range map[string]string{
			"wrong ciphertext": fakeBase64RandomData(t, 64),
			"not base64":       "not-base64!",
		} {
			msg := f.message(t)
			params := f.params(msg, stored)
			params.ArgsKeyID = sql.NullString{String: f.ciphers[0].HexDigest(), Valid: true}
			_, err := f.raw.InsertChatClientPendingCall(ctx, params)
			require.NoError(t, err, name)
			_, err = getPendingCall(f.fcrypt, f.chat.ID, msg)
			var derr *DecryptFailedError
			require.ErrorAs(t, err, &derr, name)
			require.NotContains(t, err.Error(), stored, name)
		}
	})

	t.Run("InTx", func(t *testing.T) {
		t.Parallel()
		f := newPendingCallFixture(t, initCipher(t))
		const args = `{"command":"tx"}`
		rolledBack, committed := f.message(t), f.message(t)
		errRollback := xerrors.New("roll back")
		err := forkdb.InTx(f.crypt, func(_ database.Store, ftx forkdb.Store) error {
			call, err := ftx.InsertChatClientPendingCall(ctx, f.params(rolledBack, args))
			require.NoError(t, err)
			require.Equal(t, args, call.Args)
			return errRollback
		}, nil)
		require.ErrorIs(t, err, errRollback)
		_, err = getPendingCall(f.raw, f.chat.ID, rolledBack)
		require.ErrorIs(t, err, sql.ErrNoRows, "a rolled back insert leaves no row")

		err = forkdb.InTx(f.crypt, func(_ database.Store, ftx forkdb.Store) error {
			if _, err := ftx.InsertChatClientPendingCall(ctx, f.params(committed, args)); err != nil {
				return err
			}
			got, err := getPendingCall(ftx, f.chat.ID, committed)
			if err != nil {
				return err
			}
			require.Equal(t, args, got.Args)
			return nil
		}, nil)
		require.NoError(t, err)
		f.requireStoredEncrypted(t, committed, args)
	})

	// The marker queries pass through: they read no args, so they work on
	// an encrypted row and on a row the cipher cannot decrypt.
	t.Run("Marker", func(t *testing.T) {
		t.Parallel()
		f := newPendingCallFixture(t, initCipher(t))
		encrypted, undecryptable := f.message(t), f.message(t)
		_, err := f.fcrypt.InsertChatClientPendingCall(ctx, f.params(encrypted, `{"command":"secret-args"}`))
		require.NoError(t, err)
		broken := f.params(undecryptable, fakeBase64RandomData(t, 64))
		broken.ArgsKeyID = sql.NullString{String: f.ciphers[0].HexDigest(), Valid: true}
		_, err = f.raw.InsertChatClientPendingCall(ctx, broken)
		require.NoError(t, err)

		for name, msg := range map[string]database.ChatMessage{"encrypted": encrypted, "undecryptable": undecryptable} {
			pending := f.params(msg, "")
			marker, err := f.fcrypt.InsertChatClientPendingMarker(ctx, forkdb.InsertChatClientPendingMarkerParams{
				ChatID:              f.chat.ID,
				AssistantMessageID:  msg.ID,
				ProviderCallID:      pending.ProviderCallID,
				OriginalInputDigest: pending.OriginalInputDigest,
				Now:                 dbtime.Now(),
			})
			require.NoError(t, err, name)
			got, err := f.fcrypt.GetChatClientPendingMarker(ctx, forkdb.GetChatClientPendingMarkerParams{ChatID: f.chat.ID, AssistantMessageID: msg.ID})
			require.NoError(t, err, name)
			require.Equal(t, marker, got, name)

			// The claim reads no args, so it passes through for a payload
			// that cannot be decrypted too.
			claimID := uuid.New()
			claimed, err := f.fcrypt.ClaimChatClientPendingMarkerPost(ctx, forkdb.ClaimChatClientPendingMarkerPostParams{
				PostClaimID:         claimID,
				ChatID:              f.chat.ID,
				AssistantMessageID:  msg.ID,
				ProviderCallID:      pending.ProviderCallID,
				OriginalInputDigest: pending.OriginalInputDigest,
			})
			require.NoError(t, err, name)
			require.Equal(t, uuid.NullUUID{UUID: claimID, Valid: true}, claimed.PostClaimID, name)
			got, err = f.fcrypt.GetChatClientPendingMarker(ctx, forkdb.GetChatClientPendingMarkerParams{ChatID: f.chat.ID, AssistantMessageID: msg.ID})
			require.NoError(t, err, name)
			require.Equal(t, claimed, got, name)
		}

		n, err := f.fcrypt.DeleteChatClientPendingMarker(ctx, forkdb.DeleteChatClientPendingMarkerParams{ChatID: f.chat.ID, AssistantMessageID: encrypted.ID, ProviderCallID: "call_1"})
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		n, err = f.fcrypt.DeleteChatClientPendingMarkers(ctx, f.chat.ID)
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
	})
}
