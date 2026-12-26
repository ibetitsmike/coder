package coderd_test

// This file is fork code: it covers messages with a file that the model
// cannot read, of the fork-chat-stored-files experiment.

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/aibridgedtest"
	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbfake"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// forkLoadedFiles records the chat files whose bytes a query loads at once.
type forkLoadedFiles struct {
	mu  sync.Mutex
	ids []uuid.UUID
}

func (l *forkLoadedFiles) add(ids ...uuid.UUID) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ids = append(l.ids, ids...)
}

func (l *forkLoadedFiles) all() []uuid.UUID {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.ids)
}

type forkLoadedFilesStore struct {
	database.Store
	loaded *forkLoadedFiles
}

func (s forkLoadedFilesStore) ForkUnwrap() database.Store         { return s.Store }
func (forkLoadedFilesStore) ForkWrap(s forkdb.Store) forkdb.Store { return s }

func (s forkLoadedFilesStore) GetChatFileByID(ctx context.Context, id uuid.UUID) (database.ChatFile, error) {
	s.loaded.add(id)
	return s.Store.GetChatFileByID(ctx, id)
}

func (s forkLoadedFilesStore) GetChatFilesByIDs(ctx context.Context, ids []uuid.UUID) ([]database.ChatFile, error) {
	s.loaded.add(ids...)
	return s.Store.GetChatFilesByIDs(ctx, ids)
}

func (s forkLoadedFilesStore) GetChatFileDataPrefixesByIDs(ctx context.Context, arg database.GetChatFileDataPrefixesByIDsParams) ([]database.GetChatFileDataPrefixesByIDsRow, error) {
	s.loaded.add(arg.IDs...)
	return s.Store.GetChatFileDataPrefixesByIDs(ctx, arg)
}

// forkStoredFileModel records the requests to the model, and apart from them
// those for titles and labels. It calls bash once for each command, and waits
// for hold when it is set.
type forkStoredFileModel struct {
	mu      sync.Mutex
	turns   []string
	labels  []string
	command string
	hold    chan struct{}
}

func (m *forkStoredFileModel) set(command string, hold chan struct{}) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.command, m.hold = command, hold
}

func (m *forkStoredFileModel) recorded() (turns, labels []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.turns), slices.Clone(m.labels)
}

func (m *forkStoredFileModel) handle(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
	m.mu.Lock()
	if !req.Stream {
		m.labels = append(m.labels, string(req.RawBody))
		m.mu.Unlock()
		return chattest.OpenAINonStreamingResponse(`{"title": "files"}`)
	}
	m.turns = append(m.turns, string(req.RawBody))
	command, hold := m.command, m.hold
	m.command, m.hold = "", nil
	m.mu.Unlock()
	if hold != nil {
		<-hold
	}
	if command != "" {
		args, _ := json.Marshal(map[string]string{"command": command, "description": "Save the file"})
		return chattest.OpenAIStreamingResponse(chattest.OpenAIToolCallChunk("bash", string(args)))
	}
	return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
}

// TestForkChatStoredFileMessages sends stored files on every path that takes
// a message, against a real agent. No path and no model request gets their
// bytes.
func TestForkChatStoredFileMessages(t *testing.T) {
	t.Parallel()
	// The turns take most of a minute with the race detector on a busy host.
	ctx := testutil.Context(t, 3*testutil.WaitSuperLong)
	model := &forkStoredFileModel{}
	db, ps := dbtestutil.NewDB(t)
	loaded := &forkLoadedFiles{}
	client, _, api := newChatClientWithoutAIBridge(t, func(o *coderdtest.Options) {
		o.Database, o.Pubsub = forkLoadedFilesStore{Store: db, loaded: loaded}, ps
		o.DeploymentValues.Experiments = append(o.DeploymentValues.Experiments, string(codersdk.ExperimentForkChatStoredFiles))
	})
	user := coderdtest.CreateFirstUser(t, client.Client)
	createChatModelWithBaseURL(t, client, chattest.NewOpenAI(t, model.handle))
	aibridgedtest.StartTestAIBridgeDaemon(t.Context(), t, api, nil)
	workspace := dbfake.WorkspaceBuild(t, db, database.WorkspaceTable{OrganizationID: user.OrganizationID, OwnerID: user.UserID}).WithAgent().Do()
	home := startChatUploadAgent(t, client, workspace)

	// The name makes it a paste, whose text titles a chat when it is small.
	paste, err := db.InsertChatFile(ctx, database.InsertChatFileParams{
		OwnerID: user.UserID, OrganizationID: user.OrganizationID, Name: "pasted-text-2026-01-01-00-00-00.txt", Mimetype: "text/plain",
		Data: []byte(strings.Repeat("a", codersdk.MaxChatFileSizeBytes+1)),
	})
	require.NoError(t, err)
	const zipData = forkStoredZip + "archive bytes"
	zip, err := client.UploadChatFile(ctx, user.OrganizationID, "application/zip", "a.zip", strings.NewReader(zipData))
	require.NoError(t, err)
	file := func(id uuid.UUID) codersdk.ChatInputPart {
		return codersdk.ChatInputPart{Type: codersdk.ChatInputPartTypeFile, FileID: id}
	}
	requireStored := func(part codersdk.ChatMessagePart, id uuid.UUID, size int64) {
		t.Helper()
		require.Equal(t, id, part.FileID.UUID)
		require.NotNil(t, part.StoredFileSize)
		require.Equal(t, size, *part.StoredFileSize)
	}
	create := func(parts ...codersdk.ChatInputPart) (codersdk.Chat, error) {
		return client.CreateChat(ctx, codersdk.CreateChatRequest{OrganizationID: user.OrganizationID, WorkspaceID: &workspace.Workspace.ID, Content: parts})
	}
	turns := func() []string { turns, _ := model.recorded(); return turns }
	last := func() string { turns := turns(); return turns[len(turns)-1] }

	chat, err := create(file(paste.ID))
	require.NoError(t, err)
	coderdtest.WaitForChatSettled(ctx, t, api, chat.ID)
	first, err := client.GetChatMessages(ctx, chat.ID, nil)
	require.NoError(t, err)
	message := first.Messages[len(first.Messages)-1]
	requireStored(message.Content[0], paste.ID, codersdk.MaxChatFileSizeBytes+1)

	// The server sets the size, whatever the client sends.
	command := "coder tool save_chat_file --file_id " + zip.ID.String()
	model.set(command, nil)
	res, err := client.Request(ctx, http.MethodPost, "/api/v2/chats/"+chat.ID.String()+"/messages", map[string]any{
		"content": []map[string]any{{"type": "file", "file_id": zip.ID, "stored_file_size": 1}},
	})
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, http.StatusOK, res.StatusCode)
	var sent codersdk.CreateChatMessageResponse
	require.NoError(t, json.NewDecoder(res.Body).Decode(&sent))
	requireStored(sent.Message.Content[0], zip.ID, int64(len(zipData)))
	coderdtest.WaitForChatSettled(ctx, t, api, chat.ID)
	path := filepath.Join(home, ".coder", "chats", chat.ID.String(), "files", "a.zip")
	require.Contains(t, last(), command)
	require.Contains(t, last(), path, "the model reads the path in the result")
	saved, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, zipData, string(saved))

	attachments, err := client.GetChatAttachments(ctx, chat.ID, nil)
	require.NoError(t, err)
	require.Len(t, attachments.Attachments, 2)
	require.NotNil(t, attachments.Attachments[0].File.StoredFileSize)

	hold := make(chan struct{})
	model.set("", hold)
	before := len(turns())
	_, err = client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{Content: []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: "wait"}}})
	require.NoError(t, err)
	testutil.Eventually(ctx, t, func(context.Context) bool { return len(turns()) > before }, testutil.IntervalFast)
	queued, err := client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{Content: []codersdk.ChatInputPart{file(zip.ID)}, BusyBehavior: codersdk.ChatBusyBehaviorQueue})
	require.NoError(t, err)
	require.True(t, queued.Queued)
	requireStored(queued.QueuedMessage.Content[0], zip.ID, int64(len(zipData)))
	close(hold)
	testutil.Eventually(ctx, t, func(context.Context) bool { return len(turns()) > before+1 }, testutil.IntervalFast)
	coderdtest.WaitForChatSettled(ctx, t, api, chat.ID)
	require.Greater(t, strings.Count(last(), "The user attached a file"), 2)

	_, err = client.CompactChat(ctx, chat.ID)
	require.NoError(t, err)
	coderdtest.WaitForChatSettled(ctx, t, api, chat.ID)
	require.Contains(t, last(), "You are performing a context compaction")
	require.Contains(t, last(), command)

	// An edit keeps the link of the file. A second chat cannot have it.
	edited, err := client.EditChatMessage(ctx, chat.ID, message.ID, codersdk.EditChatMessageRequest{Content: []codersdk.ChatInputPart{file(paste.ID)}})
	require.NoError(t, err)
	requireStored(edited.Message.Content[0], paste.ID, codersdk.MaxChatFileSizeBytes+1)
	coderdtest.WaitForChatSettled(ctx, t, api, chat.ID)
	_, err = create(file(zip.ID))
	require.Equal(t, "Chat attachment unavailable.", requireSDKError(t, err, http.StatusBadRequest).Message)

	member, _ := coderdtest.CreateAnotherUser(t, client.Client, user.OrganizationID)
	foreign, err := codersdk.NewExperimentalClient(member).UploadChatFile(ctx, user.OrganizationID, "application/zip", "a.zip", strings.NewReader(zipData))
	require.NoError(t, err)
	_, err = create(file(foreign.ID))
	require.Contains(t, requireSDKError(t, err, http.StatusBadRequest).Detail, "a file of another user")

	allTurns, labels := model.recorded()
	for _, body := range append(allTurns, labels...) {
		require.NotContains(t, body, "archive bytes")
		require.NotContains(t, body, "aaaaaaaaaaaaaaaa")
	}
	require.Empty(t, loaded.all())
}

// TestForkChatStoredFileMessagesOff covers files from before the experiment
// was turned off.
func TestForkChatStoredFileMessagesOff(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	db, ps := dbtestutil.NewDB(t)
	loaded := &forkLoadedFiles{}
	client, user := newForkStoredFilesClient(t, &coderdtest.Options{Database: forkLoadedFilesStore{Store: db, loaded: loaded}, Pubsub: ps})
	for _, tc := range []struct{ mediaType, data, detail string }{
		{"application/zip", forkStoredZip, "file type that cannot be used"},
		{"text/plain", strings.Repeat("a", codersdk.MaxChatFileSizeBytes+1), "too large to be used"},
	} {
		file, err := db.InsertChatFile(ctx, database.InsertChatFileParams{
			OwnerID: user.UserID, OrganizationID: user.OrganizationID, Name: "a", Mimetype: tc.mediaType, Data: []byte(tc.data),
		})
		require.NoError(t, err)
		_, err = client.CreateChat(ctx, codersdk.CreateChatRequest{
			OrganizationID: user.OrganizationID, Content: []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeFile, FileID: file.ID}},
		})
		require.Contains(t, requireSDKError(t, err, http.StatusBadRequest).Detail, tc.detail)
	}
	require.Empty(t, loaded.all(), "the refusal must not load the bytes")
}
