package chatd

// This file is fork code: it tests spawn_agent's model argument behind the
// fork-agent-definitions experiment.

import (
	"database/sql"
	"encoding/json"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprovider"
	"github.com/coder/coder/v2/codersdk"
)

type spawnModelFixture struct {
	sqlDB  *sql.DB
	server *Server
	db     database.Store
	root   database.Chat
}

// newSpawnModelFixture creates a root chat whose organization has the
// seeded provider plus the named model configs. names maps each config to
// an alias list; an entry may reuse the seeded model by returning nil for
// it, so the fixture always returns the seeded model as seededModel.
func newSpawnModelFixture(
	t *testing.T,
	experiments codersdk.Experiments,
	models []struct {
		model   string
		aliases []string
	},
) (spawnModelFixture, database.ChatModelConfig) {
	t.Helper()

	db, ps, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	server := newInternalTestServer(t, db, ps, chatprovider.ProviderAPIKeys{},
		withInternalTestServerExperiments(experiments))

	ctx := chatdTestContext(t)
	user, org, seeded := seedInternalChatDeps(t, db)
	configs := []database.ChatModelConfig{seeded}
	for _, m := range models {
		raw, err := json.Marshal(codersdk.ChatModelCallConfig{Aliases: m.aliases})
		require.NoError(t, err)
		options := json.RawMessage(`{}`)
		if len(m.aliases) > 0 {
			options = raw
		}
		configs = append(configs, insertInternalChatModelConfigWithOptions(
			t, db, org.ID, "openai", m.model, true, options,
		))
	}

	parentChat := createInternalParentChat(
		ctx, t, server, db, org.ID, user.ID, seeded.ID, "parent-spawn-model",
	)
	return spawnModelFixture{sqlDB: sqlDB, server: server, db: db, root: parentChat}, seeded
}

// spawnTool returns root's spawn_agent tool as a turn of root gets it.
func (f spawnModelFixture) spawnTool(t *testing.T) fantasy.AgentTool {
	t.Helper()
	ctx := chatdTestContext(t)
	tools, err := f.server.subagentTools(ctx, func() database.Chat { return f.root }, f.root.LastModelConfigID)
	require.NoError(t, err)
	tools, err = f.server.appendForkTools(ctx, tools, f.root, f.root.LastModelConfigID)
	require.NoError(t, err)
	tool := findToolByName(tools, spawnAgentToolName)
	require.NotNil(t, tool)
	return tool
}

// spawn runs one spawn_agent call with the given model argument and returns
// the tool response.
func (f spawnModelFixture) spawn(t *testing.T, args map[string]any) fantasy.ToolResponse {
	t.Helper()
	args["type"] = subagentTypeGeneral
	args["prompt"] = "do the work"
	input, err := json.Marshal(args)
	require.NoError(t, err)
	resp, err := f.spawnTool(t).Run(chatdTestContext(t), fantasy.ToolCall{
		ID:    uuid.NewString(),
		Name:  spawnAgentToolName,
		Input: string(input),
	})
	require.NoError(t, err)
	return resp
}

// child returns the spawned child chat, asserting the call succeeded.
func (f spawnModelFixture) child(t *testing.T, resp fantasy.ToolResponse) database.Chat {
	t.Helper()
	childID := requireSpawnAgentChildChatID(t, resp)
	child, err := f.db.GetChatByID(chatdTestContext(t), childID)
	require.NoError(t, err)
	return child
}

func aliasesOf(names ...string) []string {
	return names
}

func TestForkSpawnModelSlug(t *testing.T) {
	t.Parallel()

	// The seeded config's model is a UUID-named default, so give the
	// organization a config whose model is a slug.
	f, _ := newSpawnModelFixture(t,
		codersdk.Experiments{codersdk.ExperimentForkAgentDefinitions},
		[]struct {
			model   string
			aliases []string
		}{
			{model: "claude-opus-5-5", aliases: aliasesOf("opus")},
		},
	)

	t.Run("SlugResolvesModel", func(t *testing.T) {
		t.Parallel()
		child := f.child(t, f.spawn(t, map[string]any{"model": "claude-opus-5-5"}))
		require.NotEqual(t, f.root.LastModelConfigID, child.LastModelConfigID)
		require.False(t, child.LastReasoningEffort.Valid)
	})

	t.Run("SlugIgnoresCase", func(t *testing.T) {
		t.Parallel()
		child := f.child(t, f.spawn(t, map[string]any{"model": "Claude-Opus-5-5"}))
		require.Equal(t, "claude-opus-5-5", f.configModel(t, child.LastModelConfigID))
	})

	t.Run("AliasResolvesModel", func(t *testing.T) {
		t.Parallel()
		child := f.child(t, f.spawn(t, map[string]any{"model": "opus"}))
		require.Equal(t, "claude-opus-5-5", f.configModel(t, child.LastModelConfigID))
	})
}

func TestForkSpawnModelEffortSuffix(t *testing.T) {
	t.Parallel()

	f, _ := newSpawnModelFixture(t,
		codersdk.Experiments{codersdk.ExperimentForkAgentDefinitions},
		[]struct {
			model   string
			aliases []string
		}{
			{model: "claude-opus-5-5-xhigh", aliases: aliasesOf("opus")},
		},
	)

	t.Run("SuffixSetsEffort", func(t *testing.T) {
		t.Parallel()
		child := f.child(t, f.spawn(t, map[string]any{"model": "claude-opus-5-5-xhigh:low"}))
		require.Equal(t, "claude-opus-5-5-xhigh", f.configModel(t, child.LastModelConfigID))
		require.Equal(t, lowEffort(), child.LastReasoningEffort)
	})

	t.Run("SlugRankSetsEffort", func(t *testing.T) {
		t.Parallel()
		child := f.child(t, f.spawn(t, map[string]any{"model": "claude-opus-5-5-xhigh"}))
		require.Equal(t, xhighEffort(), child.LastReasoningEffort)
	})

	t.Run("AliasCarriesSlugRank", func(t *testing.T) {
		t.Parallel()
		child := f.child(t, f.spawn(t, map[string]any{"model": "opus"}))
		require.Equal(t, xhighEffort(), child.LastReasoningEffort)
	})

	t.Run("ExplicitReasoningEffortWinsOverSuffix", func(t *testing.T) {
		t.Parallel()
		child := f.child(t, f.spawn(t, map[string]any{
			"model":            "claude-opus-5-5-xhigh:high",
			"reasoning_effort": "low",
		}))
		require.Equal(t, lowEffort(), child.LastReasoningEffort)
	})

	t.Run("InvalidSuffixFails", func(t *testing.T) {
		t.Parallel()
		resp := f.spawn(t, map[string]any{"model": "claude-opus-5-5-xhigh:turbo"})
		require.True(t, resp.IsError, resp.Content)
		require.Contains(t, resp.Content, "invalid reasoning effort")
	})

	t.Run("SlugRankOfUnknownSuffixFails", func(t *testing.T) {
		t.Parallel()
		resp := f.spawn(t, map[string]any{"model": "claude-opus-5-5-fast"})
		require.True(t, resp.IsError, resp.Content)
		require.Contains(t, resp.Content, "unknown model")
	})
}

func TestForkSpawnModelAutoAndInherit(t *testing.T) {
	t.Parallel()

	f, _ := newSpawnModelFixture(t,
		codersdk.Experiments{codersdk.ExperimentForkAgentDefinitions},
		[]struct {
			model   string
			aliases []string
		}{},
	)

	t.Run("AutoKeepsModelChain", func(t *testing.T) {
		t.Parallel()
		child := f.child(t, f.spawn(t, map[string]any{"model": "auto"}))
		require.Equal(t, f.root.LastModelConfigID, child.LastModelConfigID)
		require.False(t, child.LastReasoningEffort.Valid)
	})

	t.Run("InheritUsesParentModelAndEffort", func(t *testing.T) {
		t.Parallel()
		// Give the parent an effort so inherit carries it too.
		_, err := f.sqlDB.ExecContext(chatdTestContext(t),
			"UPDATE chats SET last_reasoning_effort = 'medium' WHERE id = $1", f.root.ID)
		require.NoError(t, err)
		f.root, err = f.db.GetChatByID(chatdTestContext(t), f.root.ID)
		require.NoError(t, err)
		child := f.child(t, f.spawn(t, map[string]any{"model": "inherit"}))
		require.Equal(t, f.root.LastModelConfigID, child.LastModelConfigID)
		require.Equal(t, mediumEffort(), child.LastReasoningEffort)
	})

	t.Run("ExplicitArgsBeatInherit", func(t *testing.T) {
		t.Parallel()
		child := f.child(t, f.spawn(t, map[string]any{
			"model":            "inherit",
			"reasoning_effort": "low",
		}))
		require.Equal(t, f.root.LastModelConfigID, child.LastModelConfigID)
		require.Equal(t, lowEffort(), child.LastReasoningEffort)
	})
}

func TestForkSpawnModelRejections(t *testing.T) {
	t.Parallel()

	f, seeded := newSpawnModelFixture(t,
		codersdk.Experiments{codersdk.ExperimentForkAgentDefinitions},
		[]struct {
			model   string
			aliases []string
		}{
			{model: "claude-opus-5-5", aliases: aliasesOf("opus")},
		},
	)

	t.Run("UnknownModelListsChoices", func(t *testing.T) {
		t.Parallel()
		resp := f.spawn(t, map[string]any{"model": "no-such-model"})
		require.True(t, resp.IsError, resp.Content)
		require.Contains(t, resp.Content, "unknown model \"no-such-model\"")
		require.Contains(t, resp.Content, listSubagentModelsToolName)
	})

	t.Run("BothParametersConflict", func(t *testing.T) {
		t.Parallel()
		resp := f.spawn(t, map[string]any{"model": "opus", "model_config_id": seeded.ID.String()})
		require.True(t, resp.IsError, resp.Content)
		require.Contains(t, resp.Content, "model and model_config_id conflict")
	})

	t.Run("DisabledModelConfigFails", func(t *testing.T) {
		t.Parallel()
		// A disabled config does not appear in listSpawnableModelConfigs,
		// so its model is unknown.
		insertInternalChatModelConfig(t, f.db, f.root.OrganizationID, "disabled-model", false)
		resp := f.spawn(t, map[string]any{"model": "disabled-model"})
		require.True(t, resp.IsError, resp.Content)
		require.Contains(t, resp.Content, "unknown model")
	})

	t.Run("NoChildChatIsCreatedOnRejection", func(t *testing.T) {
		t.Parallel()
		resp := f.spawn(t, map[string]any{"model": "no-such-model"})
		require.True(t, resp.IsError, resp.Content)
		children, err := f.db.GetChildChatsByParentIDs(chatdTestContext(t), database.GetChildChatsByParentIDsParams{
			ParentIds: []uuid.UUID{f.root.ID},
		})
		require.NoError(t, err)
		require.Empty(t, children)
	})
}

func TestForkSpawnModelExperimentOff(t *testing.T) {
	t.Parallel()

	f, _ := newSpawnModelFixture(t,
		upstreamExperimentsKnown(),
		[]struct {
			model   string
			aliases []string
		}{
			{model: "claude-opus-5-5", aliases: aliasesOf("opus")},
		},
	)

	// Without the experiment the upstream schema has no model field and a
	// model value in the input is ignored, leaving the child on the
	// configured default chain.
	info := f.spawnTool(t).Info()
	require.NotContains(t, info.Parameters, "model")

	resp := f.spawn(t, map[string]any{"model": "opus"})
	child := f.child(t, resp)
	require.Equal(t, f.root.LastModelConfigID, child.LastModelConfigID)
}

func lowEffort() database.NullChatReasoningEffort {
	return database.NullChatReasoningEffort{ChatReasoningEffort: database.ChatReasoningEffortLow, Valid: true}
}

func xhighEffort() database.NullChatReasoningEffort {
	return database.NullChatReasoningEffort{ChatReasoningEffort: database.ChatReasoningEffortXhigh, Valid: true}
}

func mediumEffort() database.NullChatReasoningEffort {
	return database.NullChatReasoningEffort{ChatReasoningEffort: database.ChatReasoningEffortMedium, Valid: true}
}

func (f spawnModelFixture) configModel(t *testing.T, modelConfigID uuid.UUID) string {
	t.Helper()
	config, err := f.db.GetChatModelConfigByID(chatdTestContext(t), modelConfigID)
	require.NoError(t, err)
	return config.Model
}
