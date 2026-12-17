package chatd

// This file is fork code for issue #604. It tests which servers the latest
// user message leaves out of its turn.

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
)

func forkSkipRow(t *testing.T, visibility database.ChatMessageVisibility, skip ...uuid.UUID) database.ChatMessage {
	t.Helper()
	parts := []codersdk.ChatMessagePart{codersdk.ChatMessageText("hi")}
	for _, id := range skip {
		parts = append(parts, codersdk.ChatMessagePart{
			Type:              codersdk.ChatMessagePartTypeHookContext,
			MCPServerConfigID: uuid.NullUUID{UUID: id, Valid: true},
			Text:              "skipped",
		})
	}
	content, err := chatprompt.MarshalParts(parts)
	require.NoError(t, err)
	return database.ChatMessage{
		Role:           database.ChatMessageRoleUser,
		Visibility:     visibility,
		Content:        content,
		ContentVersion: chatprompt.CurrentContentVersion,
	}
}

func TestForkSkipMCPServerConfigs(t *testing.T) {
	t.Parallel()

	optional, required, other := uuid.New(), uuid.New(), uuid.New()
	configs := []database.MCPServerConfig{
		{ID: optional, Availability: "default_on"},
		{ID: required, Availability: forkMCPAvailabilityForceOn},
		{ID: other, Availability: "default_off"},
	}
	ids := func(configs []database.MCPServerConfig) []uuid.UUID {
		var out []uuid.UUID
		for _, cfg := range configs {
			out = append(out, cfg.ID)
		}
		return out
	}
	enabled := &Server{experiments: codersdk.Experiments{codersdk.ExperimentForkMCPAvailability}}
	skipping := forkSkipRow(t, database.ChatMessageVisibilityBoth, optional, required)

	t.Run("LatestPromptSkips", func(t *testing.T) {
		t.Parallel()
		got := enabled.forkSkipMCPServerConfigs(configs, []database.ChatMessage{skipping})
		require.Equal(t, []uuid.UUID{required, other}, ids(got), "a forced server is never left out")
	})

	t.Run("NewerPromptClears", func(t *testing.T) {
		t.Parallel()
		rows := []database.ChatMessage{skipping, forkSkipRow(t, database.ChatMessageVisibilityBoth)}
		require.Equal(t, ids(configs), ids(enabled.forkSkipMCPServerConfigs(configs, rows)))
	})

	t.Run("IgnoresModelOnlyAndDeletedRows", func(t *testing.T) {
		t.Parallel()
		deleted := forkSkipRow(t, database.ChatMessageVisibilityBoth)
		deleted.Deleted = true
		rows := []database.ChatMessage{skipping, forkSkipRow(t, database.ChatMessageVisibilityModel), deleted}
		require.Equal(t, []uuid.UUID{required, other}, ids(enabled.forkSkipMCPServerConfigs(configs, rows)))
	})

	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()
		disabled := &Server{}
		require.Equal(t, ids(configs), ids(disabled.forkSkipMCPServerConfigs(configs, []database.ChatMessage{skipping})))
	})
}
