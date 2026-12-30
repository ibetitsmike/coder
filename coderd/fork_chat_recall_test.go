package coderd_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

func TestForkChatRecallChats(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	db, ps := dbtestutil.NewDB(t)
	client := coderdtest.New(t, &coderdtest.Options{
		Database: db,
		Pubsub:   ps,
		DeploymentValues: coderdtest.DeploymentValues(t, func(dv *codersdk.DeploymentValues) {
			dv.Experiments = []string{string(codersdk.ExperimentForkChatRecall)}
		}),
	})
	owner := coderdtest.CreateFirstUser(t, client)
	orgID := owner.OrganizationID
	member, memberUser := coderdtest.CreateAnotherUser(t, client, orgID)
	model := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{OrganizationID: orgID})
	provider := dbgen.AIProvider(t, db, database.AIProvider{Type: database.AIProviderTypeOpenaiCompat})
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	// The organization setting stays off until the end, so the indexer of the
	// test server leaves these rows alone.
	newChat := func(seed database.Chat, excerpts ...string) database.Chat {
		t.Helper()
		seed.OrganizationID, seed.LastModelConfigID = orgID, model.ID
		chat := dbgen.Chat(t, db, seed)
		require.NoError(t, fdb.SetChatRecallRemoved(ctx, forkdb.SetChatRecallRemovedParams{ChatID: chat.ID, Now: dbtime.Now()}))
		for i, excerpt := range excerpts {
			require.NoError(t, fdb.InsertChatRecallChunk(ctx, forkdb.InsertChatRecallChunkParams{
				ChatID:         chat.ID,
				MessageIds:     []int64{int64(i + 1)},
				Content:        excerpt,
				Embedding:      []byte{0},
				AIProviderID:   provider.ID,
				EmbeddingModel: "embed-1",
			}))
		}
		return chat
	}
	older := newChat(database.Chat{OwnerID: memberUser.ID}, "first", "second")
	newer := newChat(database.Chat{OwnerID: memberUser.ID}, "third")
	_ = newChat(database.Chat{OwnerID: memberUser.ID})
	foreign := newChat(database.Chat{OwnerID: owner.UserID}, "secret")
	child := dbgen.Chat(t, db, database.Chat{
		OrganizationID:    orgID,
		OwnerID:           memberUser.ID,
		LastModelConfigID: model.ID,
		ParentChatID:      uuid.NullUUID{UUID: older.ID, Valid: true},
		RootChatID:        uuid.NullUUID{UUID: older.ID, Valid: true},
	})

	type row struct {
		id       uuid.UUID
		removed  bool
		excerpts int64
	}
	list := func(page codersdk.Pagination) (codersdk.ForkChatRecallChats, []row) {
		t.Helper()
		got, err := member.ForkChatRecallChats(ctx, orgID, page)
		require.NoError(t, err)
		rows := make([]row, len(got.Chats))
		for i, chat := range got.Chats {
			rows[i] = row{id: chat.ChatID, removed: chat.Removed, excerpts: chat.ExcerptCount}
		}
		return got, rows
	}
	excerpts := func(page codersdk.Pagination) []string {
		t.Helper()
		got, err := member.ForkChatRecallExcerpts(ctx, older.ID, page)
		require.NoError(t, err)
		contents := make([]string, len(got))
		for i, excerpt := range got {
			contents[i] = excerpt.Content
		}
		return contents
	}

	got, rows := list(codersdk.Pagination{})
	require.False(t, got.Enabled)
	require.Equal(t, []row{{id: newer.ID, excerpts: 1}, {id: older.ID, excerpts: 2}}, rows, "own chats with excerpts only")
	got, rows = list(codersdk.Pagination{Limit: 1, Offset: 1})
	require.EqualValues(t, 2, got.Count)
	require.Equal(t, []row{{id: older.ID, excerpts: 2}}, rows)
	require.Equal(t, []string{"first", "second"}, excerpts(codersdk.Pagination{}))
	require.Equal(t, []string{"second"}, excerpts(codersdk.Pagination{Limit: 1, Offset: 1}))

	_, err = member.ForkChatRecallExcerpts(ctx, foreign.ID, codersdk.Pagination{})
	_ = requireSDKError(t, err, http.StatusNotFound)
	remove := codersdk.UpdateForkChatRecallChatRequest{Removed: true}
	_ = requireSDKError(t, member.UpdateForkChatRecallChat(ctx, foreign.ID, remove), http.StatusNotFound)
	_ = requireSDKError(t, member.UpdateForkChatRecallChat(ctx, child.ID, remove), http.StatusBadRequest)

	require.NoError(t, member.UpdateForkChatRecallChat(ctx, older.ID, remove))
	require.Empty(t, excerpts(codersdk.Pagination{}))
	_, rows = list(codersdk.Pagination{})
	require.Equal(t, []row{{id: newer.ID, excerpts: 1}, {id: older.ID, removed: true}}, rows)

	require.NoError(t, member.UpdateForkChatRecallChat(ctx, older.ID, codersdk.UpdateForkChatRecallChatRequest{}))
	_, rows = list(codersdk.Pagination{})
	require.Equal(t, []row{{id: newer.ID, excerpts: 1}}, rows, "waits for the indexer")

	_, err = client.UpdateForkChatRecall(ctx, orgID, codersdk.ForkChatRecallSettings{AIProviderID: provider.ID, EmbeddingModel: "embed-1"})
	require.NoError(t, err)
	got, _ = list(codersdk.Pagination{})
	require.True(t, got.Enabled, "a member sees that recall is on")
}

func TestForkChatRecallSetting(t *testing.T) {
	t.Parallel()

	t.Run("Enabled", func(t *testing.T) {
		t.Parallel()

		ctx := testutil.Context(t, testutil.WaitLong)
		client, db := coderdtest.NewWithDatabase(t, &coderdtest.Options{
			DeploymentValues: coderdtest.DeploymentValues(t, func(dv *codersdk.DeploymentValues) {
				dv.Experiments = []string{string(codersdk.ExperimentForkChatRecall)}
			}),
		})
		owner := coderdtest.CreateFirstUser(t, client)
		orgID := owner.OrganizationID
		orgAdmin, _ := coderdtest.CreateAnotherUser(t, client, orgID, rbac.ScopedRoleOrgAdmin(orgID))
		member, _ := coderdtest.CreateAnotherUser(t, client, orgID)
		auditor, _ := coderdtest.CreateAnotherUser(t, client, orgID, rbac.ScopedRoleOrgAuditor(orgID))
		compat := dbgen.AIProvider(t, db, database.AIProvider{Type: database.AIProviderTypeOpenaiCompat})
		anthropic := dbgen.AIProvider(t, db, database.AIProvider{Type: database.AIProviderTypeAnthropic})
		disabled := dbgen.AIProvider(t, db, database.AIProvider{Type: database.AIProviderTypeOpenai}, func(p *database.InsertAIProviderParams) {
			p.Enabled = false
		})

		got, err := orgAdmin.ForkChatRecall(ctx, orgID)
		require.NoError(t, err)
		require.Nil(t, got.Settings, "recall is off by default")

		want := codersdk.ForkChatRecallSettings{AIProviderID: compat.ID, EmbeddingModel: "embed-1"}
		updated, err := orgAdmin.UpdateForkChatRecall(ctx, orgID, codersdk.ForkChatRecallSettings{AIProviderID: compat.ID, EmbeddingModel: " embed-1 "})
		require.NoError(t, err)
		require.Equal(t, &want, updated.Settings)

		for name, req := range map[string]codersdk.ForkChatRecallSettings{
			"no model":          {AIProviderID: compat.ID, EmbeddingModel: " "},
			"long model":        {AIProviderID: compat.ID, EmbeddingModel: strings.Repeat("é", 201)},
			"unknown provider":  {AIProviderID: uuid.New(), EmbeddingModel: "embed-1"},
			"disabled provider": {AIProviderID: disabled.ID, EmbeddingModel: "embed-1"},
			"no OpenAI API":     {AIProviderID: anthropic.ID, EmbeddingModel: "embed-1"},
		} {
			_, err = orgAdmin.UpdateForkChatRecall(ctx, orgID, req)
			require.Len(t, requireSDKError(t, err, http.StatusBadRequest).Validations, 1, name)
		}

		_, err = member.ForkChatRecall(ctx, orgID)
		_ = requireSDKError(t, err, http.StatusNotFound)
		_, err = member.UpdateForkChatRecall(ctx, orgID, want)
		_ = requireSDKError(t, err, http.StatusNotFound)
		_ = requireSDKError(t, member.DeleteForkChatRecall(ctx, orgID), http.StatusNotFound)
		_, err = auditor.UpdateForkChatRecall(ctx, orgID, want)
		_ = requireSDKError(t, err, http.StatusForbidden)
		_ = requireSDKError(t, auditor.DeleteForkChatRecall(ctx, orgID), http.StatusForbidden)

		got, err = auditor.ForkChatRecall(ctx, orgID)
		require.NoError(t, err)
		require.Equal(t, &want, got.Settings, "rejected writes change nothing")

		require.NoError(t, orgAdmin.DeleteForkChatRecall(ctx, orgID))
		got, err = orgAdmin.ForkChatRecall(ctx, orgID)
		require.NoError(t, err)
		require.Nil(t, got.Settings)
	})

	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()

		ctx := testutil.Context(t, testutil.WaitLong)
		client := coderdtest.New(t, nil)
		owner := coderdtest.CreateFirstUser(t, client)

		_, err := client.ForkChatRecall(ctx, owner.OrganizationID)
		_ = requireSDKError(t, err, http.StatusForbidden)
		_, err = client.UpdateForkChatRecall(ctx, owner.OrganizationID, codersdk.ForkChatRecallSettings{})
		_ = requireSDKError(t, err, http.StatusForbidden)
		_ = requireSDKError(t, client.DeleteForkChatRecall(ctx, owner.OrganizationID), http.StatusForbidden)
		_, err = client.ForkChatRecallChats(ctx, owner.OrganizationID, codersdk.Pagination{})
		_ = requireSDKError(t, err, http.StatusForbidden)
		_, err = client.ForkChatRecallExcerpts(ctx, uuid.New(), codersdk.Pagination{})
		_ = requireSDKError(t, err, http.StatusForbidden)
		_ = requireSDKError(t, client.UpdateForkChatRecallChat(ctx, uuid.New(), codersdk.UpdateForkChatRecallChatRequest{}), http.StatusForbidden)
	})
}
