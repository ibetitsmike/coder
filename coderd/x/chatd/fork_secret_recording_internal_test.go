package chatd

// This file is fork code: it tests that wait_agent stores no desktop
// recording in a chat that holds secret answers.

import (
	"context"
	"encoding/json"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk/agentconnmock"
)

func TestSecretAnswersWithholdRecording(t *testing.T) {
	t.Parallel()

	f := newNestedSubagentsFixture(t, codersdk.Experiments{codersdk.ExperimentForkNestedSubagents}, Limits{})
	ctx := chatdTestContext(t)
	parent, err := f.spawn(t, f.root, childSubagentChatOptions{})
	require.NoError(t, err)
	require.True(t, parent.AgentID.Valid)
	// The computer-use child is inserted directly, so the server does not
	// run it.
	child := dbgen.Chat(t, f.db, database.Chat{
		OrganizationID:    parent.OrganizationID,
		OwnerID:           parent.OwnerID,
		WorkspaceID:       parent.WorkspaceID,
		AgentID:           parent.AgentID,
		ParentChatID:      uuid.NullUUID{UUID: parent.ID, Valid: true},
		RootChatID:        uuid.NullUUID{UUID: f.root.ID, Valid: true},
		LastModelConfigID: parent.LastModelConfigID,
		Title:             "computer-use-child",
		Mode:              database.NullChatMode{ChatMode: database.ChatModeComputerUse, Valid: true},
		Status:            database.ChatStatusRunning,
	})
	insertAssistantMessage(t, f.db, child.ID, parent.LastModelConfigID, "I opened Firefox.")
	setChatStatus(ctx, t, f.db, child.ID, database.ChatStatusWaiting, "")
	require.NoError(t, f.fdb.InsertChatSecretAnswer(ctx, forkdb.InsertChatSecretAnswerParams{
		ChatID: parent.ID, ToolCallID: "call_s", Value: "s3cret-value",
	}))
	require.NoError(t, WaitUntilIdleForTest(ctx, f.server))

	mockConn := agentconnmock.NewMockAgentConn(gomock.NewController(t))
	f.server.agentConnFn = func(context.Context, uuid.UUID) (workspacesdk.AgentConn, func(), error) {
		return mockConn, func() {}, nil
	}
	mockConn.EXPECT().StartDesktopRecording(gomock.Any(), gomock.Any()).Return(nil).Times(1)
	// The recording still stops, so it does not run on in the workspace.
	mockConn.EXPECT().StopDesktopRecording(gomock.Any(), gomock.Any()).
		Return(buildMultipartResponse(
			partSpec{"video/mp4", validRecordingMP4(32, 0xA1)},
			partSpec{"image/jpeg", validRecordingJPEG(16, 0xD8)},
		), nil).Times(1)

	parent, err = f.db.GetChatByID(ctx, parent.ID)
	require.NoError(t, err)
	tools, err := f.server.subagentTools(ctx, func() database.Chat { return parent }, parent.LastModelConfigID)
	require.NoError(t, err)
	wait := findToolByName(tools, "wait_agent")
	require.NotNil(t, wait)
	wait = f.server.withSecretAnswers(ctx, []fantasy.AgentTool{wait}, parent)[0]
	input, err := json.Marshal(map[string]any{"chat_id": child.ID.String(), "timeout_seconds": 5})
	require.NoError(t, err)

	resp, err := wait.Run(ctx, fantasy.ToolCall{ID: "call_wait", Name: "wait_agent", Input: string(input)})
	require.NoError(t, err)
	require.False(t, resp.IsError, resp.Content)
	var result map[string]any
	require.NoError(t, json.Unmarshal([]byte(resp.Content), &result), "the result stays a JSON object")
	require.Equal(t, recordingWithheldNote, result["recording_withheld"])
	require.Equal(t, "I opened Firefox.", result["report"], "wait_agent still succeeds")
	require.NotContains(t, result, "recording_file_id")
	require.NotContains(t, result, "thumbnail_file_id")
	for _, chatID := range []uuid.UUID{parent.ID, child.ID} {
		files, err := f.db.GetChatFileMetadataByChatID(ctx, chatID)
		require.NoError(t, err)
		require.Empty(t, files, "no recording is stored or linked")
	}
}

func TestWithRecordingWithheldNote(t *testing.T) {
	t.Parallel()

	got := withRecordingWithheldNote(`{"report":"a <b> & c","status":"waiting"}`)
	require.JSONEq(t, `{"recording_withheld":"`+recordingWithheldNote+`","report":"a <b> & c","status":"waiting"}`, got)
	require.Contains(t, got, "a <b> & c", "the report keeps its characters")
	require.Equal(t, "plain\n"+recordingWithheldNote, withRecordingWithheldNote("plain"))
}
