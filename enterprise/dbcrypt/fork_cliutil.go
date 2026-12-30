package dbcrypt

// This file is fork code: Rotate, Decrypt and Delete call these functions
// for chat_secret_answers, plugins, chat_client_pending_calls and
// chat_nested_call_effective_inputs, which reference dbcrypt_keys too, so
// revoking a key never fails on a row that the key still encrypts. No
// function logs or returns a secret: errors name only the keys of the row.

import (
	"context"
	"database/sql"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
)

// chatSecretAnswersPageSize bounds how many answers, each up to 16 KiB, a
// key command holds in memory at once.
const chatSecretAnswersPageSize = 100

// pluginConfigsPageSize bounds how many plugin configs a key command holds
// in memory at once.
const pluginConfigsPageSize = 100

// chatClientPendingCallsPageSize bounds how many pending calls, each up to
// 512 KiB of ciphertext, a key command holds in memory at once.
const chatClientPendingCallsPageSize = 16

// chatNestedCallEffectiveInputsPageSize bounds how many effective inputs,
// each up to 512 KiB of ciphertext, a key command holds in memory at once.
const chatNestedCallEffectiveInputsPageSize = 16

// forkRecryptSecrets decrypts the fork's encrypted columns and encrypts them
// again with the primary cipher of cryptStore, or leaves them decrypted when
// cryptStore has no primary cipher.
func forkRecryptSecrets(ctx context.Context, log slog.Logger, sqlDB *sql.DB, cryptStore database.Store) error {
	cryptDB, ok := cryptStore.(*dbCrypt)
	if !ok {
		return xerrors.Errorf("developer error: dbcrypt.New did not return *dbCrypt")
	}
	if err := forkRecryptChatSecretAnswers(ctx, log, sqlDB, cryptDB); err != nil {
		return err
	}
	if err := forkRecryptPluginConfigs(ctx, log, sqlDB, cryptDB); err != nil {
		return err
	}
	if err := forkRecryptChatClientPendingCalls(ctx, log, sqlDB, cryptDB); err != nil {
		return err
	}
	return forkRecryptChatNestedCallEffectiveInputs(ctx, log, sqlDB, cryptDB)
}

func forkRecryptChatSecretAnswers(ctx context.Context, log slog.Logger, sqlDB *sql.DB, cryptDB *dbCrypt) error {
	target := sql.NullString{String: cryptDB.primaryCipherDigest, Valid: cryptDB.primaryCipherDigest != ""}
	log.Info(ctx, "re-encrypting chat secret answers")
	var (
		count int
		after forkdb.ChatSecretAnswer
	)
	// Each page starts after the last answer of the previous one, so no
	// page rescans the answers that are already recrypted.
	for {
		answers, err := chatSecretAnswersNotEncryptedWith(ctx, sqlDB, target, after)
		if err != nil {
			return err
		}
		for _, answer := range answers {
			readValue, readKeyID := answer.Value, answer.ValueKeyID
			if err := cryptDB.decryptField(&answer.Value, answer.ValueKeyID); err != nil {
				return xerrors.Errorf("decrypt chat secret answer chat_id=%s tool_call_id=%s: %w", answer.ChatID, answer.ToolCallID, err)
			}
			keyID := sql.NullString{}
			if err := cryptDB.encryptField(&answer.Value, &keyID); err != nil {
				return xerrors.Errorf("encrypt chat secret answer chat_id=%s tool_call_id=%s: %w", answer.ChatID, answer.ToolCallID, err)
			}
			// An answer that was deleted or answered again meanwhile updates
			// no row, so a retry's new value is never replaced by the old one.
			if _, err := sqlDB.ExecContext(ctx,
				`UPDATE chat_secret_answers SET value = $1, value_key_id = $2
				WHERE chat_id = $3 AND tool_call_id = $4 AND value = $5 AND value_key_id IS NOT DISTINCT FROM $6`,
				answer.Value, keyID, answer.ChatID, answer.ToolCallID, readValue, readKeyID); err != nil {
				return xerrors.Errorf("update chat secret answer chat_id=%s tool_call_id=%s: %w", answer.ChatID, answer.ToolCallID, err)
			}
		}
		count += len(answers)
		if len(answers) < chatSecretAnswersPageSize {
			break
		}
		after = answers[len(answers)-1]
	}
	log.Info(ctx, "re-encrypted chat secret answers", slog.F("answer_count", count))
	return nil
}

// chatSecretAnswersNotEncryptedWith returns up to chatSecretAnswersPageSize
// answers whose key is not keyID, in key order after the answer after. The
// zero answer comes before every answer.
func chatSecretAnswersNotEncryptedWith(ctx context.Context, sqlDB *sql.DB, keyID sql.NullString, after forkdb.ChatSecretAnswer) ([]forkdb.ChatSecretAnswer, error) {
	rows, err := sqlDB.QueryContext(ctx,
		`SELECT chat_id, tool_call_id, value, value_key_id FROM chat_secret_answers
		WHERE value_key_id IS DISTINCT FROM $1 AND (chat_id, tool_call_id) > ($3, $4)
		ORDER BY chat_id, tool_call_id LIMIT $2`,
		keyID, chatSecretAnswersPageSize, after.ChatID, after.ToolCallID)
	if err != nil {
		return nil, xerrors.Errorf("get chat secret answers: %w", err)
	}
	defer rows.Close()
	var answers []forkdb.ChatSecretAnswer
	for rows.Next() {
		var answer forkdb.ChatSecretAnswer
		if err := rows.Scan(&answer.ChatID, &answer.ToolCallID, &answer.Value, &answer.ValueKeyID); err != nil {
			return nil, xerrors.Errorf("scan chat secret answer: %w", err)
		}
		answers = append(answers, answer)
	}
	if err := rows.Err(); err != nil {
		return nil, xerrors.Errorf("get chat secret answers: %w", err)
	}
	return answers, nil
}

func forkRecryptPluginConfigs(ctx context.Context, log slog.Logger, sqlDB *sql.DB, cryptDB *dbCrypt) error {
	target := sql.NullString{String: cryptDB.primaryCipherDigest, Valid: cryptDB.primaryCipherDigest != ""}
	log.Info(ctx, "re-encrypting plugin configs")
	var (
		count int
		after uuid.UUID
	)
	for {
		plugins, err := pluginConfigsNotEncryptedWith(ctx, sqlDB, target, after)
		if err != nil {
			return err
		}
		for _, plugin := range plugins {
			readConfig, readKeyID := plugin.Config, plugin.ConfigKeyID
			if err := cryptDB.decryptField(&plugin.Config, plugin.ConfigKeyID); err != nil {
				return xerrors.Errorf("decrypt plugin config id=%s: %w", plugin.ID, err)
			}
			keyID := sql.NullString{}
			if err := cryptDB.encryptPluginConfig(&plugin.Config, &keyID); err != nil {
				return xerrors.Errorf("encrypt plugin config id=%s: %w", plugin.ID, err)
			}
			// A blank config stays plaintext, so there is nothing to write.
			if plugin.Config == readConfig && keyID == readKeyID {
				continue
			}
			// A config that was updated meanwhile updates no row, so the new
			// config is never replaced by the old one. updated_at stays, so
			// running plugins do not restart for an unchanged config.
			if _, err := sqlDB.ExecContext(ctx,
				`UPDATE plugins SET config = $1, config_key_id = $2
				WHERE id = $3 AND config = $4 AND config_key_id IS NOT DISTINCT FROM $5`,
				plugin.Config, keyID, plugin.ID, readConfig, readKeyID); err != nil {
				return xerrors.Errorf("update plugin config id=%s: %w", plugin.ID, err)
			}
		}
		count += len(plugins)
		if len(plugins) < pluginConfigsPageSize {
			break
		}
		after = plugins[len(plugins)-1].ID
	}
	log.Info(ctx, "re-encrypted plugin configs", slog.F("plugin_count", count))
	return nil
}

// pluginConfigsNotEncryptedWith returns up to pluginConfigsPageSize plugins,
// with only their ID, config and key set, whose key is not keyID, in ID order
// after the plugin with ID after.
func pluginConfigsNotEncryptedWith(ctx context.Context, sqlDB *sql.DB, keyID sql.NullString, after uuid.UUID) ([]forkdb.Plugin, error) {
	rows, err := sqlDB.QueryContext(ctx,
		`SELECT id, config, config_key_id FROM plugins
		WHERE config_key_id IS DISTINCT FROM $1 AND id > $3
		ORDER BY id LIMIT $2`,
		keyID, pluginConfigsPageSize, after)
	if err != nil {
		return nil, xerrors.Errorf("get plugin configs: %w", err)
	}
	defer rows.Close()
	var plugins []forkdb.Plugin
	for rows.Next() {
		var plugin forkdb.Plugin
		if err := rows.Scan(&plugin.ID, &plugin.Config, &plugin.ConfigKeyID); err != nil {
			return nil, xerrors.Errorf("scan plugin config: %w", err)
		}
		plugins = append(plugins, plugin)
	}
	if err := rows.Err(); err != nil {
		return nil, xerrors.Errorf("get plugin configs: %w", err)
	}
	return plugins, nil
}

// forkRecryptChatClientPendingCalls recrypts every pending call, including
// the rows of deleted messages, which readers hide but which still reference
// the key.
func forkRecryptChatClientPendingCalls(ctx context.Context, log slog.Logger, sqlDB *sql.DB, cryptDB *dbCrypt) error {
	target := sql.NullString{String: cryptDB.primaryCipherDigest, Valid: cryptDB.primaryCipherDigest != ""}
	log.Info(ctx, "re-encrypting chat client pending calls")
	var (
		count int
		after int64
	)
	for {
		calls, err := chatClientPendingCallsNotEncryptedWith(ctx, sqlDB, target, after)
		if err != nil {
			return err
		}
		for _, call := range calls {
			readArgs, readKeyID := call.Args, call.ArgsKeyID
			if err := cryptDB.decryptField(&call.Args, call.ArgsKeyID); err != nil {
				return xerrors.Errorf("decrypt chat client pending call chat_id=%s assistant_message_id=%d: %w", call.ChatID, call.AssistantMessageID, err)
			}
			keyID := sql.NullString{}
			if err := cryptDB.encryptField(&call.Args, &keyID); err != nil {
				return xerrors.Errorf("encrypt chat client pending call chat_id=%s assistant_message_id=%d: %w", call.ChatID, call.AssistantMessageID, err)
			}
			// A row is never updated, only deleted and inserted again, so a
			// row that changed meanwhile updates nothing and keeps its args.
			if _, err := sqlDB.ExecContext(ctx,
				`UPDATE chat_client_pending_calls SET args = $1, args_key_id = $2
				WHERE assistant_message_id = $3 AND args = $4 AND args_key_id IS NOT DISTINCT FROM $5`,
				call.Args, keyID, call.AssistantMessageID, readArgs, readKeyID); err != nil {
				return xerrors.Errorf("update chat client pending call chat_id=%s assistant_message_id=%d: %w", call.ChatID, call.AssistantMessageID, err)
			}
		}
		count += len(calls)
		if len(calls) < chatClientPendingCallsPageSize {
			break
		}
		after = calls[len(calls)-1].AssistantMessageID
	}
	log.Info(ctx, "re-encrypted chat client pending calls", slog.F("pending_call_count", count))
	return nil
}

// chatClientPendingCallsNotEncryptedWith returns up to
// chatClientPendingCallsPageSize pending calls, with only their keys, args
// and key set, whose key is not keyID, in assistant message order after the
// message with ID after. It skips no row of a deleted message.
func chatClientPendingCallsNotEncryptedWith(ctx context.Context, sqlDB *sql.DB, keyID sql.NullString, after int64) ([]forkdb.ChatClientPendingCall, error) {
	rows, err := sqlDB.QueryContext(ctx,
		`SELECT chat_id, assistant_message_id, args, args_key_id FROM chat_client_pending_calls
		WHERE args_key_id IS DISTINCT FROM $1 AND assistant_message_id > $3
		ORDER BY assistant_message_id LIMIT $2`,
		keyID, chatClientPendingCallsPageSize, after)
	if err != nil {
		return nil, xerrors.Errorf("get chat client pending calls: %w", err)
	}
	defer rows.Close()
	var calls []forkdb.ChatClientPendingCall
	for rows.Next() {
		var call forkdb.ChatClientPendingCall
		if err := rows.Scan(&call.ChatID, &call.AssistantMessageID, &call.Args, &call.ArgsKeyID); err != nil {
			return nil, xerrors.Errorf("scan chat client pending call: %w", err)
		}
		calls = append(calls, call)
	}
	if err := rows.Err(); err != nil {
		return nil, xerrors.Errorf("get chat client pending calls: %w", err)
	}
	return calls, nil
}

// forkRecryptChatNestedCallEffectiveInputs recrypts every stored effective
// input. An oversized input has no value and no key, so it is never read.
func forkRecryptChatNestedCallEffectiveInputs(ctx context.Context, log slog.Logger, sqlDB *sql.DB, cryptDB *dbCrypt) error {
	target := sql.NullString{String: cryptDB.primaryCipherDigest, Valid: cryptDB.primaryCipherDigest != ""}
	log.Info(ctx, "re-encrypting chat nested call effective inputs")
	var (
		count int
		after uuid.UUID
	)
	for {
		inputs, err := chatNestedCallEffectiveInputsNotEncryptedWith(ctx, sqlDB, target, after)
		if err != nil {
			return err
		}
		for _, in := range inputs {
			readInput, readKeyID := in.Input.String, in.InputKeyID
			if err := cryptDB.decryptField(&in.Input.String, in.InputKeyID); err != nil {
				return xerrors.Errorf("decrypt chat nested call effective input request_id=%s: %w", in.RequestID, err)
			}
			keyID := sql.NullString{}
			if err := cryptDB.encryptField(&in.Input.String, &keyID); err != nil {
				return xerrors.Errorf("encrypt chat nested call effective input request_id=%s: %w", in.RequestID, err)
			}
			// A row that was written again or deleted meanwhile updates
			// nothing, so the newer input is never replaced by the old one.
			if _, err := sqlDB.ExecContext(ctx,
				`UPDATE chat_nested_call_effective_inputs SET input = $1, input_key_id = $2
				WHERE request_id = $3 AND input = $4 AND input_key_id IS NOT DISTINCT FROM $5`,
				in.Input.String, keyID, in.RequestID, readInput, readKeyID); err != nil {
				return xerrors.Errorf("update chat nested call effective input request_id=%s: %w", in.RequestID, err)
			}
		}
		count += len(inputs)
		if len(inputs) < chatNestedCallEffectiveInputsPageSize {
			break
		}
		after = inputs[len(inputs)-1].RequestID
	}
	log.Info(ctx, "re-encrypted chat nested call effective inputs", slog.F("effective_input_count", count))
	return nil
}

// chatNestedCallEffectiveInputsNotEncryptedWith returns up to
// chatNestedCallEffectiveInputsPageSize effective inputs that have a value,
// with only their request ID, input and key set, whose key is not keyID, in
// request ID order after the request ID after.
func chatNestedCallEffectiveInputsNotEncryptedWith(ctx context.Context, sqlDB *sql.DB, keyID sql.NullString, after uuid.UUID) ([]forkdb.ChatNestedCallEffectiveInput, error) {
	rows, err := sqlDB.QueryContext(ctx,
		`SELECT request_id, input, input_key_id FROM chat_nested_call_effective_inputs
		WHERE input IS NOT NULL AND input_key_id IS DISTINCT FROM $1 AND request_id > $3
		ORDER BY request_id LIMIT $2`,
		keyID, chatNestedCallEffectiveInputsPageSize, after)
	if err != nil {
		return nil, xerrors.Errorf("get chat nested call effective inputs: %w", err)
	}
	defer rows.Close()
	var inputs []forkdb.ChatNestedCallEffectiveInput
	for rows.Next() {
		var in forkdb.ChatNestedCallEffectiveInput
		if err := rows.Scan(&in.RequestID, &in.Input, &in.InputKeyID); err != nil {
			return nil, xerrors.Errorf("scan chat nested call effective input: %w", err)
		}
		inputs = append(inputs, in)
	}
	if err := rows.Err(); err != nil {
		return nil, xerrors.Errorf("get chat nested call effective inputs: %w", err)
	}
	return inputs, nil
}

// forkDeleteEncryptedSecrets deletes the encrypted chat secret answers, since
// an answer is only usable for a day and the user answers again. It deletes
// the encrypted chat client pending calls too, since no other input may
// stand in for the effective input of a call. It keeps their
// chat_client_pending_markers, which hold no secret, with any post claim
// they hold, so the chat still knows the call was pending. A marker left
// without its pending call can no longer be claimed. It deletes the
// encrypted effective inputs of nested calls for the same reason, and keeps
// the calls, whose rewritten_by then tells a reader the input is gone. It clears
// encrypted plugin configs instead of deleting the plugins, like upstream
// clears ai_providers.settings, so an admin sets the config again. Bumping
// updated_at restarts running plugins with the cleared config.
func forkDeleteEncryptedSecrets(ctx context.Context, sqlDB *sql.DB) error {
	if _, err := sqlDB.ExecContext(ctx, `DELETE FROM chat_secret_answers WHERE value_key_id IS NOT NULL`); err != nil {
		return xerrors.Errorf("delete encrypted chat secret answers: %w", err)
	}
	if _, err := sqlDB.ExecContext(ctx, `DELETE FROM chat_client_pending_calls WHERE args_key_id IS NOT NULL`); err != nil {
		return xerrors.Errorf("delete encrypted chat client pending calls: %w", err)
	}
	if _, err := sqlDB.ExecContext(ctx, `DELETE FROM chat_nested_call_effective_inputs WHERE input_key_id IS NOT NULL`); err != nil {
		return xerrors.Errorf("delete encrypted chat nested call effective inputs: %w", err)
	}
	if _, err := sqlDB.ExecContext(ctx,
		`UPDATE plugins SET config = '', config_key_id = NULL, updated_at = now() WHERE config_key_id IS NOT NULL`); err != nil {
		return xerrors.Errorf("clear encrypted plugin configs: %w", err)
	}
	return nil
}
