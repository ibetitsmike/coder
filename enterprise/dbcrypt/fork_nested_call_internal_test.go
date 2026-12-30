package dbcrypt

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
)

// nestedCall inserts an open nested call through the raw store and returns
// the admission params for it.
func (f *pendingCallFixture) nestedCall(t *testing.T, input string) forkdb.RecordChatNestedCallAdmissionParams {
	t.Helper()
	now := dbtime.Now()
	requestID := uuid.New()
	digest := sha256.Sum256(requestID[:])
	call, err := f.raw.InsertChatNestedCall(context.Background(), forkdb.InsertChatNestedCallParams{
		RequestID:          requestID,
		ProviderCallID:     "call_outer",
		ActorID:            f.chat.OwnerID,
		ToolID:             "coder:write_file",
		InputDigest:        digest[:],
		Input:              pqtype.NullRawMessage{RawMessage: json.RawMessage(`{"path":"a.txt"}`), Valid: true},
		State:              "started",
		LeaseOwner:         uuid.NullUUID{UUID: uuid.New(), Valid: true},
		LeaseExpiresAt:     sql.NullTime{Time: now.Add(time.Minute), Valid: true},
		Now:                now,
		ChatID:             f.chat.ID,
		OrganizationID:     f.chat.OrganizationID,
		AssistantMessageID: f.message(t).ID,
	})
	require.NoError(t, err)
	params := forkdb.RecordChatNestedCallAdmissionParams{
		TouchedPaths: []string{"/w/a.txt"},
		RequestID:    call.RequestID,
		ChatID:       call.ChatID,
		Fence:        call.Fence,
		Rewritten:    true,
		RewrittenBy:  "pre_tool_use",
		Now:          now,
		InputBytes:   int32(len(input)), //nolint:gosec // Test inputs are small.
	}
	if len(input) <= forkdb.MaxChatNestedCallEffectiveInputBytes {
		params.Input = sql.NullString{String: input, Valid: true}
	}
	return params
}

func getEffectiveInput(store forkdb.Store, params forkdb.RecordChatNestedCallAdmissionParams) (forkdb.ChatNestedCallEffectiveInput, error) {
	return store.GetChatNestedCallEffectiveInput(context.Background(), forkdb.GetChatNestedCallEffectiveInputParams{RequestID: params.RequestID, ChatID: params.ChatID})
}

func TestChatNestedCallEffectiveInputs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	accepted := map[string]string{
		"spaced":          `{ "path" : "b.txt",  "api_key":"sk-1" }`,
		"escaped nul":     `{"s":"a\u0000b"}`,
		"duplicate keys":  `{"a":1,"a":2}`,
		"exactly 256 KiB": `{"a":"` + strings.Repeat("x", forkdb.MaxChatNestedCallEffectiveInputBytes-8) + `"}`,
	}

	t.Run("EncryptedRoundtrip", func(t *testing.T) {
		t.Parallel()
		f := newPendingCallFixture(t, initCipher(t))
		for name, input := range accepted {
			params := f.nestedCall(t, input)
			_, err := f.fcrypt.RecordChatNestedCallAdmission(ctx, params)
			require.NoError(t, err, name)
			stored, err := getEffectiveInput(f.raw, params)
			require.NoError(t, err, name)
			require.Equal(t, f.ciphers[0].HexDigest(), stored.InputKeyID.String, name)
			require.NotEqual(t, input, stored.Input.String, name)
			requireEncryptedEquals(t, f.ciphers[0], stored.Input.String, input)
			require.EqualValues(t, len(input), stored.InputBytes, name)
			got, err := getEffectiveInput(f.fcrypt, params)
			require.NoError(t, err, name)
			require.Equal(t, input, got.Input.String, name)
		}
	})

	t.Run("PlaintextRoundtrip", func(t *testing.T) {
		t.Parallel()
		f := newPendingCallFixture(t)
		for name, input := range accepted {
			params := f.nestedCall(t, input)
			// A key the caller sets is dropped, so plaintext never claims
			// one.
			params.InputKeyID = sql.NullString{String: "caller-key", Valid: true}
			_, err := f.fcrypt.RecordChatNestedCallAdmission(ctx, params)
			require.NoError(t, err, name)
			stored, err := getEffectiveInput(f.raw, params)
			require.NoError(t, err, name)
			require.False(t, stored.InputKeyID.Valid, name)
			require.Equal(t, input, stored.Input.String, name)
		}
	})

	// An oversized input has no value, so nothing is encrypted and the read
	// returns only its length.
	t.Run("Oversized", func(t *testing.T) {
		t.Parallel()
		f := newPendingCallFixture(t, initCipher(t))
		params := f.nestedCall(t, `{"a":"`+strings.Repeat("x", forkdb.MaxChatNestedCallEffectiveInputBytes)+`"}`)
		require.False(t, params.Input.Valid)
		_, err := f.fcrypt.RecordChatNestedCallAdmission(ctx, params)
		require.NoError(t, err)
		got, err := getEffectiveInput(f.fcrypt, params)
		require.NoError(t, err)
		require.False(t, got.Input.Valid)
		require.False(t, got.InputKeyID.Valid)
		require.Equal(t, params.InputBytes, got.InputBytes)
	})

	// The input is checked before encryption, with or without a cipher, and
	// the error never holds it.
	t.Run("InvalidInput", func(t *testing.T) {
		t.Parallel()
		for _, ciphers := range [][]Cipher{{initCipher(t)}, nil} {
			withCipher := len(ciphers) > 0
			f := newPendingCallFixture(t, ciphers...)
			for name, mutate := range map[string]func(*forkdb.RecordChatNestedCallAdmissionParams){
				"array":        func(p *forkdb.RecordChatNestedCallAdmissionParams) { p.Input.String = `["secret"]` },
				"malformed":    func(p *forkdb.RecordChatNestedCallAdmissionParams) { p.Input.String = `{"secret":` },
				"wrong length": func(p *forkdb.RecordChatNestedCallAdmissionParams) { p.InputBytes++ },
				"missing small": func(p *forkdb.RecordChatNestedCallAdmissionParams) {
					p.Input = sql.NullString{}
				},
			} {
				params := f.nestedCall(t, `{"secret":"x"}`)
				mutate(&params)
				if params.Input.Valid && name != "wrong length" {
					params.InputBytes = int32(len(params.Input.String)) //nolint:gosec // Test inputs are small.
				}
				_, err := f.fcrypt.RecordChatNestedCallAdmission(ctx, params)
				require.ErrorIs(t, err, forkdb.ErrInvalidChatNestedCallEffectiveInput, "%s, cipher %t", name, withCipher)
				require.NotContains(t, err.Error(), "secret", name)
				_, err = getEffectiveInput(f.raw, params)
				require.ErrorIs(t, err, sql.ErrNoRows, "%s writes no row", name)
				call, err := f.raw.GetChatNestedCall(ctx, forkdb.GetChatNestedCallParams{RequestID: params.RequestID, ChatID: params.ChatID})
				require.NoError(t, err, name)
				require.Empty(t, call.RewrittenBy, "%s leaves the call alone", name)
				require.Nil(t, call.TouchedPaths, name)
			}
		}
	})

	// A call no hook rewrote writes no effective input, so nothing is
	// validated or encrypted.
	t.Run("NotRewritten", func(t *testing.T) {
		t.Parallel()
		f := newPendingCallFixture(t, initCipher(t))
		params := f.nestedCall(t, `{}`)
		params.Rewritten = false
		params.Input = sql.NullString{}
		params.InputBytes = 0
		_, err := f.fcrypt.RecordChatNestedCallAdmission(ctx, params)
		require.NoError(t, err)
		_, err = getEffectiveInput(f.raw, params)
		require.ErrorIs(t, err, sql.ErrNoRows)
		call, err := f.raw.GetChatNestedCall(ctx, forkdb.GetChatNestedCallParams{RequestID: params.RequestID, ChatID: params.ChatID})
		require.NoError(t, err)
		require.Equal(t, []string{"/w/a.txt"}, call.TouchedPaths)
	})

	t.Run("DecryptFailure", func(t *testing.T) {
		t.Parallel()
		f := newPendingCallFixture(t, initCipher(t))
		params := f.nestedCall(t, `{"a":1}`)
		_, err := f.fcrypt.RecordChatNestedCallAdmission(ctx, params)
		require.NoError(t, err)
		stored := fakeBase64RandomData(t, 64)
		_, err = f.sqlDB.ExecContext(ctx, "UPDATE chat_nested_call_effective_inputs SET input = $1 WHERE request_id = $2", stored, params.RequestID)
		require.NoError(t, err)
		_, err = getEffectiveInput(f.fcrypt, params)
		var derr *DecryptFailedError
		require.ErrorAs(t, err, &derr)
		require.NotContains(t, err.Error(), stored)
	})
}
