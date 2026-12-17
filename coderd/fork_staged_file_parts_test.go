package coderd_test

// This file is fork code: it covers the fork-staged-file message parts of
// the fork-staged-attachments experiment at the API.

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

func TestForkStagedFileParts(t *testing.T) {
	t.Parallel()

	enabled := func(o *coderdtest.Options) {
		o.DeploymentValues.Experiments = append(o.DeploymentValues.Experiments, string(codersdk.ExperimentForkStagedAttachments))
	}
	client, db := newChatClientWithDatabase(t, withChatWorkerDisabled, enabled)
	user := coderdtest.CreateFirstUser(t, client.Client)
	modelConfig := createChatModel(t, client)

	newChat := func(t *testing.T, status database.ChatStatus) database.Chat {
		return dbgen.Chat(t, db, database.Chat{
			OrganizationID: user.OrganizationID, OwnerID: user.UserID,
			LastModelConfigID: modelConfig.ID, Status: status,
		})
	}
	upload := func(t *testing.T, chatID uuid.UUID) codersdk.ForkChatStagedFile {
		ctx := testutil.Context(t, testutil.WaitLong)
		data := []byte("synthetic staged bytes\x00\xff")
		staged, err := client.UploadForkChatStagedFile(ctx, chatID, "application/x-tar", "logs.tar", int64(len(data)), bytes.NewReader(data))
		require.NoError(t, err)
		require.Equal(t, codersdk.ForkChatStagedFileStateStaged, staged.State)
		return staged
	}
	state := func(t *testing.T, chatID, fileID uuid.UUID) codersdk.ForkChatStagedFileState {
		files, err := client.ForkChatStagedFiles(testutil.Context(t, testutil.WaitLong), chatID)
		require.NoError(t, err)
		for _, file := range files {
			if file.ID == fileID {
				return file.State
			}
		}
		t.Fatalf("staged file %s not listed", fileID)
		return ""
	}
	stagedPart := func(id uuid.UUID) codersdk.ChatInputPart {
		return codersdk.ChatInputPart{Type: codersdk.ChatInputPartTypeForkStagedFile, FileID: id}
	}

	t.Run("SendSubmits", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		chat := newChat(t, database.ChatStatusWaiting)
		staged := upload(t, chat.ID)

		// A staged-only send. The client name is ignored; the stored row
		// supplies it.
		part := stagedPart(staged.ID)
		part.FileName = "evil.sh"
		resp, err := client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{Content: []codersdk.ChatInputPart{part}})
		require.NoError(t, err)
		require.NotNil(t, resp.Message)
		require.Len(t, resp.Message.Content, 1)
		got := resp.Message.Content[0]
		require.Equal(t, codersdk.ChatMessagePartTypeForkStagedFile, got.Type)
		require.Equal(t, uuid.NullUUID{UUID: staged.ID, Valid: true}, got.FileID)
		require.Equal(t, "logs.tar", got.Name)
		require.Equal(t, codersdk.ForkChatStagedFileStatePending, state(t, chat.ID, staged.ID))

		listed, err := client.GetChatMessages(ctx, chat.ID, nil)
		require.NoError(t, err)
		last := listed.Messages[len(listed.Messages)-1]
		require.Equal(t, resp.Message.ID, last.ID)
		require.Equal(t, codersdk.ChatMessagePartTypeForkStagedFile, last.Content[0].Type)

		// The file belongs to that message now; another send cannot take it.
		_, err = client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{Content: []codersdk.ChatInputPart{
			{Type: codersdk.ChatInputPartTypeText, Text: "again"}, stagedPart(staged.ID),
		}})
		require.Equal(t, "Staged attachment unavailable.", requireSDKError(t, err, http.StatusConflict).Message)
	})

	t.Run("QueuedSend", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		chat := newChat(t, database.ChatStatusRunning)
		staged := upload(t, chat.ID)

		resp, err := client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{
			Content:      []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: "later"}, stagedPart(staged.ID)},
			BusyBehavior: codersdk.ChatBusyBehaviorQueue,
		})
		require.NoError(t, err)
		require.True(t, resp.Queued)
		require.Equal(t, codersdk.ForkChatStagedFileStateQueued, state(t, chat.ID, staged.ID))
	})

	t.Run("Rejected", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		chat := newChat(t, database.ChatStatusWaiting)
		staged := upload(t, chat.ID)

		send := func(parts ...codersdk.ChatInputPart) error {
			_, err := client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{Content: parts})
			return err
		}
		requireSDKError(t, send(stagedPart(uuid.New())), http.StatusBadRequest)
		requireSDKError(t, send(stagedPart(uuid.Nil)), http.StatusBadRequest)
		require.Equal(t, "A staged file can be attached only once.",
			requireSDKError(t, send(stagedPart(staged.ID), stagedPart(staged.ID)), http.StatusBadRequest).Detail)

		// A file of another chat is unknown here.
		elsewhere := upload(t, newChat(t, database.ChatStatusWaiting).ID)
		requireSDKError(t, send(stagedPart(elsewhere.ID)), http.StatusBadRequest)

		// An upload that has not finished cannot be sent.
		fdb, err := forkdb.From(db)
		require.NoError(t, err)
		uploading, err := fdb.InsertChatStagedFile(dbauthz.AsSystemRestricted(ctx), forkdb.InsertChatStagedFileParams{
			ID: uuid.New(), Name: "part.bin", MediaType: "application/octet-stream",
			SizeBytes: 10, RetentionSeconds: 3600, ChatID: chat.ID,
		})
		require.NoError(t, err)
		requireSDKError(t, send(stagedPart(uploading.ID)), http.StatusConflict)

		// Creating a chat cannot attach staged files, and an edit cannot take
		// a file of another chat.
		_, err = client.CreateChat(ctx, codersdk.CreateChatRequest{
			OrganizationID: user.OrganizationID,
			Content:        []codersdk.ChatInputPart{stagedPart(staged.ID)},
		})
		requireSDKError(t, err, http.StatusBadRequest)
		sent, err := client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{Content: []codersdk.ChatInputPart{
			{Type: codersdk.ChatInputPartTypeText, Text: "hello"},
		}})
		require.NoError(t, err)
		require.NotNil(t, sent.Message)
		_, err = client.EditChatMessage(ctx, chat.ID, sent.Message.ID, codersdk.EditChatMessageRequest{Content: []codersdk.ChatInputPart{
			{Type: codersdk.ChatInputPartTypeText, Text: "hello"}, stagedPart(elsewhere.ID),
		}})
		requireSDKError(t, err, http.StatusBadRequest)
		require.Equal(t, codersdk.ForkChatStagedFileStateStaged, state(t, elsewhere.ChatID, elsewhere.ID))

		// None of the refused requests took the file.
		require.Equal(t, codersdk.ForkChatStagedFileStateStaged, state(t, chat.ID, staged.ID))
	})

	// The API accepts part types trimmed and in any case, so every check
	// sees such a staged part too.
	t.Run("TypeSpelling", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		spelled := func(id uuid.UUID) codersdk.ChatInputPart {
			return codersdk.ChatInputPart{Type: " Fork-Staged-FILE\t", FileID: id}
		}
		text := codersdk.ChatInputPart{Type: codersdk.ChatInputPartTypeText, Text: "hello"}

		chat := newChat(t, database.ChatStatusWaiting)
		staged := upload(t, chat.ID)
		_, err := client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{Content: []codersdk.ChatInputPart{
			stagedPart(staged.ID), spelled(staged.ID),
		}})
		require.Equal(t, "A staged file can be attached only once.", requireSDKError(t, err, http.StatusBadRequest).Detail)

		sent, err := client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{Content: []codersdk.ChatInputPart{text}})
		require.NoError(t, err)
		require.NotNil(t, sent.Message)
		_, err = client.EditChatMessage(ctx, chat.ID, sent.Message.ID, codersdk.EditChatMessageRequest{Content: []codersdk.ChatInputPart{
			text, spelled(staged.ID),
		}})
		require.NoError(t, err)
		require.Equal(t, codersdk.ForkChatStagedFileStatePending, state(t, chat.ID, staged.ID))

		sendChat := newChat(t, database.ChatStatusWaiting)
		sendFile := upload(t, sendChat.ID)
		resp, err := client.CreateChatMessage(ctx, sendChat.ID, codersdk.CreateChatMessageRequest{Content: []codersdk.ChatInputPart{spelled(sendFile.ID)}})
		require.NoError(t, err)
		require.NotNil(t, resp.Message)
		require.Equal(t, codersdk.ChatMessagePartTypeForkStagedFile, resp.Message.Content[0].Type)
		require.Equal(t, codersdk.ForkChatStagedFileStatePending, state(t, sendChat.ID, sendFile.ID))

		queuedChat := newChat(t, database.ChatStatusRunning)
		queuedFile := upload(t, queuedChat.ID)
		queuedResp, err := client.CreateChatMessage(ctx, queuedChat.ID, codersdk.CreateChatMessageRequest{
			Content:      []codersdk.ChatInputPart{text, spelled(queuedFile.ID)},
			BusyBehavior: codersdk.ChatBusyBehaviorQueue,
		})
		require.NoError(t, err)
		require.True(t, queuedResp.Queued)
		require.Equal(t, codersdk.ForkChatStagedFileStateQueued, state(t, queuedChat.ID, queuedFile.ID))
	})

	t.Run("QueuedEdit", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		chat := newChat(t, database.ChatStatusError)
		staged := upload(t, chat.ID)
		queued := insertTestChatQueuedMessage(ctx, t, db, chat.ID, queuedTextContent(t, "queued"), modelConfig.ID)

		text := codersdk.ChatInputPart{Type: codersdk.ChatInputPartTypeText, Text: "queued"}
		require.NoError(t, client.EditChatQueuedMessage(ctx, chat.ID, queued.ID, codersdk.EditChatQueuedMessageRequest{
			Content: []codersdk.ChatInputPart{text, stagedPart(staged.ID)},
		}))
		require.Equal(t, codersdk.ForkChatStagedFileStateQueued, state(t, chat.ID, staged.ID))
		listed, err := client.GetChatMessages(ctx, chat.ID, nil)
		require.NoError(t, err)
		require.Len(t, listed.QueuedMessages, 1)
		require.Len(t, listed.QueuedMessages[0].Content, 2)
		require.Equal(t, codersdk.ChatMessagePartTypeForkStagedFile, listed.QueuedMessages[0].Content[1].Type)

		// Removing the last staged part deletes the file, so it does not
		// return to the composer and a later message cannot attach it.
		require.NoError(t, client.EditChatQueuedMessage(ctx, chat.ID, queued.ID, codersdk.EditChatQueuedMessageRequest{
			Content: []codersdk.ChatInputPart{text},
		}))
		files, err := client.ForkChatStagedFiles(ctx, chat.ID)
		require.NoError(t, err)
		require.Empty(t, files)
		_, err = client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{
			Content: []codersdk.ChatInputPart{text, stagedPart(staged.ID)},
		})
		requireSDKError(t, err, http.StatusBadRequest)
	})

	// A late retry of an upload that a queue edit removed must not store the
	// file again. Discarding the whole queued message is another path: it
	// returns the files to the composer and leaves their uploads alone.
	t.Run("QueuedEditRetiresUploadIDs", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		chat := newChat(t, database.ChatStatusError)
		data := []byte("synthetic staged bytes\x00\xff")
		upload := func(uploadID uuid.UUID) (codersdk.ForkChatStagedFile, error) {
			return client.UploadForkChatStagedFileWithID(ctx, chat.ID, uploadID, "application/x-tar", "logs.tar", int64(len(data)), bytes.NewReader(data))
		}
		keptUpload, removedUpload := uuid.New(), uuid.New()
		kept, err := upload(keptUpload)
		require.NoError(t, err)
		removed, err := upload(removedUpload)
		require.NoError(t, err)
		queued := insertTestChatQueuedMessage(ctx, t, db, chat.ID, queuedTextContent(t, "queued"), modelConfig.ID)
		text := codersdk.ChatInputPart{Type: codersdk.ChatInputPartTypeText, Text: "queued"}
		require.NoError(t, client.EditChatQueuedMessage(ctx, chat.ID, queued.ID, codersdk.EditChatQueuedMessageRequest{
			Content: []codersdk.ChatInputPart{text, stagedPart(kept.ID), stagedPart(removed.ID)},
		}))
		require.NoError(t, client.EditChatQueuedMessage(ctx, chat.ID, queued.ID, codersdk.EditChatQueuedMessageRequest{
			Content: []codersdk.ChatInputPart{text, stagedPart(kept.ID)},
		}))
		listIDs := func() []uuid.UUID {
			files, err := client.ForkChatStagedFiles(ctx, chat.ID)
			require.NoError(t, err)
			ids := make([]uuid.UUID, 0, len(files))
			for _, file := range files {
				ids = append(ids, file.ID)
			}
			return ids
		}

		_, err = upload(removedUpload)
		require.Equal(t, "The upload was canceled.", requireSDKError(t, err, http.StatusConflict).Message)
		require.Equal(t, []uuid.UUID{kept.ID}, listIDs(), "the replay stores no new file")
		retry, err := upload(keptUpload)
		require.NoError(t, err)
		require.Equal(t, kept.ID, retry.ID, "a retry of a kept upload finds the kept file")
		require.Equal(t, codersdk.ForkChatStagedFileStateQueued, retry.State)

		res, err := client.Request(ctx, http.MethodDelete, fmt.Sprintf("/api/v2/chats/%s/queue/%d", chat.ID, queued.ID), nil)
		require.NoError(t, err)
		defer res.Body.Close()
		require.Equal(t, http.StatusNoContent, res.StatusCode)
		require.Equal(t, codersdk.ForkChatStagedFileStateStaged, state(t, chat.ID, kept.ID))
		retry, err = upload(keptUpload)
		require.NoError(t, err)
		require.Equal(t, kept.ID, retry.ID, "a discard does not cancel the upload")
		require.Equal(t, []uuid.UUID{kept.ID}, listIDs())
	})

	// An edit of a sent message keeps the files it still names, takes new
	// ones and retires the uploads of the files it drops.
	t.Run("HistoryEdit", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		chat := newChat(t, database.ChatStatusWaiting)
		data := []byte("synthetic staged bytes\x00\xff")
		upload := func(uploadID uuid.UUID) (codersdk.ForkChatStagedFile, error) {
			return client.UploadForkChatStagedFileWithID(ctx, chat.ID, uploadID, "application/x-tar", "logs.tar", int64(len(data)), bytes.NewReader(data))
		}
		keptUpload, removedUpload := uuid.New(), uuid.New()
		kept, err := upload(keptUpload)
		require.NoError(t, err)
		removed, err := upload(removedUpload)
		require.NoError(t, err)
		text := codersdk.ChatInputPart{Type: codersdk.ChatInputPartTypeText, Text: "hello"}
		sent, err := client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{Content: []codersdk.ChatInputPart{
			text, stagedPart(kept.ID), stagedPart(removed.ID),
		}})
		require.NoError(t, err)
		require.NotNil(t, sent.Message)
		added, err := upload(uuid.New())
		require.NoError(t, err)

		edited, err := client.EditChatMessage(ctx, chat.ID, sent.Message.ID, codersdk.EditChatMessageRequest{Content: []codersdk.ChatInputPart{
			text, stagedPart(added.ID), stagedPart(kept.ID),
		}})
		require.NoError(t, err)
		var held []uuid.UUID
		for _, part := range edited.Message.Content {
			if part.Type == codersdk.ChatMessagePartTypeForkStagedFile {
				held = append(held, part.FileID.UUID)
			}
		}
		require.Equal(t, []uuid.UUID{added.ID, kept.ID}, held)

		files, err := client.ForkChatStagedFiles(ctx, chat.ID)
		require.NoError(t, err)
		states := map[uuid.UUID]codersdk.ForkChatStagedFileState{}
		for _, file := range files {
			states[file.ID] = file.State
		}
		require.Equal(t, map[uuid.UUID]codersdk.ForkChatStagedFileState{
			kept.ID:  codersdk.ForkChatStagedFileStatePending,
			added.ID: codersdk.ForkChatStagedFileStatePending,
		}, states)

		_, err = upload(removedUpload)
		require.Equal(t, "The upload was canceled.", requireSDKError(t, err, http.StatusConflict).Message)
		retry, err := upload(keptUpload)
		require.NoError(t, err)
		require.Equal(t, kept.ID, retry.ID, "a retry of a kept upload finds the kept file")
		files, err = client.ForkChatStagedFiles(ctx, chat.ID)
		require.NoError(t, err)
		require.Len(t, files, 2)
	})
}

func TestForkStagedFilePartsDisabled(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	client, db := newChatClientWithDatabase(t, withChatWorkerDisabled)
	user := coderdtest.CreateFirstUser(t, client.Client)
	modelConfig := createChatModel(t, client)
	newChat := func(status database.ChatStatus) database.Chat {
		return dbgen.Chat(t, db, database.Chat{
			OrganizationID: user.OrganizationID, OwnerID: user.UserID,
			LastModelConfigID: modelConfig.ID, Status: status,
		})
	}
	chat := newChat(database.ChatStatusWaiting)

	// Files staged while the experiment was on.
	sysCtx := dbauthz.AsSystemRestricted(ctx)
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	stage := func(chatID uuid.UUID) uuid.UUID {
		data := []byte{0x00, 0xff}
		file, err := fdb.InsertChatStagedFile(sysCtx, forkdb.InsertChatStagedFileParams{
			ID: uuid.New(), Name: "blob.bin", MediaType: "application/octet-stream",
			SizeBytes: int64(len(data)), RetentionSeconds: 3600, ChatID: chatID,
		})
		require.NoError(t, err)
		_, err = fdb.InsertChatStagedFileChunk(sysCtx, forkdb.InsertChatStagedFileChunkParams{Data: data, StagedFileID: file.ID, ChatID: chatID})
		require.NoError(t, err)
		sum := sha256.Sum256(data)
		_, err = fdb.FinishChatStagedFileUpload(sysCtx, forkdb.FinishChatStagedFileUploadParams{Sha256: sum[:], ID: file.ID, ChatID: chatID})
		require.NoError(t, err)
		return file.ID
	}
	get := func(chatID, id uuid.UUID) forkdb.ChatStagedFile {
		row, err := fdb.GetChatStagedFile(sysCtx, forkdb.GetChatStagedFileParams{ID: id, ChatID: chatID})
		require.NoError(t, err)
		return row
	}
	stagedPart := func(id uuid.UUID) codersdk.ChatInputPart {
		return codersdk.ChatInputPart{Type: codersdk.ChatInputPartTypeForkStagedFile, FileID: id}
	}
	const disabled = "Staged attachments are disabled."

	// A staged file cannot be sent once the experiment is off.
	fileID := stage(chat.ID)
	_, err = client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{Content: []codersdk.ChatInputPart{stagedPart(fileID)}})
	require.Equal(t, disabled, requireSDKError(t, err, http.StatusBadRequest).Message)
	require.Equal(t, "staged", get(chat.ID, fileID).State)

	// The flag check comes before the staged file lookup, so an unknown
	// file gets the same answer.
	_, err = client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{Content: []codersdk.ChatInputPart{stagedPart(uuid.New())}})
	require.Equal(t, disabled, requireSDKError(t, err, http.StatusBadRequest).Message)

	// The API accepts part types trimmed and in any case; so does the check.
	for _, id := range []uuid.UUID{fileID, uuid.New()} {
		_, err = client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{Content: []codersdk.ChatInputPart{
			{Type: " Fork-Staged-FILE\t", FileID: id},
		}})
		require.Equal(t, disabled, requireSDKError(t, err, http.StatusBadRequest).Message)
	}
	require.Equal(t, "staged", get(chat.ID, fileID).State)

	// A message queued while the experiment was on keeps working after it
	// is turned off.
	queuedChat := newChat(database.ChatStatusError)
	queue := func(id uuid.UUID) database.ChatQueuedMessage {
		content, err := json.Marshal([]codersdk.ChatMessagePart{
			codersdk.ChatMessageText("queued"), codersdk.ChatMessageForkStagedFile(id, "blob.bin"),
		})
		require.NoError(t, err)
		queued := insertTestChatQueuedMessage(ctx, t, db, queuedChat.ID, content, modelConfig.ID)
		pinned, err := fdb.QueueChatStagedFiles(sysCtx, forkdb.QueueChatStagedFilesParams{
			QueuedMessageID: queued.ID, ChatID: queuedChat.ID, Ids: []uuid.UUID{id},
		})
		require.NoError(t, err)
		require.Len(t, pinned, 1)
		return queued
	}
	text := codersdk.ChatInputPart{Type: codersdk.ChatInputPartTypeText, Text: "queued"}
	queuedFile := stage(queuedChat.ID)
	queued := queue(queuedFile)

	// An edit that keeps the staged part is refused and the file stays.
	err = client.EditChatQueuedMessage(ctx, queuedChat.ID, queued.ID, codersdk.EditChatQueuedMessageRequest{
		Content: []codersdk.ChatInputPart{text, stagedPart(queuedFile)},
	})
	require.Equal(t, disabled, requireSDKError(t, err, http.StatusBadRequest).Message)
	err = client.EditChatQueuedMessage(ctx, queuedChat.ID, queued.ID, codersdk.EditChatQueuedMessageRequest{
		Content: []codersdk.ChatInputPart{text, {Type: "FORK-STAGED-FILE ", FileID: queuedFile}},
	})
	require.Equal(t, disabled, requireSDKError(t, err, http.StatusBadRequest).Message)
	require.Equal(t, "queued", get(queuedChat.ID, queuedFile).State)

	// A client without the experiment cannot see the file, so an edit
	// that drops it is refused and the message, file and bytes stay.
	err = client.EditChatQueuedMessage(ctx, queuedChat.ID, queued.ID, codersdk.EditChatQueuedMessageRequest{
		Content: []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: "edited"}},
	})
	const disabledEdit = "This message holds staged attachments and cannot be edited while they are disabled."
	require.Equal(t, disabledEdit, requireSDKError(t, err, http.StatusConflict).Message)
	require.Equal(t, "queued", get(queuedChat.ID, queuedFile).State)
	chunk, err := fdb.GetChatStagedFileChunk(sysCtx, forkdb.GetChatStagedFileChunkParams{StagedFileID: queuedFile, ChatID: queuedChat.ID})
	require.NoError(t, err)
	require.Equal(t, []byte{0x00, 0xff}, chunk)
	messages, err := client.GetChatMessages(ctx, queuedChat.ID, nil)
	require.NoError(t, err)
	require.Len(t, messages.QueuedMessages, 1)
	require.Equal(t, queued.ID, messages.QueuedMessages[0].ID)
	require.Len(t, messages.QueuedMessages[0].Content, 2)
	require.Equal(t, "queued", messages.QueuedMessages[0].Content[0].Text)
	require.Equal(t, uuid.NullUUID{UUID: queuedFile, Valid: true}, messages.QueuedMessages[0].Content[1].FileID)

	// Marking the edit needs no content, so it still works.
	editing := true
	require.NoError(t, client.EditChatQueuedMessage(ctx, queuedChat.ID, queued.ID, codersdk.EditChatQueuedMessageRequest{Editing: &editing}))
	editing = false
	require.NoError(t, client.EditChatQueuedMessage(ctx, queuedChat.ID, queued.ID, codersdk.EditChatQueuedMessageRequest{Editing: &editing}))

	// A promotion moves the refused message's file to its message and
	// leaves it pending.
	res, err := client.Request(ctx, http.MethodPost,
		fmt.Sprintf("/api/v2/chats/%s/queue/%d/promote", queuedChat.ID, queued.ID), nil)
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, http.StatusAccepted, res.StatusCode)
	file := get(queuedChat.ID, queuedFile)
	require.Equal(t, "pending", file.State)
	require.True(t, file.MessageID.Valid)
	require.False(t, file.QueuedMessageID.Valid)

	// The same holds for an edit of the sent message.
	before, err := client.GetChatMessages(ctx, queuedChat.ID, nil)
	require.NoError(t, err)
	var holder *codersdk.ChatMessage
	for i := range before.Messages {
		if before.Messages[i].ID == file.MessageID.Int64 {
			holder = &before.Messages[i]
		}
	}
	require.NotNil(t, holder)
	_, err = client.EditChatMessage(ctx, queuedChat.ID, holder.ID, codersdk.EditChatMessageRequest{
		Content: []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: "edited"}},
	})
	require.Equal(t, disabledEdit, requireSDKError(t, err, http.StatusConflict).Message)
	require.Equal(t, "pending", get(queuedChat.ID, queuedFile).State)
	after, err := client.GetChatMessages(ctx, queuedChat.ID, nil)
	require.NoError(t, err)
	require.Equal(t, before.Messages, after.Messages)
}
