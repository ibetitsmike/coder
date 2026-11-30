package coderd_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

func TestForkChatModelAliases(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	client := newChatClient(t)
	org := coderdtest.CreateFirstUser(t, client.Client).OrganizationID
	openAI := createAIProviderForTest(t, client, "openai", "test-api-key")
	anthropic := createAIProviderForTest(t, client, "anthropic", "test-api-key")

	create := func(providerID uuid.UUID, model string, aliases ...string) (codersdk.ChatModel, error) {
		contextLimit := int64(4096)
		return client.CreateChatModel(ctx, org, codersdk.CreateChatModelRequest{
			AIProviderID: &providerID,
			Model:        model,
			ContextLimit: &contextLimit,
			ModelConfig:  &codersdk.ChatModelCallConfig{Aliases: aliases},
		})
	}
	requireInvalid := func(t *testing.T, err error, detail string) {
		t.Helper()
		sdkErr := requireSDKError(t, err, http.StatusBadRequest)
		require.Equal(t, "Invalid model aliases.", sdkErr.Message)
		require.Contains(t, sdkErr.Detail, detail)
	}
	requireReservedName := func(t *testing.T, err error, detail string) {
		t.Helper()
		sdkErr := requireSDKError(t, err, http.StatusBadRequest)
		require.Equal(t, "Invalid model config.", sdkErr.Message)
		require.Contains(t, sdkErr.Detail, detail)
	}

	mini, err := create(openAI.ID, "gpt-5-mini", "fast", "cheap")
	require.NoError(t, err)
	require.NotNil(t, mini.ModelConfig)
	require.Equal(t, []string{"fast", "cheap"}, mini.ModelConfig.Aliases)

	_, err = create(openAI.ID, "gpt-5-nano", "fast")
	requireInvalid(t, err, `alias "fast" already belongs to model "gpt-5-mini" of the same AI provider`)

	haiku, err := create(anthropic.ID, "claude-haiku-5", "fast")
	require.NoError(t, err, "another provider can reuse the alias")

	_, err = create(openAI.ID, "gpt-5", "inherit")
	requireInvalid(t, err, `alias "inherit" is reserved`)
	_, err = create(openAI.ID, "gpt-5", "auto")
	requireInvalid(t, err, `alias "auto" is reserved`)
	_, err = create(openAI.ID, "gpt-5", "Fast")
	requireInvalid(t, err, `alias "Fast" must be 1 to 32 lowercase letters, digits or hyphens`)
	_, err = create(openAI.ID, "gpt-5", "slow", "slow")
	requireInvalid(t, err, `alias "slow" is listed twice`)

	_, err = create(openAI.ID, "auto")
	requireReservedName(t, err, `model "auto" is reserved: spawn_agent's model "auto" names the special value instead`)
	_, err = create(openAI.ID, "Inherit")
	requireReservedName(t, err, `model "Inherit" is reserved: spawn_agent's model "Inherit" names the special value instead`)
	contextLimit := int64(4096)
	_, err = client.CreateChatModel(ctx, org, codersdk.CreateChatModelRequest{
		AIProviderID: &openAI.ID,
		Model:        "gpt-5",
		DisplayName:  "auto",
		ContextLimit: &contextLimit,
	})
	requireReservedName(t, err, `display name "auto" is reserved: spawn_agent's model "auto" names the special value instead`)

	_, err = client.UpdateChatModel(ctx, org, mini.ID, codersdk.UpdateChatModelRequest{
		Model: "inherit",
	})
	requireReservedName(t, err, `model "inherit" is reserved: spawn_agent's model "inherit" names the special value instead`)
	_, err = client.UpdateChatModel(ctx, org, mini.ID, codersdk.UpdateChatModelRequest{
		DisplayName: "inherit",
	})
	requireReservedName(t, err, `display name "inherit" is reserved: spawn_agent's model "inherit" names the special value instead`)

	_, err = client.UpdateChatModel(ctx, org, mini.ID, codersdk.UpdateChatModelRequest{
		ModelConfig: &codersdk.ChatModelCallConfig{Aliases: []string{"fast"}},
	})
	require.NoError(t, err, "a config keeps its own alias")

	_, err = client.UpdateChatModel(ctx, org, haiku.ID, codersdk.UpdateChatModelRequest{
		AIProviderID: &openAI.ID,
		Model:        "gpt-5",
	})
	requireInvalid(t, err, `alias "fast" already belongs to model "gpt-5-mini"`)

	// A config that already carries a reserved name, inserted directly into
	// the database before the reservation existed, stays updatable as long
	// as a request does not change one of the reserved names itself.
	rawDB, pubsub := dbtestutil.NewDB(t)
	legacyClient := newChatClient(t, func(opts *coderdtest.Options) {
		opts.Database = rawDB
		opts.Pubsub = pubsub
	})
	legacyOrg := coderdtest.CreateFirstUser(t, legacyClient.Client).OrganizationID
	legacyProvider := createAIProviderForTest(t, legacyClient, "openai", "test-api-key")
	legacy := dbgen.ChatModelConfig(t, rawDB, database.ChatModelConfig{
		AIProviderID:   uuid.NullUUID{UUID: legacyProvider.ID, Valid: true},
		Model:          "Auto",
		DisplayName:    "inherit",
		OrganizationID: legacyOrg,
	})
	updated, err := legacyClient.UpdateChatModel(ctx, legacyOrg, legacy.ID, codersdk.UpdateChatModelRequest{
		Enabled: &[]bool{false}[0],
	})
	require.NoError(t, err, "a legacy config with a reserved name stays updatable")
	require.False(t, updated.Enabled)
	_, err = legacyClient.UpdateChatModel(ctx, legacyOrg, legacy.ID, codersdk.UpdateChatModelRequest{
		Model: "Auto",
	})
	require.NoError(t, err, "restoring the stored name is not a change")
	_, err = legacyClient.UpdateChatModel(ctx, legacyOrg, legacy.ID, codersdk.UpdateChatModelRequest{
		DisplayName: "Inherit",
	})
	require.NoError(t, err, "restoring the stored display name in another case is not a change")
	_, err = legacyClient.UpdateChatModel(ctx, legacyOrg, legacy.ID, codersdk.UpdateChatModelRequest{
		Model: "inherit",
	})
	requireReservedName(t, err, `model "inherit" is reserved: spawn_agent's model "inherit" names the special value instead`)

	// The same grandfathering covers the formerly valid auto alias: the
	// stored alias list survives an unrelated update, and only a request
	// that changes the alias list itself is rejected.
	legacyAliased := dbgen.ChatModelConfig(t, rawDB, database.ChatModelConfig{
		AIProviderID:   uuid.NullUUID{UUID: legacyProvider.ID, Valid: true},
		OrganizationID: legacyOrg,
		Options:        json.RawMessage(`{"max_output_tokens":1,"aliases":["auto","slow","fast"]}`),
	})
	_, err = legacyClient.UpdateChatModel(ctx, legacyOrg, legacyAliased.ID, codersdk.UpdateChatModelRequest{
		Enabled: &[]bool{false}[0],
	})
	require.NoError(t, err, "a legacy config with a stored auto alias stays updatable")
	_, err = legacyClient.UpdateChatModel(ctx, legacyOrg, legacyAliased.ID, codersdk.UpdateChatModelRequest{
		ModelConfig: &codersdk.ChatModelCallConfig{Aliases: []string{"auto", "slow"}},
	})
	require.NoError(t, err, "a new alias list that keeps the stored auto alias succeeds")
	_, err = legacyClient.UpdateChatModel(ctx, legacyOrg, legacyAliased.ID, codersdk.UpdateChatModelRequest{
		ModelConfig: &codersdk.ChatModelCallConfig{Aliases: []string{"slow", "fast"}},
	})
	require.NoError(t, err, "a new alias list that keeps only stored aliases succeeds")
	_, err = legacyClient.UpdateChatModel(ctx, legacyOrg, legacyAliased.ID, codersdk.UpdateChatModelRequest{
		ModelConfig: &codersdk.ChatModelCallConfig{Aliases: []string{"slow", "inherit"}},
	})
	requireInvalid(t, err, `alias "inherit" is reserved: a custom agent definition with model "inherit" runs on the parent chat's model`)
	_, err = legacyClient.UpdateChatModel(ctx, legacyOrg, legacyAliased.ID, codersdk.UpdateChatModelRequest{
		ModelConfig: &codersdk.ChatModelCallConfig{Aliases: []string{"slow"}},
	})
	require.NoError(t, err, "dropping the reserved alias clears it")
}
