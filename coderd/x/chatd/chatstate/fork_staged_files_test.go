package chatstate_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

type stagedChatFixture struct {
	*testFixture
	ctx    context.Context
	sqlDB  *sql.DB
	fdb    forkdb.Store
	chatID uuid.UUID
	m      *chatstate.ChatMachine
}

func newStagedChatFixture(t *testing.T, state chatstate.ExecutionState) stagedChatFixture {
	t.Helper()
	f, sqlDB := newDescendantQuestionFixture(t)
	fdb, err := forkdb.From(f.DB)
	require.NoError(t, err)
	seeded := seedState(t, f, state)
	return stagedChatFixture{
		testFixture: f,
		ctx:         testutil.Context(t, testutil.WaitLong),
		sqlDB:       sqlDB,
		fdb:         fdb,
		chatID:      seeded.chatID,
		m:           chatstate.NewChatMachine(f.DB, f.Pub, seeded.chatID),
	}
}

var stagedTestBytes = []byte{0x00, 0xff, 0x80, 0x0a}

// startUpload stores a staged file that stays uploading.
func (f stagedChatFixture) startUpload(t *testing.T) uuid.UUID {
	t.Helper()
	file, err := f.fdb.InsertChatStagedFile(f.ctx, forkdb.InsertChatStagedFileParams{
		ID: uuid.New(), Name: "blob.bin", MediaType: "application/octet-stream",
		SizeBytes: int64(len(stagedTestBytes)), RetentionSeconds: 3600, ChatID: f.chatID,
	})
	require.NoError(t, err)
	return file.ID
}

// upload stores a staged file and finishes it.
func (f stagedChatFixture) upload(t *testing.T) uuid.UUID {
	t.Helper()
	data := stagedTestBytes
	id := f.startUpload(t)
	_, err := f.fdb.InsertChatStagedFileChunk(f.ctx, forkdb.InsertChatStagedFileChunkParams{
		Data: data, StagedFileID: id, ChatID: f.chatID,
	})
	require.NoError(t, err)
	sum := sha256.Sum256(data)
	_, err = f.fdb.FinishChatStagedFileUpload(f.ctx, forkdb.FinishChatStagedFileUploadParams{
		Sha256: sum[:], ID: id, ChatID: f.chatID,
	})
	require.NoError(t, err)
	return id
}

func (f stagedChatFixture) get(t *testing.T, id uuid.UUID) forkdb.ChatStagedFile {
	t.Helper()
	file, err := f.fdb.GetChatStagedFile(f.ctx, forkdb.GetChatStagedFileParams{ID: id, ChatID: f.chatID})
	require.NoError(t, err)
	return file
}

func (f stagedChatFixture) listIDs(t *testing.T) []uuid.UUID {
	t.Helper()
	files, err := f.fdb.ListChatStagedFiles(f.ctx, f.chatID)
	require.NoError(t, err)
	ids := make([]uuid.UUID, 0, len(files))
	for _, file := range files {
		ids = append(ids, file.ID)
	}
	return ids
}

func (f stagedChatFixture) workspace(t *testing.T) uuid.UUID {
	t.Helper()
	tv := dbgen.TemplateVersion(t, f.DB, database.TemplateVersion{
		OrganizationID: f.Org.ID,
		CreatedBy:      f.User.ID,
	})
	tmpl := dbgen.Template(t, f.DB, database.Template{
		OrganizationID:  f.Org.ID,
		ActiveVersionID: tv.ID,
		CreatedBy:       f.User.ID,
	})
	return dbgen.Workspace(t, f.DB, database.WorkspaceTable{
		OwnerID:        f.User.ID,
		OrganizationID: f.Org.ID,
		TemplateID:     tmpl.ID,
	}).ID
}

func (f stagedChatFixture) bind(t *testing.T, workspaceID uuid.UUID) {
	t.Helper()
	_, err := f.DB.UpdateChatWorkspaceBinding(f.ctx, database.UpdateChatWorkspaceBindingParams{
		ID: f.chatID, WorkspaceID: uuid.NullUUID{UUID: workspaceID, Valid: true},
	})
	require.NoError(t, err)
}

func (f stagedChatFixture) send(t *testing.T, behavior chatstate.BusyBehavior, ids ...uuid.UUID) (chatstate.SendMessageResult, error) {
	t.Helper()
	msg := userTextMessage("see attached", f.User.ID, f.Model.ID)
	msg.Content = stagedContent(t, "see attached", ids)
	msg.ForkStagedFileIDs = ids
	var res chatstate.SendMessageResult
	_, err := f.m.Update(f.ctx, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error {
		var err error
		res, err = tx.SendMessage(chatstate.SendMessageInput{
			Message:      msg,
			BusyBehavior: behavior,
			MaxQueueSize: codersdk.DefaultChatMaxQueuedMessagesPerChat,
		})
		return err
	})
	return res, err
}

func (f stagedChatFixture) finishTurn(t *testing.T) chatstate.FinishTurnResult {
	t.Helper()
	var res chatstate.FinishTurnResult
	_, err := f.m.Update(f.ctx, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error {
		var err error
		res, err = tx.FinishTurn(chatstate.FinishTurnInput{})
		return err
	})
	require.NoError(t, err)
	return res
}

func (f stagedChatFixture) editQueued(t *testing.T, queuedID int64, ids ...uuid.UUID) error {
	t.Helper()
	content := stagedContent(t, "edited", ids).RawMessage
	_, err := f.m.Update(f.ctx, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error {
		_, err := tx.EditQueuedMessage(chatstate.EditQueuedMessageInput{
			QueuedMessageID:   queuedID,
			Content:           content,
			ForkStagedFileIDs: ids,
		})
		return err
	})
	return err
}

func (f stagedChatFixture) edit(t *testing.T, messageID int64, disabled bool, ids ...uuid.UUID) (chatstate.EditMessageResult, error) {
	t.Helper()
	var res chatstate.EditMessageResult
	_, err := f.m.Update(f.ctx, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error {
		var err error
		res, err = tx.EditMessage(chatstate.EditMessageInput{
			MessageID:               messageID,
			CreatedBy:               f.User.ID,
			Content:                 stagedContent(t, "edited", ids),
			ForkStagedFileIDs:       ids,
			ForkStagedFilesDisabled: disabled,
		})
		return err
	})
	return res, err
}

// deliver records a delivery of the oldest deliverable file of the chat,
// as the deliverer does once it copied the file.
func (f stagedChatFixture) deliver(t *testing.T, workspaceID uuid.UUID, path string) uuid.UUID {
	t.Helper()
	attempt := uuid.New()
	file, err := f.fdb.ClaimChatStagedFile(f.ctx, forkdb.ClaimChatStagedFileParams{AttemptID: attempt, LeaseSeconds: 60, ChatID: f.chatID})
	require.NoError(t, err)
	_, err = f.fdb.PublishChatStagedFileDelivery(f.ctx, forkdb.PublishChatStagedFileDeliveryParams{
		WorkspaceID: workspaceID, AgentID: uuid.New(), Path: path, ID: file.ID, ChatID: f.chatID, AttemptID: attempt,
	})
	require.NoError(t, err)
	return file.ID
}

// deliverWithNotice records a delivery as deliver does and appends the
// message from Coder that gives the path, as the deliverer does.
func (f stagedChatFixture) deliverWithNotice(t *testing.T, workspaceID uuid.UUID, path string) pqtype.NullRawMessage {
	t.Helper()
	f.deliver(t, workspaceID, path)
	content, err := chatprompt.ForkStagedFileDeliveryContent(workspaceID, path, "blob.bin", int64(len(stagedTestBytes)), "application/octet-stream")
	require.NoError(t, err)
	_, err = f.m.Update(f.ctx, func(tx *chatstate.Tx, _ database.Store, snapshot *chatstate.ChatSnapshot) error {
		return tx.ForkAppendCoderMessage(snapshot, chatstate.Message{
			Role:           database.ChatMessageRoleUser,
			Content:        content,
			Visibility:     database.ChatMessageVisibilityBoth,
			ModelConfigID:  uuid.NullUUID{UUID: f.Model.ID, Valid: true},
			ContentVersion: chatprompt.CurrentContentVersion,
		})
	})
	require.NoError(t, err)
	return content
}

// liveCopies counts the messages in the active history with content.
func (f stagedChatFixture) liveCopies(t *testing.T, content pqtype.NullRawMessage) int {
	t.Helper()
	messages, err := f.DB.GetChatMessagesByChatID(f.ctx, database.GetChatMessagesByChatIDParams{ChatID: f.chatID})
	require.NoError(t, err)
	count := 0
	var want any
	require.NoError(t, json.Unmarshal(content.RawMessage, &want))
	for _, m := range messages {
		var got any
		if m.Deleted || json.Unmarshal(m.Content.RawMessage, &got) != nil {
			continue
		}
		if reflect.DeepEqual(want, got) {
			count++
		}
	}
	return count
}

func (f stagedChatFixture) queued(t *testing.T, ids ...uuid.UUID) int64 {
	t.Helper()
	res, err := f.send(t, chatstate.BusyBehaviorQueue, ids...)
	require.NoError(t, err)
	require.NotNil(t, res.QueuedMessage)
	return res.QueuedMessage.ID
}

// stagedContent is the stored content of a message with text and one
// staged part per file, as the API builds it.
func stagedContent(t *testing.T, text string, ids []uuid.UUID) pqtype.NullRawMessage {
	t.Helper()
	parts := []codersdk.ChatMessagePart{codersdk.ChatMessageText(text)}
	for _, id := range ids {
		parts = append(parts, codersdk.ChatMessageForkStagedFile(id, "blob.bin"))
	}
	raw, err := chatprompt.MarshalParts(parts)
	require.NoError(t, err)
	return raw
}

// stagedCallStore counts the staged file queries that run through it.
type stagedCallStore struct {
	database.Store
	calls *atomic.Int64
}

func (s stagedCallStore) InTx(fn func(database.Store) error, opts *database.TxOptions) error {
	return s.Store.InTx(func(tx database.Store) error {
		return fn(stagedCallStore{Store: tx, calls: s.calls})
	}, opts)
}

func (s stagedCallStore) ForkUnwrap() database.Store { return s.Store }

func (s stagedCallStore) ForkWrap(inner forkdb.Store) forkdb.Store {
	return stagedCallForkStore{Store: inner, calls: s.calls}
}

type stagedCallForkStore struct {
	forkdb.Store
	calls *atomic.Int64
}

func (s stagedCallForkStore) QueueChatStagedFiles(ctx context.Context, arg forkdb.QueueChatStagedFilesParams) ([]uuid.UUID, error) {
	s.calls.Add(1)
	return s.Store.QueueChatStagedFiles(ctx, arg)
}

func (s stagedCallForkStore) CancelChatStagedFileUploadsRemovedFromQueuedMessage(ctx context.Context, arg forkdb.CancelChatStagedFileUploadsRemovedFromQueuedMessageParams) (int64, error) {
	s.calls.Add(1)
	return s.Store.CancelChatStagedFileUploadsRemovedFromQueuedMessage(ctx, arg)
}

func (s stagedCallForkStore) DeleteChatStagedFilesRemovedFromQueuedMessage(ctx context.Context, arg forkdb.DeleteChatStagedFilesRemovedFromQueuedMessageParams) (int64, error) {
	s.calls.Add(1)
	return s.Store.DeleteChatStagedFilesRemovedFromQueuedMessage(ctx, arg)
}

func (s stagedCallForkStore) PromoteQueuedChatStagedFiles(ctx context.Context, arg forkdb.PromoteQueuedChatStagedFilesParams) ([]uuid.UUID, error) {
	s.calls.Add(1)
	return s.Store.PromoteQueuedChatStagedFiles(ctx, arg)
}

func (s stagedCallForkStore) SubmitChatStagedFiles(ctx context.Context, arg forkdb.SubmitChatStagedFilesParams) ([]uuid.UUID, error) {
	s.calls.Add(1)
	return s.Store.SubmitChatStagedFiles(ctx, arg)
}

func (s stagedCallForkStore) CancelChatStagedFileUploadsRemovedFromMessage(ctx context.Context, arg forkdb.CancelChatStagedFileUploadsRemovedFromMessageParams) (int64, error) {
	s.calls.Add(1)
	return s.Store.CancelChatStagedFileUploadsRemovedFromMessage(ctx, arg)
}

func (s stagedCallForkStore) DeleteChatStagedFilesRemovedFromMessage(ctx context.Context, arg forkdb.DeleteChatStagedFilesRemovedFromMessageParams) (int64, error) {
	s.calls.Add(1)
	return s.Store.DeleteChatStagedFilesRemovedFromMessage(ctx, arg)
}

func (s stagedCallForkStore) MoveChatStagedFilesToMessage(ctx context.Context, arg forkdb.MoveChatStagedFilesToMessageParams) ([]forkdb.ChatStagedFile, error) {
	s.calls.Add(1)
	return s.Store.MoveChatStagedFilesToMessage(ctx, arg)
}

// An ordinary message runs no staged file query when it is queued, edited
// or promoted.
func TestForkStagedFilesOrdinaryMessagesSkipStagedQueries(t *testing.T) {
	t.Parallel()
	f := newStagedChatFixture(t, chatstate.StateR0)
	var calls atomic.Int64
	f.m = chatstate.NewChatMachine(stagedCallStore{Store: f.DB, calls: &calls}, f.Pub, f.chatID)

	queuedID := f.queued(t)
	require.NoError(t, f.editQueued(t, queuedID))
	res := f.finishTurn(t)
	require.Len(t, res.PromotedMessages, 1)
	f.finishTurn(t)
	_, err := f.edit(t, res.PromotedMessages[0].ID, true)
	require.NoError(t, err)
	require.Zero(t, calls.Load())

	f.queued(t, f.upload(t))
	require.NotZero(t, calls.Load())
}

func TestForkStagedFilesDirectSendSubmits(t *testing.T) {
	t.Parallel()
	f := newStagedChatFixture(t, chatstate.StateW)
	ws := f.workspace(t)
	f.bind(t, ws)
	id := f.upload(t)

	res, err := f.send(t, chatstate.BusyBehaviorQueue, id)
	require.NoError(t, err)
	require.Len(t, res.InsertedMessages, 1)

	file := f.get(t, id)
	require.Equal(t, "pending", file.State)
	require.Equal(t, sql.NullInt64{Int64: res.InsertedMessages[0].ID, Valid: true}, file.MessageID)
	require.Equal(t, uuid.NullUUID{UUID: ws, Valid: true}, file.TargetWorkspaceID)
}

func TestForkStagedFilesQueuedSendPromotes(t *testing.T) {
	t.Parallel()
	f := newStagedChatFixture(t, chatstate.StateR0)
	wsA := f.workspace(t)
	wsB := f.workspace(t)
	f.bind(t, wsA)
	id := f.upload(t)

	queuedID := f.queued(t, id)
	file := f.get(t, id)
	require.Equal(t, "queued", file.State)
	require.Equal(t, sql.NullInt64{Int64: queuedID, Valid: true}, file.QueuedMessageID)
	require.False(t, file.MessageID.Valid)

	// A binding change while queued keeps the pin from queue time.
	f.bind(t, wsB)
	res := f.finishTurn(t)
	require.Len(t, res.PromotedMessages, 1)

	file = f.get(t, id)
	require.Equal(t, "pending", file.State)
	require.Equal(t, sql.NullInt64{Int64: res.PromotedMessages[0].ID, Valid: true}, file.MessageID)
	require.False(t, file.QueuedMessageID.Valid)
	require.Equal(t, uuid.NullUUID{UUID: wsA, Valid: true}, file.TargetWorkspaceID)
}

func TestForkStagedFilesUnboundQueuedTakesFirstBinding(t *testing.T) {
	t.Parallel()
	f := newStagedChatFixture(t, chatstate.StateR0)
	id := f.upload(t)
	f.queued(t, id)
	require.False(t, f.get(t, id).TargetWorkspaceID.Valid)

	wsA := f.workspace(t)
	wsB := f.workspace(t)
	f.bind(t, wsA)
	f.bind(t, wsB)
	res := f.finishTurn(t)
	require.Len(t, res.PromotedMessages, 1)

	file := f.get(t, id)
	require.Equal(t, "pending", file.State)
	require.Equal(t, uuid.NullUUID{UUID: wsA, Valid: true}, file.TargetWorkspaceID)
}

func TestForkStagedFilesQueuedEdit(t *testing.T) {
	t.Parallel()
	f := newStagedChatFixture(t, chatstate.StateR0)
	ws := f.workspace(t)
	f.bind(t, ws)
	kept := f.upload(t)
	removed := f.upload(t)
	queuedID := f.queued(t, kept, removed)

	// Keep one file, remove the other.
	require.NoError(t, f.editQueued(t, queuedID, kept))
	file := f.get(t, kept)
	require.Equal(t, "queued", file.State)
	require.Equal(t, uuid.NullUUID{UUID: ws, Valid: true}, file.TargetWorkspaceID)
	require.Equal(t, []uuid.UUID{kept}, f.listIDs(t), "a removed file is gone")

	// Remove the last file. It does not return to the composer, so a later
	// message cannot attach it.
	require.NoError(t, f.editQueued(t, queuedID))
	require.Empty(t, f.listIDs(t))
	_, err := f.send(t, chatstate.BusyBehaviorQueue, kept)
	require.ErrorIs(t, err, chatstate.ErrStagedFilesUnavailable)

	// A promotion of the edited message submits nothing.
	res := f.finishTurn(t)
	require.Len(t, res.PromotedMessages, 1)
	require.Empty(t, f.listIDs(t))
}

// While the experiment is off, a content edit of a message that holds
// staged files is refused before it changes anything.
func TestForkStagedFilesQueuedEditDisabled(t *testing.T) {
	t.Parallel()
	f := newStagedChatFixture(t, chatstate.StateR0)
	id := f.upload(t)
	queuedID := f.queued(t, id)
	queuedRow := func() database.ChatQueuedMessage {
		row, err := f.DB.GetChatQueuedMessageByID(f.ctx, database.GetChatQueuedMessageByIDParams{ID: queuedID, ChatID: f.chatID})
		require.NoError(t, err)
		return row
	}
	before := queuedRow()

	content := stagedContent(t, "edited", nil).RawMessage
	_, err := f.m.Update(f.ctx, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error {
		_, err := tx.EditQueuedMessage(chatstate.EditQueuedMessageInput{
			QueuedMessageID:         queuedID,
			Content:                 content,
			ForkStagedFilesDisabled: true,
		})
		return err
	})
	require.ErrorIs(t, err, chatstate.ErrStagedFilesDisabled)
	require.Equal(t, "queued", f.get(t, id).State)
	require.Equal(t, before, queuedRow())
}

// An edit of a sent message keeps the staged files that the new content
// holds and removes the others. A kept delivered file keeps its location,
// and its path reaches the model again after the replacement.
func TestForkStagedFilesHistoryEdit(t *testing.T) {
	t.Parallel()
	f := newStagedChatFixture(t, chatstate.StateW)
	ws := f.workspace(t)
	f.bind(t, ws)
	kept := f.upload(t)
	removed := f.upload(t)
	sent, err := f.send(t, chatstate.BusyBehaviorQueue, kept, removed)
	require.NoError(t, err)
	messageID := sent.InsertedMessages[0].ID
	f.finishTurn(t)
	require.Equal(t, kept, f.deliver(t, ws, "/home/coder/blob.bin"))
	added := f.upload(t)

	res, err := f.edit(t, messageID, false, kept, added)
	require.NoError(t, err)
	replacement := sql.NullInt64{Int64: res.ReplacementMessage.ID, Valid: true}
	require.ElementsMatch(t, []uuid.UUID{kept, added}, f.listIDs(t), "a removed file is gone")

	file := f.get(t, kept)
	require.Equal(t, "delivered", file.State)
	require.Equal(t, replacement, file.MessageID)
	require.Equal(t, uuid.NullUUID{UUID: ws, Valid: true}, file.TargetWorkspaceID)
	require.Equal(t, "/home/coder/blob.bin", file.DeliveredPath)
	file = f.get(t, added)
	require.Equal(t, "pending", file.State)
	require.Equal(t, replacement, file.MessageID)
	require.Equal(t, uuid.NullUUID{UUID: ws, Valid: true}, file.TargetWorkspaceID)

	// The edit discarded the message that gave the path, so a new one
	// follows the replacement in the same turn.
	require.Len(t, res.SuffixMessages, 1)
	reference := res.SuffixMessages[0]
	require.Greater(t, reference.ID, res.ReplacementMessage.ID)
	require.Equal(t, database.ChatMessageRoleUser, reference.Role)
	require.False(t, reference.CreatedBy.Valid)
	want, err := chatprompt.ForkStagedFileDeliveryContent(ws, "/home/coder/blob.bin", "blob.bin", int64(len(stagedTestBytes)), "application/octet-stream")
	require.NoError(t, err)
	require.JSONEq(t, string(want.RawMessage), string(reference.Content.RawMessage))
	chat, err := f.DB.GetChatByID(f.ctx, f.chatID)
	require.NoError(t, err)
	require.Equal(t, database.ChatStatusRunning, chat.Status)

	// An edit that drops every file removes them all.
	f.finishTurn(t)
	_, err = f.edit(t, res.ReplacementMessage.ID, false)
	require.NoError(t, err)
	require.Empty(t, f.listIDs(t))
}

// A file of another message cannot be kept by an edit.
func TestForkStagedFilesHistoryEditTakesNoOtherFile(t *testing.T) {
	t.Parallel()
	f := newStagedChatFixture(t, chatstate.StateW)
	other := f.upload(t)
	_, err := f.send(t, chatstate.BusyBehaviorQueue, other)
	require.NoError(t, err)
	f.finishTurn(t)
	plain, err := f.send(t, chatstate.BusyBehaviorQueue)
	require.NoError(t, err)
	f.finishTurn(t)

	_, err = f.edit(t, plain.InsertedMessages[0].ID, false, other)
	require.ErrorIs(t, err, chatstate.ErrStagedFilesUnavailable)
}

// An edit of a later message keeps exactly one path message for each
// delivered file that an earlier message holds, and none for a file whose
// message the edit discards.
func TestForkStagedFilesHistoryEditKeepsEarlierDeliveries(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) (stagedChatFixture, uuid.UUID) {
		f := newStagedChatFixture(t, chatstate.StateW)
		ws := f.workspace(t)
		f.bind(t, ws)
		return f, ws
	}
	sendTurn := func(t *testing.T, f stagedChatFixture, ids ...uuid.UUID) int64 {
		sent, err := f.send(t, chatstate.BusyBehaviorQueue, ids...)
		require.NoError(t, err)
		f.finishTurn(t)
		return sent.InsertedMessages[0].ID
	}

	t.Run("DeliveredAfterEditedMessage", func(t *testing.T) {
		t.Parallel()
		f, ws := setup(t)
		sendTurn(t, f, f.upload(t))
		later := sendTurn(t, f)
		notice := f.deliverWithNotice(t, ws, "/home/coder/blob.bin")

		res, err := f.edit(t, later, false)
		require.NoError(t, err)
		require.Len(t, res.SuffixMessages, 1)
		require.Greater(t, res.SuffixMessages[0].ID, res.ReplacementMessage.ID)
		require.False(t, res.SuffixMessages[0].CreatedBy.Valid)
		require.Equal(t, 1, f.liveCopies(t, notice))

		// A second edit of the replacement restores it once more.
		f.finishTurn(t)
		_, err = f.edit(t, res.ReplacementMessage.ID, false)
		require.NoError(t, err)
		require.Equal(t, 1, f.liveCopies(t, notice))
	})

	t.Run("DeliveredBeforeEditedMessage", func(t *testing.T) {
		t.Parallel()
		f, ws := setup(t)
		sendTurn(t, f, f.upload(t))
		notice := f.deliverWithNotice(t, ws, "/home/coder/blob.bin")
		later := sendTurn(t, f)

		res, err := f.edit(t, later, false)
		require.NoError(t, err)
		require.Empty(t, res.SuffixMessages)
		require.Equal(t, 1, f.liveCopies(t, notice))
	})

	// The edit selects another model. The restored notice follows the
	// replacement, so it keeps the model that the edit selected.
	t.Run("EditSelectsModel", func(t *testing.T) {
		t.Parallel()
		f, ws := setup(t)
		sendTurn(t, f, f.upload(t))
		later := sendTurn(t, f)
		notice := f.deliverWithNotice(t, ws, "/home/coder/blob.bin")
		selected := dbgen.ChatModelConfig(t, f.DB, database.ChatModelConfig{OrganizationID: f.Org.ID})

		var res chatstate.EditMessageResult
		_, err := f.m.Update(f.ctx, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error {
			var err error
			res, err = tx.EditMessage(chatstate.EditMessageInput{
				MessageID:             later,
				CreatedBy:             f.User.ID,
				Content:               stagedContent(t, "edited", nil),
				ModelConfigIDOverride: uuid.NullUUID{UUID: selected.ID, Valid: true},
			})
			return err
		})
		require.NoError(t, err)
		require.Len(t, res.SuffixMessages, 1)
		require.Equal(t, 1, f.liveCopies(t, notice))
		require.Equal(t, selected.ID, res.SuffixMessages[0].ModelConfigID.UUID)
		chat, err := f.DB.GetChatByID(f.ctx, f.chatID)
		require.NoError(t, err)
		require.Equal(t, selected.ID, chat.LastModelConfigID)
	})

	t.Run("OwnerDiscarded", func(t *testing.T) {
		t.Parallel()
		f, ws := setup(t)
		first := sendTurn(t, f)
		sendTurn(t, f, f.upload(t))
		notice := f.deliverWithNotice(t, ws, "/home/coder/blob.bin")

		res, err := f.edit(t, first, false)
		require.NoError(t, err)
		require.Empty(t, res.SuffixMessages)
		require.Zero(t, f.liveCopies(t, notice))
	})

	t.Run("NoticeEdited", func(t *testing.T) {
		t.Parallel()
		f, ws := setup(t)
		sendTurn(t, f, f.upload(t))
		notice := f.deliverWithNotice(t, ws, "/home/coder/blob.bin")
		messages, err := f.DB.GetChatMessagesByChatID(f.ctx, database.GetChatMessagesByChatIDParams{ChatID: f.chatID})
		require.NoError(t, err)
		noticeID := messages[len(messages)-1].ID
		require.JSONEq(t, string(notice.RawMessage), string(messages[len(messages)-1].Content.RawMessage))

		res, err := f.edit(t, noticeID, false)
		require.NoError(t, err)
		require.Empty(t, res.SuffixMessages)
		require.Zero(t, f.liveCopies(t, notice))
	})

	t.Run("KeptByEditedMessage", func(t *testing.T) {
		t.Parallel()
		f, ws := setup(t)
		id := f.upload(t)
		owner := sendTurn(t, f, id)
		notice := f.deliverWithNotice(t, ws, "/home/coder/blob.bin")

		res, err := f.edit(t, owner, false, id)
		require.NoError(t, err)
		require.Len(t, res.SuffixMessages, 1)
		require.Equal(t, 1, f.liveCopies(t, notice))
	})
}

// While the experiment is off, an edit of a sent message that holds
// staged files is refused before it changes anything.
func TestForkStagedFilesHistoryEditDisabled(t *testing.T) {
	t.Parallel()
	f := newStagedChatFixture(t, chatstate.StateW)
	id := f.upload(t)
	sent, err := f.send(t, chatstate.BusyBehaviorQueue, id)
	require.NoError(t, err)
	f.finishTurn(t)
	before := f.get(t, id)

	_, err = f.edit(t, sent.InsertedMessages[0].ID, true)
	require.ErrorIs(t, err, chatstate.ErrStagedFilesDisabled)
	require.Equal(t, before, f.get(t, id))
	msg, err := f.DB.GetChatMessageByID(f.ctx, sent.InsertedMessages[0].ID)
	require.NoError(t, err)
	require.False(t, msg.Deleted)
}

func TestForkStagedFilesQueuedDeleteReleases(t *testing.T) {
	t.Parallel()
	f := newStagedChatFixture(t, chatstate.StateR0)
	f.bind(t, f.workspace(t))
	id := f.upload(t)
	queuedID := f.queued(t, id)

	_, err := f.m.Update(f.ctx, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error {
		_, err := tx.DeleteQueuedMessage(chatstate.DeleteQueuedMessageInput{QueuedMessageID: queuedID})
		return err
	})
	require.NoError(t, err)

	file := f.get(t, id)
	require.Equal(t, "staged", file.State)
	require.False(t, file.QueuedMessageID.Valid)
	require.False(t, file.TargetWorkspaceID.Valid)
}

func TestForkStagedFilesReuseIsUnavailable(t *testing.T) {
	t.Parallel()
	f := newStagedChatFixture(t, chatstate.StateW)
	id := f.upload(t)
	_, err := f.send(t, chatstate.BusyBehaviorQueue, id)
	require.NoError(t, err)

	// The chat is now running, so this send queues.
	_, err = f.send(t, chatstate.BusyBehaviorQueue, id)
	require.ErrorIs(t, err, chatstate.ErrStagedFilesUnavailable)

	// Back to idle, a direct send of the same file also fails.
	f.finishTurn(t)
	_, err = f.send(t, chatstate.BusyBehaviorQueue, id)
	require.ErrorIs(t, err, chatstate.ErrStagedFilesUnavailable)

	messages, err := f.DB.GetChatMessagesByChatID(f.ctx, database.GetChatMessagesByChatIDParams{ChatID: f.chatID})
	require.NoError(t, err)
	var users int
	for _, msg := range messages {
		if msg.Role == database.ChatMessageRoleUser {
			users++
		}
	}
	// The seed message and the first send.
	require.Equal(t, 2, users)
}

func TestForkStagedFilesUploadingIsUnavailable(t *testing.T) {
	t.Parallel()
	for _, state := range []chatstate.ExecutionState{chatstate.StateW, chatstate.StateR0} {
		f := newStagedChatFixture(t, state)
		id := f.startUpload(t)
		_, err := f.send(t, chatstate.BusyBehaviorQueue, id)
		require.ErrorIs(t, err, chatstate.ErrStagedFilesUnavailable, state)
		require.Equal(t, "uploading", f.get(t, id).State)
	}
}

func TestForkStagedFilesRolledBackSendLeavesStaged(t *testing.T) {
	t.Parallel()
	f := newStagedChatFixture(t, chatstate.StateW)
	id := f.upload(t)
	msg := userTextMessage("see attached", f.User.ID, f.Model.ID)
	msg.Content = stagedContent(t, "see attached", []uuid.UUID{id})
	msg.ForkStagedFileIDs = []uuid.UUID{id}
	errAbort := xerrors.New("abort")
	_, err := f.m.Update(f.ctx, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error {
		if _, err := tx.SendMessage(chatstate.SendMessageInput{
			Message:      msg,
			BusyBehavior: chatstate.BusyBehaviorQueue,
			MaxQueueSize: codersdk.DefaultChatMaxQueuedMessagesPerChat,
		}); err != nil {
			return err
		}
		return errAbort
	})
	require.ErrorIs(t, err, errAbort)

	file := f.get(t, id)
	require.Equal(t, "staged", file.State)
	require.False(t, file.MessageID.Valid)

	// The retry succeeds.
	res, err := f.send(t, chatstate.BusyBehaviorQueue, id)
	require.NoError(t, err)
	require.Equal(t, sql.NullInt64{Int64: res.InsertedMessages[0].ID, Valid: true}, f.get(t, id).MessageID)
}

func TestForkStagedFilesExpiredWhileQueued(t *testing.T) {
	t.Parallel()
	f := newStagedChatFixture(t, chatstate.StateR0)
	id := f.upload(t)
	f.queued(t, id)
	_, err := f.sqlDB.ExecContext(f.ctx,
		"UPDATE chat_staged_files SET expires_at = now() - interval '1 second' WHERE id = $1", id)
	require.NoError(t, err)

	res := f.finishTurn(t)
	require.Len(t, res.PromotedMessages, 1)

	file := f.get(t, id)
	require.NotEqual(t, "pending", file.State)
	require.False(t, file.MessageID.Valid)
}
