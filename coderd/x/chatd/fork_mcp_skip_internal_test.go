package chatd

// This file is fork code for issue #604. It tests which servers the latest
// user message leaves out of its turn.

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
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

// forkSkipCarryRow is a row as forkCarryMCPSkip writes it: model-only skip
// parts and nothing else.
func forkSkipCarryRow(t *testing.T, skip ...uuid.UUID) database.ChatMessage {
	t.Helper()
	var parts []codersdk.ChatMessagePart
	for _, id := range skip {
		parts = append(parts, codersdk.ChatMessagePart{
			Type:              codersdk.ChatMessagePartTypeHookContext,
			MCPServerConfigID: uuid.NullUUID{UUID: id, Valid: true},
			Text:              "carried",
		})
	}
	content, err := chatprompt.MarshalParts(parts)
	require.NoError(t, err)
	return database.ChatMessage{
		Role:           database.ChatMessageRoleUser,
		Visibility:     database.ChatMessageVisibilityModel,
		Content:        content,
		ContentVersion: chatprompt.CurrentContentVersion,
	}
}

func TestForkSkippedMCPServerIDsAfterCompaction(t *testing.T) {
	t.Parallel()

	docs, other := uuid.New(), uuid.New()
	summary := forkSkipRow(t, database.ChatMessageVisibilityModel)
	summary.Compressed = true
	hookContext := forkSkipRow(t, database.ChatMessageVisibilityModel)

	t.Run("CarryRowStandsInForThePrompt", func(t *testing.T) {
		t.Parallel()
		rows := []database.ChatMessage{summary, forkSkipCarryRow(t, docs), hookContext}
		require.Equal(t, map[uuid.UUID]struct{}{docs: {}}, forkSkippedMCPServerIDs(rows))
	})

	t.Run("LatestCarryRowWins", func(t *testing.T) {
		t.Parallel()
		rows := []database.ChatMessage{summary, forkSkipCarryRow(t, other), forkSkipCarryRow(t, docs)}
		require.Equal(t, map[uuid.UUID]struct{}{docs: {}}, forkSkippedMCPServerIDs(rows))
	})

	t.Run("NewUserMessageClears", func(t *testing.T) {
		t.Parallel()
		rows := []database.ChatMessage{summary, forkSkipCarryRow(t, docs), forkSkipRow(t, database.ChatMessageVisibilityBoth)}
		require.Empty(t, forkSkippedMCPServerIDs(rows))
	})

	t.Run("RequeuedPromptIsNotACarry", func(t *testing.T) {
		t.Parallel()
		// Compaction re-adds pending user messages as model-only rows.
		// Their own skip parts sit next to text, so only a carry row
		// counts.
		rows := []database.ChatMessage{summary, forkSkipRow(t, database.ChatMessageVisibilityModel, docs)}
		require.Empty(t, forkSkippedMCPServerIDs(rows))
	})

	t.Run("CompressedOrDeletedCarryIgnored", func(t *testing.T) {
		t.Parallel()
		compressed := forkSkipCarryRow(t, docs)
		compressed.Compressed = true
		deleted := forkSkipCarryRow(t, other)
		deleted.Deleted = true
		require.Empty(t, forkSkippedMCPServerIDs([]database.ChatMessage{summary, compressed, deleted}))
	})
}

func TestForkCarryMCPSkip(t *testing.T) {
	t.Parallel()

	db, ps := dbtestutil.NewDB(t)
	server := newInternalTestServer(t, db, ps, withInternalTestServerExperiments(codersdk.Experiments{codersdk.ExperimentForkMCPAvailability}))
	user, org, model := seedInternalChatDeps(t, db)
	docs := insertInternalMCPServerConfig(t, db, org.ID, user.ID, "docs-"+uuid.NewString(), true)
	required := dbgen.MCPServerConfig(t, db, database.MCPServerConfig{
		OrganizationID: org.ID,
		DisplayName:    "required",
		Slug:           "required-" + uuid.NewString(),
		Url:            "https://required.example.com",
		Availability:   forkMCPAvailabilityForceOn,
		CreatedBy:      uuid.NullUUID{UUID: user.ID, Valid: true},
		UpdatedBy:      uuid.NullUUID{UUID: user.ID, Valid: true},
	})
	compaction := []chatstate.Message{{Compressed: true}, {Compressed: true}, {Compressed: true}}
	pending := chatstate.Message{Role: database.ChatMessageRoleUser, Visibility: database.ChatMessageVisibilityModel}
	prepared := func(rows ...database.ChatMessage) turnEnvironment {
		return turnEnvironment{
			Chat:          database.Chat{OrganizationID: org.ID},
			PromptRows:    rows,
			ModelConfigID: model.ID,
			Compaction:    &generationCompaction{PendingUserRows: make([]database.ChatMessage, 1)},
		}
	}
	messages := append(append([]chatstate.Message{}, compaction...), pending)

	t.Run("CarriesOptionalServersBeforePendingRows", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		got, err := server.forkCarryMCPSkip(ctx, prepared(forkSkipRow(t, database.ChatMessageVisibilityBoth, docs.ID, required.ID)), messages)
		require.NoError(t, err)
		require.Len(t, got, 5)
		require.Equal(t, pending, got[4], "pending rows stay last")
		carry := got[3]
		require.Equal(t, database.ChatMessageRoleUser, carry.Role)
		require.Equal(t, database.ChatMessageVisibilityModel, carry.Visibility)
		require.False(t, carry.Compressed)
		require.Equal(t, uuid.NullUUID{UUID: model.ID, Valid: true}, carry.ModelConfigID)
		parts, err := chatprompt.ParseContent(database.ChatMessage{Content: carry.Content, ContentVersion: carry.ContentVersion})
		require.NoError(t, err)
		require.Len(t, parts, 1, "a forced server is never carried")
		require.Equal(t, uuid.NullUUID{UUID: docs.ID, Valid: true}, parts[0].MCPServerConfigID)
		require.Contains(t, parts[0].Text, docs.DisplayName)
	})

	t.Run("NoSkipNoRow", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		got, err := server.forkCarryMCPSkip(ctx, prepared(forkSkipRow(t, database.ChatMessageVisibilityBoth)), messages)
		require.NoError(t, err)
		require.Equal(t, messages, got)
		got, err = server.forkCarryMCPSkip(ctx, prepared(forkSkipRow(t, database.ChatMessageVisibilityBoth, required.ID)), messages)
		require.NoError(t, err)
		require.Equal(t, messages, got, "only forced servers left nothing to carry")
	})

	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		got, err := (&Server{db: db}).forkCarryMCPSkip(ctx, prepared(forkSkipRow(t, database.ChatMessageVisibilityBoth, docs.ID)), messages)
		require.NoError(t, err)
		require.Equal(t, messages, got)
	})
}

func TestForkSkipExploreToolSnapshot(t *testing.T) {
	t.Parallel()

	db, ps := dbtestutil.NewDB(t)
	user, org, model := seedInternalChatDeps(t, db)
	docs := insertInternalMCPServerConfig(t, db, org.ID, user.ID, "docs-"+uuid.NewString(), true)
	healthy := insertInternalMCPServerConfig(t, db, org.ID, user.ID, "healthy-"+uuid.NewString(), true)
	parent := dbgen.Chat(t, db, database.Chat{
		OrganizationID:    org.ID,
		OwnerID:           user.ID,
		LastModelConfigID: model.ID,
		MCPServerIDs:      []uuid.UUID{docs.ID, healthy.ID},
	})
	insert := func(row database.ChatMessage) {
		row.ChatID = parent.ID
		row.ModelConfigID = uuid.NullUUID{UUID: model.ID, Valid: true}
		dbgen.ChatMessage(t, db, row)
	}
	enabled := newInternalTestServer(t, db, ps, withInternalTestServerExperiments(codersdk.Experiments{codersdk.ExperimentForkMCPAvailability}))
	disabled := newInternalTestServer(t, db, ps, withInternalTestServerExperiments(codersdk.Experiments{}))
	ctx := chatdTestContext(t)

	insert(forkSkipRow(t, database.ChatMessageVisibilityBoth, docs.ID))
	got, err := enabled.resolveExploreToolSnapshot(ctx, parent)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{healthy.ID}, got, "the child inherits the parent turn's skip")
	got, err = disabled.resolveExploreToolSnapshot(ctx, parent)
	require.NoError(t, err)
	require.ElementsMatch(t, []uuid.UUID{docs.ID, healthy.ID}, got)

	insert(forkSkipRow(t, database.ChatMessageVisibilityBoth))
	got, err = enabled.resolveExploreToolSnapshot(ctx, parent)
	require.NoError(t, err)
	require.ElementsMatch(t, []uuid.UUID{docs.ID, healthy.ID}, got, "the next turn gets the server back")
}
