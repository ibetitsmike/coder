package chatd

// This file is fork code: helpers for the Task tool tests. They pin stubbed
// agent definitions onto a chat's snapshot and overwrite the tool policy a
// child stores, so tests control what a definition resolves to and what the
// child was spawned with.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	agentproto "github.com/coder/coder/v2/agent/proto"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/testutil"
)

// forkTestFastTimeout bounds a refused-path Task call: a regression fails in
// seconds with a clear message instead of hanging until the wait timeout.
// It is shorter than the testutil waits, which are floors, not ceilings.
const forkTestFastTimeout = 10 * time.Second

// agentID returns the workspace agent the fixture bound to its root chat.
func (f taskFixture) agentID(t *testing.T) uuid.UUID {
	t.Helper()
	require.True(t, f.root.AgentID.Valid, "the root chat carries a workspace agent")
	return f.root.AgentID.UUID
}

// pinSubagentDefinition upserts one subagent definition onto the workspace
// agent and copies the agent's context resources onto the chat, so the
// definition resolves through the chat's pinned snapshot the way a turn
// resolves it.
func pinSubagentDefinition(t *testing.T, f taskFixture, chatID, agentID uuid.UUID, name, definition string) {
	t.Helper()
	ctx := chatdTestContext(t)
	now := dbtime.Now()
	body, err := protojson.Marshal(&agentproto.SubagentBody{Definition: []byte(definition), Name: name})
	require.NoError(t, err)
	_, err = f.db.UpsertWorkspaceAgentContextResource(ctx, database.UpsertWorkspaceAgentContextResourceParams{
		WorkspaceAgentID: agentID,
		Source:           "/home/coder/.claude/agents/" + name + ".md",
		BodyKind:         database.WorkspaceAgentContextBodyKindSubagent,
		Body:             body,
		ContentHash:      []byte(name),
		SizeBytes:        int64(len(definition)),
		Status:           database.WorkspaceAgentContextResourceStatusOk,
		Now:              now,
	})
	require.NoError(t, err)
	_, err = f.db.UpsertWorkspaceAgentContextSnapshot(ctx, database.UpsertWorkspaceAgentContextSnapshotParams{
		WorkspaceAgentID: agentID,
		Version:          1,
		AggregateHash:    []byte(name + "-" + chatID.String()),
		ReceivedAt:       now,
	})
	require.NoError(t, err)
	// Clear-then-copy, the way repinChatContext re-pins a chat: the copy
	// inserts every resource of the agent, so a second pin would collide
	// with the first copy's rows.
	require.NoError(t, f.db.DeleteChatContextResourcesByChatID(ctx, chatID))
	require.NoError(t, f.db.InsertAgentContextResourcesIntoChat(ctx, database.InsertAgentContextResourcesIntoChatParams{
		ChatID:  chatID,
		AgentID: agentID,
	}))
}

// setStoredToolPolicy overwrites the tool policy row the child carries, so a
// test decides what the child was spawned with. Stored policies back the
// resume readonly gate; tests that only need the gate's answer go through
// resumeReadonlyAnswer.
//
//nolint:unused // Reserved for tests that stub a specific stored policy shape.
func setStoredToolPolicy(t *testing.T, f taskFixture, childID uuid.UUID, policy customAgentToolPolicy) {
	t.Helper()
	raw, err := json.Marshal(policy)
	require.NoError(t, err)
	_, err = f.sqlDB.ExecContext(chatdTestContext(t),
		`UPDATE chat_subagents SET tool_policy = $1 WHERE chat_id = $2`, raw, childID)
	require.NoError(t, err)
}

// resumeReadonlyAnswer returns the answer the Task tool's readonly gate gives
// for childID, failing the test when the check itself errors. A short-lived
// context keeps a regression failing fast instead of timing out.
func resumeReadonlyAnswer(t *testing.T, f taskFixture, childID uuid.UUID) bool {
	t.Helper()
	tool, ok := f.taskTool(t, f.root).(forkTaskTool)
	require.True(t, ok, "the Task tool is the fork alias")
	ctx := testutil.Context(t, testutil.WaitShort)
	readable, err := tool.taskChildReadOnly(dbauthz.AsChatd(ctx), f.root, childID)
	require.NoError(t, err)
	return readable
}

// refusedResumeContext bounds a refused-path Task call: a regression fails
// in seconds with a clear message instead of hanging until the wait timeout.
//
//nolint:gocritic // forkTestFastTimeout is intentionally shorter than any testutil wait.
func refusedResumeContext(t *testing.T) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(testutil.Context(t, testutil.WaitShort), forkTestFastTimeout)
	return ctx, cancel
}
