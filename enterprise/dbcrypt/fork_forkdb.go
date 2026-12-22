package dbcrypt

// This file is fork code: it encrypts the secrets of fork tables, queried
// through package forkdb, like dbCrypt encrypts upstream's. See
// coderd/database/migrations/chatdmig/README.md#fork-queries.

import (
	"context"
	"database/sql"
	"strings"

	"github.com/google/uuid"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
)

var _ forkdb.Wrapper = (*dbCrypt)(nil)

func (db *dbCrypt) ForkUnwrap() database.Store {
	return db.Store
}

func (db *dbCrypt) ForkWrap(s forkdb.Store) forkdb.Store {
	return &forkCrypt{crypt: db, Store: s}
}

// forkCrypt encrypts plugins.config, chat_secret_answers.value,
// chat_client_pending_calls.args and chat_nested_call_effective_inputs.input.
// Queries that return no secret pass through the embedded store, for example
// RenewPluginLeases, which returns only ids and updated_at, the
// DeleteChatClientPendingCall and DeleteChatClientPendingCalls deletes,
// ClearChatNestedCallRewrite, and every chat_client_pending_markers query,
// the post claim too, since a marker holds no tool name, input or result.
type forkCrypt struct {
	crypt *dbCrypt
	forkdb.Store
}

func (db *forkCrypt) decryptPlugins(plugins []forkdb.Plugin) error {
	for i := range plugins {
		if err := db.crypt.decryptField(&plugins[i].Config, plugins[i].ConfigKeyID); err != nil {
			return err
		}
	}
	return nil
}

// encryptPluginConfig encrypts config unless it is blank, which stays
// plaintext with no key.
func (db *dbCrypt) encryptPluginConfig(config *string, keyID *sql.NullString) error {
	if strings.TrimSpace(*config) == "" {
		*keyID = sql.NullString{}
		return nil
	}
	return db.encryptField(config, keyID)
}

func (db *forkCrypt) InsertPlugin(ctx context.Context, params forkdb.InsertPluginParams) (forkdb.Plugin, error) {
	if err := db.crypt.encryptPluginConfig(&params.Config, &params.ConfigKeyID); err != nil {
		return forkdb.Plugin{}, err
	}
	plugin, err := db.Store.InsertPlugin(ctx, params)
	if err != nil {
		return forkdb.Plugin{}, err
	}
	if err := db.crypt.decryptField(&plugin.Config, plugin.ConfigKeyID); err != nil {
		return forkdb.Plugin{}, err
	}
	return plugin, nil
}

func (db *forkCrypt) GetPluginByID(ctx context.Context, id uuid.UUID) (forkdb.Plugin, error) {
	plugin, err := db.Store.GetPluginByID(ctx, id)
	if err != nil {
		return forkdb.Plugin{}, err
	}
	if err := db.crypt.decryptField(&plugin.Config, plugin.ConfigKeyID); err != nil {
		return forkdb.Plugin{}, err
	}
	return plugin, nil
}

func (db *forkCrypt) GetPluginsByOrganizationID(ctx context.Context, organizationID uuid.UUID) ([]forkdb.Plugin, error) {
	plugins, err := db.Store.GetPluginsByOrganizationID(ctx, organizationID)
	if err != nil {
		return nil, err
	}
	if err := db.decryptPlugins(plugins); err != nil {
		return nil, err
	}
	return plugins, nil
}

func (db *forkCrypt) AcquirePluginLeases(ctx context.Context, params forkdb.AcquirePluginLeasesParams) ([]forkdb.Plugin, error) {
	plugins, err := db.Store.AcquirePluginLeases(ctx, params)
	if err != nil {
		return nil, err
	}
	if err := db.decryptPlugins(plugins); err != nil {
		return nil, err
	}
	return plugins, nil
}

func (db *forkCrypt) UpdatePluginConfig(ctx context.Context, params forkdb.UpdatePluginConfigParams) (forkdb.Plugin, error) {
	if err := db.crypt.encryptPluginConfig(&params.Config, &params.ConfigKeyID); err != nil {
		return forkdb.Plugin{}, err
	}
	plugin, err := db.Store.UpdatePluginConfig(ctx, params)
	if err != nil {
		return forkdb.Plugin{}, err
	}
	if err := db.crypt.decryptField(&plugin.Config, plugin.ConfigKeyID); err != nil {
		return forkdb.Plugin{}, err
	}
	return plugin, nil
}

func (db *forkCrypt) UpdatePluginEnabled(ctx context.Context, params forkdb.UpdatePluginEnabledParams) (forkdb.Plugin, error) {
	plugin, err := db.Store.UpdatePluginEnabled(ctx, params)
	if err != nil {
		return forkdb.Plugin{}, err
	}
	if err := db.crypt.decryptField(&plugin.Config, plugin.ConfigKeyID); err != nil {
		return forkdb.Plugin{}, err
	}
	return plugin, nil
}

func (db *forkCrypt) InsertChatSecretAnswer(ctx context.Context, params forkdb.InsertChatSecretAnswerParams) error {
	if err := db.crypt.encryptField(&params.Value, &params.ValueKeyID); err != nil {
		return err
	}
	return db.Store.InsertChatSecretAnswer(ctx, params)
}

// InsertChatClientPendingCall validates the plaintext args before it
// encrypts them, because the CHECK of the table only bounds the length of
// ciphertext. It validates without a cipher too, so a caller sees the same
// error either way. Each insert encrypts with a new nonce, so a caller tells
// a retry from a conflict by the decrypted args that
// GetChatClientPendingCall returns, never by the stored bytes.
func (db *forkCrypt) InsertChatClientPendingCall(ctx context.Context, params forkdb.InsertChatClientPendingCallParams) (forkdb.ChatClientPendingCall, error) {
	if err := forkdb.ValidateChatClientPendingCallArgs(params.Args); err != nil {
		return forkdb.ChatClientPendingCall{}, err
	}
	// Only encryptField sets the key, so plaintext never claims one.
	params.ArgsKeyID = sql.NullString{}
	if err := db.crypt.encryptField(&params.Args, &params.ArgsKeyID); err != nil {
		return forkdb.ChatClientPendingCall{}, err
	}
	call, err := db.Store.InsertChatClientPendingCall(ctx, params)
	if err != nil {
		return forkdb.ChatClientPendingCall{}, err
	}
	if err := db.crypt.decryptField(&call.Args, call.ArgsKeyID); err != nil {
		return forkdb.ChatClientPendingCall{}, err
	}
	return call, nil
}

func (db *forkCrypt) GetChatClientPendingCall(ctx context.Context, params forkdb.GetChatClientPendingCallParams) (forkdb.ChatClientPendingCall, error) {
	call, err := db.Store.GetChatClientPendingCall(ctx, params)
	if err != nil {
		return forkdb.ChatClientPendingCall{}, err
	}
	if err := db.crypt.decryptField(&call.Args, call.ArgsKeyID); err != nil {
		return forkdb.ChatClientPendingCall{}, err
	}
	return call, nil
}

// RecordChatNestedCallAdmission validates the plaintext effective input
// before it encrypts it, because the CHECK of the table only bounds the
// length of ciphertext. An oversized input has no value, so nothing is
// encrypted. A call no hook rewrote writes no effective input.
func (db *forkCrypt) RecordChatNestedCallAdmission(ctx context.Context, params forkdb.RecordChatNestedCallAdmissionParams) (forkdb.RecordChatNestedCallAdmissionRow, error) {
	// Only encryptField sets the key, so plaintext never claims one.
	params.InputKeyID = sql.NullString{}
	if params.Rewritten {
		if err := forkdb.ValidateChatNestedCallEffectiveInput(params.Input, params.InputBytes); err != nil {
			return forkdb.RecordChatNestedCallAdmissionRow{}, err
		}
		if params.Input.Valid {
			if err := db.crypt.encryptField(&params.Input.String, &params.InputKeyID); err != nil {
				return forkdb.RecordChatNestedCallAdmissionRow{}, err
			}
		}
	}
	return db.Store.RecordChatNestedCallAdmission(ctx, params)
}

func (db *forkCrypt) GetChatNestedCallEffectiveInput(ctx context.Context, params forkdb.GetChatNestedCallEffectiveInputParams) (forkdb.ChatNestedCallEffectiveInput, error) {
	row, err := db.Store.GetChatNestedCallEffectiveInput(ctx, params)
	if err != nil {
		return forkdb.ChatNestedCallEffectiveInput{}, err
	}
	if row.Input.Valid {
		if err := db.crypt.decryptField(&row.Input.String, row.InputKeyID); err != nil {
			return forkdb.ChatNestedCallEffectiveInput{}, err
		}
	}
	return row, nil
}

func (db *forkCrypt) GetChatSecretAnswersByChatID(ctx context.Context, chatID uuid.UUID) ([]forkdb.ChatSecretAnswer, error) {
	answers, err := db.Store.GetChatSecretAnswersByChatID(ctx, chatID)
	if err != nil {
		return nil, err
	}
	for i := range answers {
		if err := db.crypt.decryptField(&answers[i].Value, answers[i].ValueKeyID); err != nil {
			return nil, err
		}
	}
	return answers, nil
}
