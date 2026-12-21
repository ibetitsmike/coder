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

// The readers of versioned parts don't depend on the fork-versioned-parts
// experiment, so these tests cover it both on and off: a row written while
// it was on keeps its audience and redaction after it is turned off.
func TestChatMessageVersionedParts(t *testing.T) {
	t.Parallel()

	const sentinel = "SYNTHETIC-SECRET-SENTINEL-0002"
	text := func(s string, audience codersdk.ChatPartAudience) codersdk.ChatMessagePart {
		part := codersdk.ChatMessageText(s)
		part.Audience = audience
		return part
	}
	row := func(t *testing.T, parts ...codersdk.ChatMessagePart) database.ChatMessage {
		t.Helper()
		content, err := chatprompt.MarshalParts(parts)
		require.NoError(t, err)
		return database.ChatMessage{
			ID:             1,
			ChatID:         uuid.New(),
			Role:           database.ChatMessageRoleUser,
			Content:        content,
			ContentVersion: chatprompt.CurrentContentVersion,
			CreatedAt:      time.Now(),
		}
	}
	texts := func(parts []codersdk.ChatMessagePart) []string {
		out := make([]string, 0, len(parts))
		for _, part := range parts {
			out = append(out, part.Text)
		}
		return out
	}

	t.Run("Audience", func(t *testing.T) {
		t.Parallel()

		got := db2sdk.ChatMessage(row(t,
			text("legacy", ""),
			text("shared", codersdk.ChatPartAudienceShared),
			text("user only", codersdk.ChatPartAudienceUser),
			text("model only", codersdk.ChatPartAudienceModel),
			text("unknown audience", "operators"),
		))
		require.Equal(t, []string{"legacy", "shared", "user only"}, texts(got.Content))
	})

	t.Run("QueuedAudience", func(t *testing.T) {
		t.Parallel()

		content, err := json.Marshal([]codersdk.ChatMessagePart{
			text("queued", ""),
			text("model only", codersdk.ChatPartAudienceModel),
		})
		require.NoError(t, err)
		got := db2sdk.ChatQueuedMessage(database.ChatQueuedMessage{ID: 1, ChatID: uuid.New(), Content: content, CreatedAt: time.Now()})
		require.Equal(t, []string{"queued"}, texts(got.Content))
	})

	t.Run("ProtectedAnswer", func(t *testing.T) {
		t.Parallel()

		malformed := func(payload string) codersdk.ChatMessagePart {
			return codersdk.ChatMessagePart{
				Type:        codersdk.ChatMessagePartTypeText,
				Text:        "Answer to ask_user_question call call_1:\n" + sentinel,
				Kind:        codersdk.ChatPartKindQuestionAnswer,
				KindVersion: 1,
				Payload:     json.RawMessage(payload),
			}
		}
		got := db2sdk.ChatMessage(row(t,
			malformed(`{"tool_call_id":"call_1","secret":true,"body":"`+sentinel+`"}`),
			malformed(`{"tool_call_id":"call_1","secret":true,"declined":true}`),
		))
		data, err := json.Marshal(got)
		require.NoError(t, err)
		require.NotContains(t, string(data), sentinel)
		report, err := codersdk.NewChatQuestionAnswerPart(codersdk.ChatQuestionAnswerPayload{ToolCallID: "call_1", Secret: true})
		require.NoError(t, err)
		require.Equal(t, []string{report.Text, codersdk.ChatProtectedAnswerWithheld}, texts(got.Content))
	})
}
