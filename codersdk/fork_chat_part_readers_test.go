package codersdk_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk"
)

// secretSentinel stands in for a secret value that a malformed row leaked
// into a part. No reader may return it.
const secretSentinel = "SYNTHETIC-SECRET-SENTINEL-0001"

func TestRedactProtectedChatPart(t *testing.T) {
	t.Parallel()

	stored := func(version int, payload string) codersdk.ChatMessagePart {
		return codersdk.ChatMessagePart{
			Type:        codersdk.ChatMessagePartTypeText,
			Text:        "Answer to ask_user_question call call_1:\n" + secretSentinel,
			Kind:        codersdk.ChatPartKindQuestionAnswer,
			KindVersion: version,
			Payload:     json.RawMessage(payload),
			Origin:      codersdk.ChatPartOriginUser,
			Audience:    codersdk.ChatPartAudienceShared,
		}
	}

	t.Run("Secret", func(t *testing.T) {
		t.Parallel()

		got := codersdk.RedactProtectedChatPart(stored(1, `{"tool_call_id":"call_1","secret":true,"body":"`+secretSentinel+`"}`))
		requireNoSentinel(t, got)
		want, err := codersdk.NewChatQuestionAnswerPart(codersdk.ChatQuestionAnswerPayload{ToolCallID: "call_1", Secret: true})
		require.NoError(t, err)
		require.Equal(t, want.Text, got.Text)
		payload, ok := codersdk.DecodeChatQuestionAnswer(got)
		require.True(t, ok)
		require.True(t, payload.Secret)
		require.Equal(t, codersdk.ChatPartOriginUser, got.Origin)
		require.Equal(t, codersdk.ChatPartAudienceShared, got.Audience)
	})

	// The decoder matches keys case-insensitively, so these are secret
	// answers too. "\u017fecret" starts with a long s, which folds to s.
	for _, tc := range []struct{ name, key string }{
		{name: "SecretKeyTitle", key: "Secret"},
		{name: "SecretKeyUpper", key: "SECRET"},
		{name: "SecretKeyLongS", key: "\u017fecret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			part := stored(1, `{"tool_call_id":"call_1","`+tc.key+`":true,"body":"`+secretSentinel+`"}`)
			decoded, ok := codersdk.DecodeChatQuestionAnswer(part)
			require.True(t, ok)
			require.True(t, decoded.Secret, "the decoder must treat %q as the secret field", tc.key)

			got := codersdk.RedactProtectedChatPart(part)
			requireNoSentinel(t, got)
			payload, ok := codersdk.DecodeChatQuestionAnswer(got)
			require.True(t, ok)
			require.True(t, payload.Secret)
		})
	}

	// Each of these indicates a secret answer but doesn't decode as a valid
	// one, so a reader would otherwise fall back to the stored text.
	for _, tc := range []struct {
		name    string
		version int
		payload string
	}{
		{name: "SecretDeclined", version: 1, payload: `{"tool_call_id":"call_1","secret":true,"declined":true}`},
		{name: "UnknownVersion", version: 2, payload: `{"tool_call_id":"call_1","secret":true}`},
		{name: "VersionZero", version: 0, payload: `{"tool_call_id":"call_1","secret":true}`},
		{name: "NoToolCallID", version: 1, payload: `{"secret":true}`},
		{name: "SecretNotBool", version: 1, payload: `{"tool_call_id":"call_1","secret":"yes"}`},
		{name: "Unparseable", version: 1, payload: `{"tool_call_id":"call_1","secret":tr`},
		{name: "NotObject", version: 1, payload: `"` + secretSentinel + `"`},
		{name: "NullPayload", version: 1, payload: `null`},
		{name: "MixedCaseSecretNotBool", version: 1, payload: `{"tool_call_id":"call_1","Secret":"yes"}`},
		{name: "MixedCaseSecretDeclined", version: 1, payload: `{"tool_call_id":"call_1","SECRET":true,"declined":true}`},
		{name: "DuplicateSecretKeys", version: 2, payload: `{"tool_call_id":"call_1","secret":false,"Secret":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := codersdk.RedactProtectedChatPart(stored(tc.version, tc.payload))
			requireNoSentinel(t, got)
			require.Equal(t, codersdk.ChatProtectedAnswerWithheld, got.Text)
			require.Empty(t, got.Kind)
			require.Empty(t, got.Payload)
			require.Equal(t, codersdk.ChatPartOriginUser, got.Origin)
			require.Equal(t, codersdk.ChatPartAudienceShared, got.Audience)
		})
	}

	t.Run("NotSecretUnchanged", func(t *testing.T) {
		t.Parallel()

		for _, payload := range []string{
			`{"tool_call_id":"call_1","body":"Use staging."}`,
			`{"tool_call_id":"call_1","secret":false,"body":"Use staging."}`,
			`{"tool_call_id":"call_1","secret":null,"body":"Use staging."}`,
		} {
			part := stored(1, payload)
			part.Text = "Answer to ask_user_question call call_1:\nUse staging."
			require.Equal(t, part, codersdk.RedactProtectedChatPart(part), payload)
		}
		for _, part := range []codersdk.ChatMessagePart{
			codersdk.ChatMessageText("Answer to ask_user_question call call_1:\nUse staging."),
			codersdk.ChatMessageToolResult("call_1", "ask_user_question", json.RawMessage(`{"secret":true}`), false, false),
		} {
			require.Equal(t, part, codersdk.RedactProtectedChatPart(part))
		}
	})
}

func requireNoSentinel(t *testing.T, part codersdk.ChatMessagePart) {
	t.Helper()
	data, err := json.Marshal(part)
	require.NoError(t, err)
	require.NotContains(t, string(data), secretSentinel)
}
