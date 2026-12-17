package coderd_test

// This file is fork code: it covers the client upload IDs of staged chat
// attachments in the fork-staged-attachments experiment.

import (
	"bytes"
	"database/sql"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/serpent"
)

func TestForkChatStagedFileUploadIDs(t *testing.T) {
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
	newChat := func(ownerID uuid.UUID) database.Chat {
		return dbgen.Chat(t, db, database.Chat{
			OrganizationID:    owner.OrganizationID,
			OwnerID:           ownerID,
			LastModelConfigID: dbgen.ChatModelConfig(t, db, database.ChatModelConfig{OrganizationID: owner.OrganizationID}).ID,
		})
	}
	listIDs := func(chatID uuid.UUID) []uuid.UUID {
		files, err := client.ForkChatStagedFiles(ctx, chatID)
		require.NoError(t, err)
		ids := make([]uuid.UUID, 0, len(files))
		for _, f := range files {
			ids = append(ids, f.ID)
		}
		return ids
	}
	upload := func(chatID, uploadID uuid.UUID, data string) (codersdk.ForkChatStagedFile, error) {
		return client.UploadForkChatStagedFileWithID(ctx, chatID, uploadID, "application/zip", "a.zip", int64(len(data)), bytes.NewReader([]byte(data)))
	}

	t.Run("RetryAfterLostResponse", func(t *testing.T) {
		t.Parallel()
		chat := newChat(owner.UserID)
		uploadID := uuid.New()
		first, err := upload(chat.ID, uploadID, "abc")
		require.NoError(t, err)
		require.Equal(t, codersdk.ForkChatStagedFileStateStaged, first.State)
		require.Equal(t, &uploadID, first.UploadID)

		// The response of the first request was lost, so the client sends
		// the same upload again. The server keeps the first bytes.
		retry, err := upload(chat.ID, uploadID, "xyz")
		require.NoError(t, err)
		require.Equal(t, first, retry)
		require.Equal(t, []uuid.UUID{first.ID}, listIDs(chat.ID), "one logical upload is one file")
		chunk, err := fdb.GetChatStagedFileChunk(ctx, forkdb.GetChatStagedFileChunkParams{StagedFileID: first.ID, ChatID: chat.ID, Seq: 0})
		require.NoError(t, err)
		require.Equal(t, []byte("abc"), chunk)

		_, err = client.UploadForkChatStagedFileWithID(ctx, chat.ID, uploadID, "application/zip", "a.zip", 4, bytes.NewReader([]byte("abcd")))
		_ = requireSDKError(t, err, http.StatusConflict)
		_, err = client.UploadForkChatStagedFileWithID(ctx, chat.ID, uploadID, "application/zip", "b.zip", 3, bytes.NewReader([]byte("abc")))
		_ = requireSDKError(t, err, http.StatusConflict)
		require.Len(t, listIDs(chat.ID), 1, "a mismatched retry stores nothing")

		// The same upload ID in another chat is another upload.
		other := newChat(owner.UserID)
		otherFile, err := upload(other.ID, uploadID, "abc")
		require.NoError(t, err)
		require.NotEqual(t, first.ID, otherFile.ID)
	})

	t.Run("RetryWhileUploading", func(t *testing.T) {
		t.Parallel()
		chat := newChat(owner.UserID)
		uploadID := uuid.New()
		// The first request reserved the file and still streams its bytes.
		reserved, existing, err := chatd.ReserveStagedFileUpload(ctx, db, chat.ID, uploadID, "a.zip", "application/zip", 3)
		require.NoError(t, err)
		require.False(t, existing)
		_, err = upload(chat.ID, uploadID, "abc")
		_ = requireSDKError(t, err, http.StatusConflict)
		require.Equal(t, []uuid.UUID{reserved.ID}, listIDs(chat.ID))

		// A first request that fails releases its file, so a retry stores
		// the upload anew.
		_, err = chatd.WriteStagedFile(ctx, fdb, reserved, bytes.NewReader([]byte("ab")))
		require.ErrorIs(t, err, chatd.ErrStagedFileBody)
		retry, err := upload(chat.ID, uploadID, "abc")
		require.NoError(t, err)
		require.Equal(t, []uuid.UUID{retry.ID}, listIDs(chat.ID))
	})

	t.Run("CancelBeforeUpload", func(t *testing.T) {
		t.Parallel()
		chat := newChat(owner.UserID)
		uploadID := uuid.New()
		require.NoError(t, client.CancelForkChatStagedFileUpload(ctx, chat.ID, uploadID))
		_, err := upload(chat.ID, uploadID, "abc")
		_ = requireSDKError(t, err, http.StatusConflict)
		require.Empty(t, listIDs(chat.ID), "a canceled upload is never stored")
	})

	t.Run("CancelAfterCommit", func(t *testing.T) {
		t.Parallel()
		chat := newChat(owner.UserID)
		uploadID := uuid.New()
		staged, err := upload(chat.ID, uploadID, "abc")
		require.NoError(t, err)
		// The client never saw the response and cancels the upload.
		require.NoError(t, client.CancelForkChatStagedFileUpload(ctx, chat.ID, uploadID))
		require.Empty(t, listIDs(chat.ID))
		_, err = fdb.GetChatStagedFileChunk(ctx, forkdb.GetChatStagedFileChunkParams{StagedFileID: staged.ID, ChatID: chat.ID, Seq: 0})
		require.ErrorIs(t, err, sql.ErrNoRows, "a cancel releases the bytes")
		_, err = upload(chat.ID, uploadID, "abc")
		_ = requireSDKError(t, err, http.StatusConflict)
		require.Empty(t, listIDs(chat.ID), "a retry after a cancel stores nothing")
		require.NoError(t, client.CancelForkChatStagedFileUpload(ctx, chat.ID, uploadID), "a cancel is idempotent")
	})

	t.Run("DeleteRetiresUploadID", func(t *testing.T) {
		t.Parallel()
		chat := newChat(owner.UserID)
		removedID, keptID := uuid.New(), uuid.New()
		removed, err := upload(chat.ID, removedID, "abc")
		require.NoError(t, err)
		kept, err := upload(chat.ID, keptID, "def")
		require.NoError(t, err)
		require.NoError(t, client.DeleteForkChatStagedFile(ctx, chat.ID, removed.ID))

		// A late retry of the removed upload stores nothing, and the other
		// upload still finds its file.
		_, err = upload(chat.ID, removedID, "abc")
		require.Equal(t, "The upload was canceled.", requireSDKError(t, err, http.StatusConflict).Message)
		retry, err := upload(chat.ID, keptID, "def")
		require.NoError(t, err)
		require.Equal(t, kept, retry)
		require.Equal(t, []uuid.UUID{kept.ID}, listIDs(chat.ID))
	})

	t.Run("CancelDuringUpload", func(t *testing.T) {
		t.Parallel()
		chat := newChat(owner.UserID)
		uploadID := uuid.New()
		reserved, _, err := chatd.ReserveStagedFileUpload(ctx, db, chat.ID, uploadID, "a.zip", "application/zip", 3)
		require.NoError(t, err)
		require.NoError(t, client.CancelForkChatStagedFileUpload(ctx, chat.ID, uploadID))
		_, err = chatd.WriteStagedFile(ctx, fdb, reserved, bytes.NewReader([]byte("abc")))
		require.ErrorIs(t, err, chatd.ErrStagedFileGone)
		require.Empty(t, listIDs(chat.ID))
	})

	t.Run("CancelAfterSend", func(t *testing.T) {
		t.Parallel()
		chat := newChat(owner.UserID)
		uploadID := uuid.New()
		staged, err := upload(chat.ID, uploadID, "abc")
		require.NoError(t, err)
		message := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID})
		_, err = sqlDB.ExecContext(ctx, `UPDATE chat_staged_files SET state = 'pending', message_id = $2 WHERE id = $1`, staged.ID, message.ID)
		require.NoError(t, err)
		err = client.CancelForkChatStagedFileUpload(ctx, chat.ID, uploadID)
		_ = requireSDKError(t, err, http.StatusConflict)
		require.Equal(t, []uuid.UUID{staged.ID}, listIDs(chat.ID), "a sent file stays")
		retry, err := upload(chat.ID, uploadID, "abc")
		require.NoError(t, err, "a refused cancel does not end the upload ID")
		require.Equal(t, staged.ID, retry.ID)
	})

	t.Run("Access", func(t *testing.T) {
		t.Parallel()
		chat := newChat(memberUser.ID)
		uploadID := uuid.New()
		_, err := member.UploadForkChatStagedFileWithID(ctx, chat.ID, uploadID, "application/zip", "a.zip", 3, bytes.NewReader([]byte("abc")))
		require.NoError(t, err)
		err = client.CancelForkChatStagedFileUpload(ctx, chat.ID, uploadID)
		_ = requireSDKError(t, err, http.StatusForbidden)
		_, err = client.UploadForkChatStagedFileWithID(ctx, chat.ID, uploadID, "application/zip", "a.zip", 3, bytes.NewReader([]byte("abc")))
		_ = requireSDKError(t, err, http.StatusForbidden)

		res, err := member.Request(ctx, http.MethodPost, "/api/v2/chats/fork/"+chat.ID.String()+"/staged-files", []byte("abc"), func(r *http.Request) {
			r.Header.Set("Content-Type", "application/zip")
			r.Header.Set("Content-Disposition", "attachment; filename=a.zip")
			r.Header.Set(codersdk.ForkStagedFileUploadIDHeader, "not-a-uuid")
		})
		require.NoError(t, err)
		defer res.Body.Close()
		require.Equal(t, http.StatusBadRequest, res.StatusCode)
	})

	t.Run("Purge", func(t *testing.T) {
		t.Parallel()
		chat := newChat(owner.UserID)
		oldID, newID := uuid.New(), uuid.New()
		require.NoError(t, client.CancelForkChatStagedFileUpload(ctx, chat.ID, oldID))
		require.NoError(t, client.CancelForkChatStagedFileUpload(ctx, chat.ID, newID))
		_, err := sqlDB.ExecContext(ctx, `UPDATE chat_staged_file_uploads SET created_at = now() - interval '9 days' WHERE upload_id = $1`, oldID)
		require.NoError(t, err)
		deleted, err := fdb.DeleteOldChatStagedFileUploads(ctx, 100)
		require.NoError(t, err)
		require.EqualValues(t, 1, deleted)
		_, err = upload(chat.ID, newID, "abc")
		_ = requireSDKError(t, err, http.StatusConflict)
	})
}
