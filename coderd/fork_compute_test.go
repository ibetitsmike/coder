package coderd_test

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/forkcompute"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

func TestForkComputeAuthorization(t *testing.T) {
	t.Setenv("CODER_COMPUTE_MODULE_HOSTS", "modules.example.org")
	moduleDir := filepath.Join(t.TempDir(), "registry")
	t.Setenv("CODER_COMPUTE_MODULE_DIR", moduleDir)
	ctx := testutil.Context(t, testutil.WaitSuperLong)
	db, ps := dbtestutil.NewDB(t)
	admin := coderdtest.New(t, &coderdtest.Options{
		Database: db, Pubsub: ps, IncludeProvisionerDaemon: true, ChatWorkerDisabled: true,
		DeploymentValues: coderdtest.DeploymentValues(t, func(d *codersdk.DeploymentValues) {
			d.Experiments = []string{string(codersdk.ExperimentForkCompute)}
		}),
	})
	owner := coderdtest.CreateFirstUser(t, admin)
	org := owner.OrganizationID
	member, user := coderdtest.CreateAnotherUser(t, admin, org)
	path := "/api/v2/organizations/" + org.String() + "/compute"
	call := func(client *codersdk.Client, method, suffix string, body any, status int, out any) {
		t.Helper()
		res, err := client.Request(ctx, method, path+suffix, body)
		require.NoError(t, err)
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.Equal(t, status, res.StatusCode, "%s %s: %s", method, suffix, data)
		if out != nil {
			require.NoError(t, json.Unmarshal(data, out))
		}
	}
	p := codersdk.ForkComputeProfileRequest{ForkComputeProfile: codersdk.ForkComputeProfile{Name: "private", Operator: "registry", Version: 1, Type: "terraform-modules/v1"}, Settings: json.RawMessage(`{"host":"modules.example.org","policy":"private","quota_bytes":1048576}`)}
	call(member, http.MethodPost, "/profiles", p, 403, nil)
	call(admin, http.MethodPost, "/profiles", p, 204, nil)
	call(admin, http.MethodPost, "/profiles", p, 400, nil)
	var instance struct {
		ID uuid.UUID `json:"id"`
	}
	call(admin, http.MethodPost, "/instances", codersdk.ForkComputeInstanceRequest{Name: "modules", Profile: p.Name, Version: p.Version, Settings: json.RawMessage(`{}`)}, 201, &instance)
	inventory := func(client *codersdk.Client) []codersdk.ForkComputeInstance {
		t.Helper()
		var result codersdk.ForkComputeInventory
		call(client, http.MethodGet, "", nil, 200, &result)
		return result.Instances
	}
	var catalog codersdk.ForkComputeInventory
	call(admin, http.MethodGet, "", nil, 200, &catalog)
	require.Equal(t, []codersdk.ForkComputeProfile{p.ForkComputeProfile}, catalog.Profiles)
	require.Contains(t, catalog.Types, p.Type)
	call(member, http.MethodGet, "", nil, 200, &catalog)
	require.Empty(t, catalog.Instances)
	require.Empty(t, catalog.Profiles)
	require.Empty(t, catalog.Types)
	bind := map[string]any{"consumer": user.ID, "instance_id": instance.ID, "operation": "module.read", "scope": "ops/network/aws@1.2.0", "expires_at": time.Now().Add(10 * time.Minute)}
	var access forkcompute.Binding
	call(admin, http.MethodPost, "/bindings", bind, 201, &access)
	require.Len(t, inventory(member), 1)
	requestVersions := func(t *testing.T, client *codersdk.Client, chatID uuid.UUID, expected int) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, admin.URL.String()+"/v1/modules/ops/network/aws/versions?chat_id="+chatID.String(), nil)
		require.NoError(t, err)
		req.Host = "modules.example.org"
		req.Header.Set("Authorization", "Bearer "+org.String()+":"+access.ID.String()+":"+client.SessionToken())
		res, err := admin.HTTPClient.Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.Equal(t, expected, res.StatusCode, "%s", data)
		if expected == http.StatusNotFound {
			require.Contains(t, string(data), "missing module ops/network/aws@1.2.0")
		}
	}
	requestVersions(t, member, uuid.Nil, http.StatusNotFound)
	for name, restricted := range map[string]database.APIKey{
		"ReadOnly":    {Scopes: database.APIKeyScopes{"organization:read", "organization_member:read"}},
		"Allowlisted": {AllowList: database.AllowList{{Type: "organization", ID: "*"}, {Type: "organization_member", ID: "*"}}},
	} {
		t.Run(name, func(t *testing.T) {
			restricted.UserID = user.ID
			restricted.LoginType = database.LoginTypeToken
			restricted.TokenName = testutil.GetRandomName(t)
			_, token := dbgen.APIKey(t, db, restricted)
			client := codersdk.New(admin.URL)
			client.SetSessionToken(token)
			requestVersions(t, client, uuid.Nil, http.StatusForbidden)
		})
	}
	call(admin, http.MethodPost, "/probes/"+instance.ID.String(), nil, 204, nil)
	probed := inventory(member)
	require.Len(t, probed, 1)
	require.Equal(t, "healthy", probed[0].Health)
	require.False(t, probed[0].ObservedAt.IsZero())
	require.NoError(t, os.Rename(moduleDir, moduleDir+".backup"))
	require.NoError(t, os.WriteFile(moduleDir, nil, 0o600))
	call(admin, http.MethodPost, "/probes/"+instance.ID.String(), nil, 204, nil)
	failed := inventory(member)
	require.Len(t, failed, 1)
	require.Equal(t, "degraded", failed[0].Health)
	require.Nil(t, failed[0].Usage)
	require.NoError(t, os.Remove(moduleDir))
	require.NoError(t, os.Rename(moduleDir+".backup", moduleDir))
	call(member, http.MethodDelete, "/bindings/"+access.ID.String(), nil, 403, nil)
	version := coderdtest.CreateTemplateVersion(t, admin, org, nil)
	coderdtest.AwaitTemplateVersionJobCompleted(t, admin, version.ID)
	template := coderdtest.CreateTemplate(t, admin, org, version.ID)
	ws := coderdtest.CreateWorkspace(t, member, template.ID)
	coderdtest.AwaitWorkspaceBuildJobCompleted(t, member, ws.LatestBuild.ID)
	second := coderdtest.CreateWorkspace(t, admin, template.ID)
	coderdtest.AwaitWorkspaceBuildJobCompleted(t, admin, second.LatestBuild.ID)
	var page codersdk.ForkComputeInventory
	call(admin, http.MethodGet, "?limit=1", nil, 200, &page)
	require.Len(t, page.Instances, 2)
	require.Equal(t, int64(2), page.WorkspaceCount)
	require.Equal(t, instance.ID, page.Instances[0].ID)
	require.Equal(t, second.ID, page.Instances[1].ID)
	call(admin, http.MethodGet, "?limit=1&offset=1", nil, 200, &page)
	require.Len(t, page.Instances, 1)
	require.Equal(t, int64(2), page.WorkspaceCount)
	require.Equal(t, ws.ID, page.Instances[0].ID)
	require.Equal(t, "workspace/v1", page.Instances[0].Type)
	adminDeletion := coderdtest.CreateWorkspaceBuild(t, admin, second, database.WorkspaceTransitionDelete)
	coderdtest.AwaitWorkspaceBuildJobCompleted(t, admin, adminDeletion.ID)
	deletion := coderdtest.CreateWorkspaceBuild(t, member, ws, database.WorkspaceTransitionDelete)
	coderdtest.AwaitWorkspaceBuildJobCompleted(t, member, deletion.ID)
	remaining := inventory(member)
	require.Len(t, remaining, 1)
	require.Equal(t, instance.ID, remaining[0].ID)
	require.Equal(t, access.ID, remaining[0].Bindings[0].ID)
	_, err := db.UpdateMemberRoles(ctx, database.UpdateMemberRolesParams{UserID: user.ID, OrgID: org, GrantedRoles: []string{"organization-template-admin"}})
	require.NoError(t, err)
	require.Empty(t, inventory(member))
	status := func(expected codersdk.ForkComputeBindingStatus) {
		t.Helper()
		var page codersdk.ForkComputeInventory
		call(admin, http.MethodGet, "", nil, 200, &page)
		bindings := page.Instances[0].Bindings
		require.NotEmpty(t, bindings)
		require.Equal(t, expected, bindings[len(bindings)-1].Status)
	}
	status(codersdk.ForkComputeBindingMembershipChanged)
	_, err = db.UpdateMemberRoles(ctx, database.UpdateMemberRolesParams{UserID: user.ID, OrgID: org, GrantedRoles: []string{}})
	require.NoError(t, err)
	require.Len(t, inventory(member), 1, "restoring the roles resumes the binding")
	status(codersdk.ForkComputeBindingActive)
	store, err := forkdb.From(db)
	require.NoError(t, err)
	row, err := store.GetComputeCatalog(ctx, org)
	require.NoError(t, err)
	var saved forkcompute.Catalog
	require.NoError(t, forkcompute.Decode(row.Catalog, &saved))
	saved.Bindings[0].ExpiresAt = time.Now().Add(-time.Minute)
	expired, err := json.Marshal(saved)
	require.NoError(t, err)
	_, err = store.CompareAndSwapComputeCatalog(ctx, forkdb.CompareAndSwapComputeCatalogParams{OrganizationID: org, Revision: row.Revision, Catalog: expired})
	require.NoError(t, err)
	require.Empty(t, inventory(member))
	status(codersdk.ForkComputeBindingExpired)
	call(admin, http.MethodDelete, "/bindings/"+access.ID.String(), nil, 204, nil)

	config := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{OrganizationID: org})
	chat := dbgen.Chat(t, db, database.Chat{OrganizationID: org, OwnerID: user.ID, LastModelConfigID: config.ID})
	machine := chatstate.NewChatMachine(db, ps, chat.ID)
	transition := func(apply func(*chatstate.Tx) error) {
		t.Helper()
		_, err := machine.Update(ctx, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error { return apply(tx) })
		require.NoError(t, err)
	}
	prompt, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{codersdk.ChatMessageText("build")})
	require.NoError(t, err)
	send := func(tx *chatstate.Tx) error {
		_, err := tx.SendMessage(chatstate.SendMessageInput{
			Message: chatstate.Message{
				Role: database.ChatMessageRoleUser, Content: prompt, Visibility: database.ChatMessageVisibilityBoth,
				ContentVersion: chatprompt.CurrentContentVersion, CreatedBy: uuid.NullUUID{UUID: user.ID, Valid: true},
				ModelConfigID: uuid.NullUUID{UUID: config.ID, Valid: true},
			},
			BusyBehavior: chatstate.BusyBehaviorQueue, MaxQueueSize: codersdk.DefaultChatMaxQueuedMessagesPerChat,
		})
		return err
	}
	acquire := func(tx *chatstate.Tx) error {
		_, err := tx.Acquire(chatstate.AcquireInput{WorkerID: uuid.New(), RunnerID: uuid.New()})
		return err
	}
	finish := func(tx *chatstate.Tx) error {
		_, err := tx.FinishTurn(chatstate.FinishTurnInput{})
		return err
	}
	transition(send)
	transition(acquire)
	service := dbgen.User(t, db, database.User{IsServiceAccount: true})
	dbgen.OrganizationMember(t, db, database.OrganizationMember{OrganizationID: org, UserID: service.ID})
	runner := func() (string, *codersdk.Client) {
		key, token := dbgen.APIKey(t, db, database.APIKey{UserID: service.ID, LoginType: database.LoginTypeToken, TokenName: testutil.GetRandomName(t)})
		client := codersdk.New(admin.URL)
		client.SetSessionToken(token)
		return key.ID, client
	}
	key, isolated := runner()
	_, forged := runner()
	bind["consumer"] = service.ID
	bind["task_id"] = chat.ID
	limited, _ := dbgen.APIKey(t, db, database.APIKey{
		UserID: service.ID, LoginType: database.LoginTypeToken, TokenName: testutil.GetRandomName(t),
		Scopes: database.APIKeyScopes{"organization:read", "organization_member:read"},
	})
	bind["runner_key_id"] = limited.ID
	call(admin, http.MethodPost, "/bindings", bind, 403, nil)
	bind["runner_key_id"] = key
	call(admin, http.MethodPost, "/bindings", bind, 201, &access)
	require.Len(t, inventory(isolated), 1)
	requestVersions(t, isolated, chat.ID, http.StatusNotFound)
	requestVersions(t, forged, chat.ID, http.StatusForbidden)
	transition(send)
	require.Len(t, inventory(isolated), 1, "a queued message belongs to the next turn")
	status(codersdk.ForkComputeBindingActive)
	transition(finish)
	require.Empty(t, inventory(isolated), "the same runner started the next turn")
	status(codersdk.ForkComputeBindingTurnEnded)
	call(admin, http.MethodPost, "/bindings", bind, 201, &access)
	require.Len(t, inventory(isolated), 1)
	transition(acquire)
	require.Empty(t, inventory(isolated), "another runner restarted the turn")
	transition(finish)
	call(admin, http.MethodPost, "/bindings", bind, 400, nil)
	transition(send)
	call(admin, http.MethodPost, "/bindings", bind, 201, &access)
	require.Len(t, inventory(isolated), 1)
	require.NoError(t, db.DeleteOrganizationMember(ctx, database.DeleteOrganizationMemberParams{OrganizationID: org, UserID: user.ID}))
	require.Empty(t, inventory(isolated))

	call(admin, http.MethodDelete, "/instances/"+instance.ID.String(), nil, 204, nil)
	frozen := inventory(admin)
	require.Len(t, frozen, 1)
	require.Equal(t, "disconnected", frozen[0].Health)
	require.Empty(t, frozen[0].Bindings)
	p.Version++
	call(admin, http.MethodPost, "/profiles", p, 204, nil)
	call(admin, http.MethodPost, "/instances", codersdk.ForkComputeInstanceRequest{ID: instance.ID, Name: "modules", Profile: p.Name, Version: p.Version, Settings: json.RawMessage(`{}`)}, 201, nil)
	resumed := inventory(admin)
	require.Len(t, resumed, 1)
	require.Equal(t, instance.ID, resumed[0].ID)
	require.Empty(t, resumed[0].Bindings)

	for range 51 {
		w := dbgen.Workspace(t, db, database.WorkspaceTable{OrganizationID: org, TemplateID: template.ID, OwnerID: owner.UserID})
		job := dbgen.ProvisionerJob(t, db, nil, database.ProvisionerJob{OrganizationID: org, InitiatorID: owner.UserID, Tags: database.StringMap{"test": w.ID.String()}})
		dbgen.WorkspaceBuild(t, db, database.WorkspaceBuild{WorkspaceID: w.ID, TemplateVersionID: version.ID, InitiatorID: owner.UserID, JobID: job.ID})
	}
	for _, suffix := range []string{"", "?limit=100"} {
		call(admin, http.MethodGet, suffix, nil, 200, &page)
		require.Equal(t, int64(51), page.WorkspaceCount)
		require.Len(t, page.Instances, 51, "one external instance and 50 workspaces")
	}
}
