package coderd_test

// This file is fork code: it covers the staged file policy of the
// fork-staged-attachments experiment on direct workspace uploads.

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbfake"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/util/ptr"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

func TestForkDirectUploadStagedFilePolicy(t *testing.T) {
	t.Parallel()

	withStagedAttachments := func(o *coderdtest.Options) {
		o.DeploymentValues.Experiments = append(o.DeploymentValues.Experiments, string(codersdk.ExperimentForkStagedAttachments))
	}

	t.Run("Enabled", func(t *testing.T) {
		t.Parallel()

		ctx := testutil.Context(t, testutil.WaitLong)
		client, db := newChatClientWithDatabase(t, withStagedAttachments)
		firstUser := coderdtest.CreateFirstUser(t, client.Client)
		_ = createChatModel(t, client)
		workspaceBuild := dbfake.WorkspaceBuild(t, db, database.WorkspaceTable{
			OrganizationID: firstUser.OrganizationID,
			OwnerID:        firstUser.UserID,
		}).WithAgent().Do()
		home := startChatUploadAgent(t, client, workspaceBuild)
		chat := createBoundChat(ctx, t, client, firstUser.OrganizationID, workspaceBuild.Workspace.ID)

		_, err := client.UpdateForkOrganizationStagedFilePolicy(ctx, firstUser.OrganizationID, codersdk.ForkOrganizationStagedFilePolicy{
			MaxFileBytes:      ptr.Ref[int64](8),
			AllowedMediaTypes: []string{"application/*"},
			BlockedMediaTypes: []string{"application/x-msdownload"},
		})
		require.NoError(t, err)

		_, err = client.UploadChatWorkspaceFile(ctx, chat.ID, "image/png", "a.png", bytes.NewReader([]byte("png")))
		sdkErr := requireSDKError(t, err, http.StatusUnsupportedMediaType)
		require.Equal(t, chatd.StagedFileReasonMediaType, sdkErr.Detail)
		_, err = client.UploadChatWorkspaceFile(ctx, chat.ID, "application/x-msdownload", "a.exe", bytes.NewReader([]byte("MZ")))
		sdkErr = requireSDKError(t, err, http.StatusUnsupportedMediaType)
		require.Equal(t, chatd.StagedFileReasonMediaType, sdkErr.Detail)

		// A declared size over the limit fails before the agent sees it.
		_, err = client.UploadChatWorkspaceFile(ctx, chat.ID, "application/zip", "big.zip", bytes.NewReader([]byte("123456789")))
		sdkErr = requireSDKError(t, err, http.StatusRequestEntityTooLarge)
		require.Equal(t, chatd.StagedFileReasonFileTooLarge, sdkErr.Detail)

		// A streamed body of unknown size fails once it passes the limit,
		// and the agent keeps no partial file.
		_, err = client.UploadChatWorkspaceFile(ctx, chat.ID, "application/zip", "stream.zip", io.MultiReader(bytes.NewReader(bytes.Repeat([]byte("x"), 4096))))
		sdkErr = requireSDKError(t, err, http.StatusRequestEntityTooLarge)
		require.Equal(t, chatd.StagedFileReasonFileTooLarge, sdkErr.Detail)
		filesDir := filepath.Join(home, ".coder", "chats", chat.ID.String(), "files")
		testutil.Eventually(ctx, t, func(_ context.Context) bool {
			entries, err := os.ReadDir(filesDir)
			return (err == nil || os.IsNotExist(err)) && len(entries) == 0
		}, testutil.IntervalFast, "the rejected upload leaves no file")

		// A streamed body at the limit lands with its exact bytes.
		payload := []byte("12345678")
		resp, err := client.UploadChatWorkspaceFile(ctx, chat.ID, "application/zip", "ok.zip", io.MultiReader(bytes.NewReader(payload)))
		require.NoError(t, err)
		require.Equal(t, filepath.Join(filesDir, "ok.zip"), resp.Path)
		onDisk, err := os.ReadFile(resp.Path)
		require.NoError(t, err)
		require.Equal(t, payload, onDisk)
	})

	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()

		ctx := testutil.Context(t, testutil.WaitLong)
		rawDB, ps := dbtestutil.NewDB(t)
		client, db := newChatClientWithDatabase(t, func(o *coderdtest.Options) {
			o.Database, o.Pubsub = rawDB, ps
		})
		firstUser := coderdtest.CreateFirstUser(t, client.Client)
		_ = createChatModel(t, client)
		workspaceBuild := dbfake.WorkspaceBuild(t, db, database.WorkspaceTable{
			OrganizationID: firstUser.OrganizationID,
			OwnerID:        firstUser.UserID,
		}).WithAgent().Do()
		_ = startChatUploadAgent(t, client, workspaceBuild)
		chat := createBoundChat(ctx, t, client, firstUser.OrganizationID, workspaceBuild.Workspace.ID)

		// A stored policy has no effect while the experiment is off.
		fdb, err := forkdb.From(rawDB)
		require.NoError(t, err)
		_, err = fdb.UpsertChatOrganizationStagedFilePolicy(ctx, forkdb.UpsertChatOrganizationStagedFilePolicyParams{
			OrganizationID:    firstUser.OrganizationID,
			MaxFileBytes:      sql.NullInt64{Int64: 4, Valid: true},
			AllowedMediaTypes: []string{"text/*"},
			BlockedMediaTypes: []string{},
		})
		require.NoError(t, err)

		payload := bytes.Repeat([]byte{0x89, 'P', 'N', 'G'}, 4)
		resp, err := client.UploadChatWorkspaceFile(ctx, chat.ID, "image/png", "a.png", io.MultiReader(bytes.NewReader(payload)))
		require.NoError(t, err)
		onDisk, err := os.ReadFile(resp.Path)
		require.NoError(t, err)
		require.Equal(t, payload, onDisk)
	})
}
