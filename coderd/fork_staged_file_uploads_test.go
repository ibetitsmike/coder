package coderd_test

// This file is fork code: it covers the staged chat attachment routes of the
// fork-staged-attachments experiment.

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"io"
	"math/rand"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/util/ptr"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/serpent"
)

func TestForkChatStagedFiles(t *testing.T) {
	t.Parallel()

	newChat := func(t *testing.T, db database.Store, orgID, ownerID uuid.UUID) database.Chat {
		return dbgen.Chat(t, db, database.Chat{
			OrganizationID:    orgID,
			OwnerID:           ownerID,
			LastModelConfigID: dbgen.ChatModelConfig(t, db, database.ChatModelConfig{OrganizationID: orgID}).ID,
		})
	}

	t.Run("Enabled", func(t *testing.T) {
		t.Parallel()

		ctx := testutil.Context(t, testutil.WaitLong)
		db, ps, sqlDB := dbtestutil.NewDBWithSQLDB(t)
		fdb, err := forkdb.From(db)
		require.NoError(t, err)
		values := coderdtest.DeploymentValues(t)
		values.Experiments = serpent.StringArray{string(codersdk.ExperimentForkStagedAttachments)}
		client := coderdtest.New(t, &coderdtest.Options{DeploymentValues: values, Database: db, Pubsub: ps})
		owner := coderdtest.CreateFirstUser(t, client)
		member, memberUser := coderdtest.CreateAnotherUser(t, client, owner.OrganizationID)
		chat := newChat(t, db, owner.OrganizationID, owner.UserID)

		// Two full chunks and a partial one, behind a reader that is not a
		// bytes type so the client streams it.
		data := make([]byte, 2*chatd.StagedFileChunkBytes+chatd.StagedFileChunkBytes/2+7)
		_, _ = rand.New(rand.NewSource(1)).Read(data) //nolint:gosec // Synthetic test bytes.
		staged, err := client.UploadForkChatStagedFile(ctx, chat.ID, "application/x-tar", "../logs.tar", int64(len(data)), io.MultiReader(bytes.NewReader(data)))
		require.NoError(t, err)
		require.Equal(t, chat.ID, staged.ChatID)
		require.Equal(t, "logs.tar", staged.Name, "the name is sanitized")
		require.Equal(t, "application/x-tar", staged.MediaType)
		require.Equal(t, codersdk.ForkChatStagedFileStateStaged, staged.State)
		require.EqualValues(t, len(data), staged.SizeBytes)
		require.EqualValues(t, len(data), staged.ReceivedBytes)
		require.Empty(t, staged.DeliveredPath)

		row, err := fdb.GetChatStagedFile(ctx, forkdb.GetChatStagedFileParams{ID: staged.ID, ChatID: chat.ID})
		require.NoError(t, err)
		sum := sha256.Sum256(data)
		require.Equal(t, sum[:], row.Sha256)
		var stored []byte
		for seq := int32(0); seq < 3; seq++ {
			chunk, err := fdb.GetChatStagedFileChunk(ctx, forkdb.GetChatStagedFileChunkParams{StagedFileID: staged.ID, ChatID: chat.ID, Seq: seq})
			require.NoError(t, err)
			stored = append(stored, chunk...)
		}
		require.Equal(t, data, stored, "the chunks hold the exact bytes")

		files, err := client.ForkChatStagedFiles(ctx, chat.ID)
		require.NoError(t, err)
		require.Equal(t, []codersdk.ForkChatStagedFile{staged}, files)

		// Another member cannot see the chat. An owner who can see it
		// cannot stage into it.
		_, err = member.ForkChatStagedFiles(ctx, chat.ID)
		_ = requireSDKError(t, err, http.StatusNotFound)
		memberChat := newChat(t, db, owner.OrganizationID, memberUser.ID)
		_, err = client.UploadForkChatStagedFile(ctx, memberChat.ID, "text/plain", "a.txt", 1, bytes.NewReader([]byte("a")))
		_ = requireSDKError(t, err, http.StatusForbidden)
		err = client.DeleteForkChatStagedFile(ctx, memberChat.ID, uuid.New())
		_ = requireSDKError(t, err, http.StatusForbidden)

		_, err = client.UploadForkChatStagedFile(ctx, chat.ID, "text/plain", "", 1, bytes.NewReader([]byte("a")))
		_ = requireSDKError(t, err, http.StatusBadRequest)
		_, err = client.UploadForkChatStagedFile(ctx, chat.ID, "text/plain", "a.txt", -1, io.MultiReader(bytes.NewReader([]byte("a"))))
		_ = requireSDKError(t, err, http.StatusLengthRequired)

		_, err = client.UpdateForkOrganizationStagedFilePolicy(ctx, owner.OrganizationID, codersdk.ForkOrganizationStagedFilePolicy{
			MaxFileBytes:      ptr.Ref[int64](4),
			AllowedMediaTypes: []string{"text/*"},
		})
		require.NoError(t, err)
		_, err = client.UploadForkChatStagedFile(ctx, chat.ID, "text/plain", "big.txt", 5, bytes.NewReader([]byte("12345")))
		sdkErr := requireSDKError(t, err, http.StatusRequestEntityTooLarge)
		require.Equal(t, chatd.StagedFileReasonFileTooLarge, sdkErr.Detail)
		_, err = client.UploadForkChatStagedFile(ctx, chat.ID, "image/png", "a.png", 1, bytes.NewReader([]byte("a")))
		sdkErr = requireSDKError(t, err, http.StatusUnsupportedMediaType)
		require.Equal(t, chatd.StagedFileReasonMediaType, sdkErr.Detail)
		_, err = client.UploadForkChatStagedFile(ctx, chat.ID, "", "a.txt", 1, bytes.NewReader([]byte("a")))
		sdkErr = requireSDKError(t, err, http.StatusUnsupportedMediaType)
		require.Equal(t, chatd.StagedFileReasonMediaType, sdkErr.Detail, "a missing Content-Type is application/octet-stream")
		empty, err := client.UploadForkChatStagedFile(ctx, chat.ID, "text/plain; charset=utf-8", "empty.txt", 0, nil)
		require.NoError(t, err)
		require.Equal(t, "text/plain", empty.MediaType)
		require.Equal(t, codersdk.ForkChatStagedFileStateStaged, empty.State)
		files, err = client.ForkChatStagedFiles(ctx, chat.ID)
		require.NoError(t, err)
		require.Len(t, files, 2, "rejected uploads store nothing")

		// A file that a delivery holds cannot be canceled.
		message := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID})
		_, err = sqlDB.ExecContext(ctx, `UPDATE chat_staged_files SET state = 'delivering', message_id = $2, attempt_id = gen_random_uuid(), lease_expires_at = now() + interval '1 minute' WHERE id = $1`, empty.ID, message.ID)
		require.NoError(t, err)
		err = client.DeleteForkChatStagedFile(ctx, chat.ID, empty.ID)
		_ = requireSDKError(t, err, http.StatusConflict)

		require.NoError(t, client.DeleteForkChatStagedFile(ctx, chat.ID, staged.ID))
		err = client.DeleteForkChatStagedFile(ctx, chat.ID, staged.ID)
		_ = requireSDKError(t, err, http.StatusNotFound)
		_, err = fdb.GetChatStagedFileChunk(ctx, forkdb.GetChatStagedFileChunkParams{StagedFileID: staged.ID, ChatID: chat.ID, Seq: 0})
		require.ErrorIs(t, err, sql.ErrNoRows, "a delete releases the bytes")
		files, err = client.ForkChatStagedFiles(ctx, chat.ID)
		require.NoError(t, err)
		require.Len(t, files, 1)
		require.Equal(t, empty.ID, files[0].ID)
	})

	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()

		ctx := testutil.Context(t, testutil.WaitLong)
		db, ps := dbtestutil.NewDB(t)
		client := coderdtest.New(t, &coderdtest.Options{Database: db, Pubsub: ps})
		owner := coderdtest.CreateFirstUser(t, client)
		chat := newChat(t, db, owner.OrganizationID, owner.UserID)

		_, err := client.UploadForkChatStagedFile(ctx, chat.ID, "text/plain", "a.txt", 1, bytes.NewReader([]byte("a")))
		_ = requireSDKError(t, err, http.StatusForbidden)
		_, err = client.ForkChatStagedFiles(ctx, chat.ID)
		_ = requireSDKError(t, err, http.StatusForbidden)
		err = client.DeleteForkChatStagedFile(ctx, chat.ID, uuid.New())
		_ = requireSDKError(t, err, http.StatusForbidden)
	})
}
