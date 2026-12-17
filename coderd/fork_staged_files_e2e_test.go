package coderd_test

// This file is fork code: it covers the fork-staged-attachments experiment
// end to end, from the upload through the chat worker to the prompt of the
// model.

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/agent"
	"github.com/coder/coder/v2/agent/agenttest"
	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbfake"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/serpent"
)

// TestForkStagedFileDeliveryEndToEnd stages a file in a chat without a
// workspace, binds the chat later and lets the real deliverer copy the file
// to a real agent. Only fork-staged-attachments is on, so delivery does not
// depend on fork-chat-wakeups.
//
// This test is NOT parallel because it sets HOME: the deliverer finds the
// upload directory through the home that the agent lists, and that home
// must be the one the agent writes uploads to.
func TestForkStagedFileDeliveryEndToEnd(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	var (
		mu      sync.Mutex
		prompts [][]byte
	)
	baseURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("Staged file chat")
		}
		mu.Lock()
		prompts = append(prompts, req.RawBody)
		mu.Unlock()
		return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("ok")...)
	})
	turns := func() [][]byte {
		mu.Lock()
		defer mu.Unlock()
		return append([][]byte(nil), prompts...)
	}

	client, db := newChatClientWithDatabase(t, func(o *coderdtest.Options) {
		o.DeploymentValues.Experiments = serpent.StringArray{string(codersdk.ExperimentForkStagedAttachments)}
	})
	user := coderdtest.CreateFirstUser(t, client.Client)
	_ = createChatModelWithBaseURL(t, client, baseURL)
	ctx := testutil.Context(t, testutil.WaitSuperLong)

	experiments, err := client.Experiments(ctx)
	require.NoError(t, err)
	require.True(t, experiments.Enabled(codersdk.ExperimentForkStagedAttachments))
	require.False(t, experiments.Enabled(codersdk.ExperimentForkChatWakeups))

	chat, err := client.CreateChat(ctx, codersdk.CreateChatRequest{
		OrganizationID: user.OrganizationID,
		Content:        []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: "hello"}},
	})
	require.NoError(t, err)
	require.Nil(t, chat.WorkspaceID)
	waitForChatStatus(ctx, t, client, chat.ID, codersdk.ChatStatusWaiting)

	// Bytes that no inline attachment accepts, with a marker the prompts
	// must never hold.
	const marker = "staged-e2e-marker"
	data := append([]byte(marker+"\x00\xff"), bytes.Repeat([]byte{0x00, 0x7f, 0xff}, 4096)...)
	staged, err := client.UploadForkChatStagedFile(ctx, chat.ID, "application/x-tar", "logs.tar", int64(len(data)), bytes.NewReader(data))
	require.NoError(t, err)

	_, err = client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{Content: []codersdk.ChatInputPart{
		{Type: codersdk.ChatInputPartTypeText, Text: "here is the file"},
		{Type: codersdk.ChatInputPartTypeForkStagedFile, FileID: staged.ID},
	}})
	require.NoError(t, err)
	waitForChatStatus(ctx, t, client, chat.ID, codersdk.ChatStatusWaiting)
	require.Len(t, turns(), 2)
	file := forkStagedFile(ctx, t, client, chat.ID, staged.ID)
	require.Equal(t, codersdk.ForkChatStagedFileStatePending, file.State)
	require.Empty(t, file.DeliveredPath)

	// Bind the chat only now, to a workspace with a real agent.
	workspaceBuild := dbfake.WorkspaceBuild(t, db, database.WorkspaceTable{
		OrganizationID: user.OrganizationID,
		OwnerID:        user.UserID,
	}).WithAgent().Do()
	_ = agenttest.New(t, client.URL, workspaceBuild.AgentToken, func(o *agent.Options) {
		o.EnvInfo = homeDirEnvInfo{home: home}
	})
	coderdtest.NewWorkspaceAgentWaiter(t, client.Client, workspaceBuild.Workspace.ID).WaitFor(coderdtest.AgentsReady)
	workspaceID := workspaceBuild.Workspace.ID
	require.NoError(t, client.UpdateChat(ctx, chat.ID, codersdk.UpdateChatRequest{WorkspaceID: &workspaceID}))

	testutil.Eventually(ctx, t, func(ctx context.Context) bool {
		file = forkStagedFile(ctx, t, client, chat.ID, staged.ID)
		require.NotEqual(t, codersdk.ForkChatStagedFileStateFailed, file.State, file.Error)
		return file.State == codersdk.ForkChatStagedFileStateDelivered
	}, testutil.IntervalMedium, "staged file was not delivered")
	path := file.DeliveredPath
	require.True(t, strings.HasPrefix(path, home), "delivered path %q is not under the agent home %q", path, home)
	onDisk, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, data, onDisk)

	// The delivery appended one message from Coder and started no turn.
	got, err := client.GetChat(ctx, chat.ID)
	require.NoError(t, err)
	require.Equal(t, codersdk.ChatStatusWaiting, got.Status)
	require.Len(t, turns(), 2)
	listed, err := client.GetChatMessages(ctx, chat.ID, nil)
	require.NoError(t, err)
	// Messages are listed newest first.
	delivered := listed.Messages[0]
	require.Equal(t, codersdk.ChatMessageRoleUser, delivered.Role)
	require.Len(t, delivered.Content, 2)
	require.Equal(t, codersdk.ChatMessagePartTypeText, delivered.Content[0].Type)
	require.Equal(t, "[Coder copied a file that the user attached to the workspace. This message comes from Coder, not from the user.]", delivered.Content[0].Text)
	require.Contains(t, delivered.Content, codersdk.ChatMessageWorkspaceFileReference(workspaceID, path, "logs.tar", int64(len(data)), "application/x-tar"))

	_, err = client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{Content: []codersdk.ChatInputPart{
		{Type: codersdk.ChatInputPartTypeText, Text: "read it"},
	}})
	require.NoError(t, err)
	waitForChatStatus(ctx, t, client, chat.ID, codersdk.ChatStatusWaiting)
	seen := turns()
	require.Len(t, seen, 3)

	// Before delivery the model saw a note and no path; after it, the path.
	// It never saw the bytes.
	for _, prompt := range seen {
		require.NotContains(t, string(prompt), marker)
		require.NotContains(t, string(prompt), base64.StdEncoding.EncodeToString(data[:48]))
	}
	require.Contains(t, string(seen[1]), chatprompt.ForkStagedFileNote)
	require.NotContains(t, string(seen[1]), path)
	require.Contains(t, string(seen[2]), " at "+path+"]")
}

func forkStagedFile(ctx context.Context, t *testing.T, client *codersdk.ExperimentalClient, chatID, fileID uuid.UUID) codersdk.ForkChatStagedFile {
	t.Helper()
	files, err := client.ForkChatStagedFiles(ctx, chatID)
	require.NoError(t, err)
	for _, file := range files {
		if file.ID == fileID {
			return file
		}
	}
	t.Fatalf("staged file %s not listed", fileID)
	return codersdk.ForkChatStagedFile{}
}
