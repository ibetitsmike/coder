//go:build linux

package chatd

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbfake"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

func (f listWorkspacesFixture) request(t *testing.T, chat database.Chat, id, name string) fantasy.ToolResponse {
	input, err := json.Marshal(requestWorkspaceArgs{WorkspaceID: id, Name: name})
	require.NoError(t, err)
	resp, err := f.server.requestWorkspaceTool(chat, forkToolsOption{}).Run(chatdTestContext(t), fantasy.ToolCall{ID: "call-1", Input: string(input)})
	require.NoError(t, err)
	return resp
}

func (f listWorkspacesFixture) chat(t *testing.T, project uuid.NullUUID) database.Chat {
	return dbgen.Chat(t, f.db, database.Chat{OrganizationID: f.org.ID, OwnerID: f.user.ID, LastModelConfigID: f.model.ID, ProjectID: project})
}

// answer answers as the chat owner.
func (f listWorkspacesFixture) answer(t *testing.T, chat database.Chat, callID string, approve bool) error {
	ctx := chatdTestContext(t)
	owner, err := f.server.chatOwnerSubject(ctx, chat.OwnerID)
	require.NoError(t, err)
	return f.server.AnswerWorkspaceRequest(dbauthz.As(ctx, owner), chat, codersdk.ChatWorkspaceRequestAnswer{ToolCallID: callID, Approve: approve})
}

// state returns the bound workspace, whether a request waits and the text of
// the messages.
func (f listWorkspacesFixture) state(t *testing.T, chat database.Chat) (uuid.NullUUID, bool, string) {
	ctx := chatdTestContext(t)
	got, err := f.db.GetChatByID(ctx, chat.ID)
	require.NoError(t, err)
	_, err = f.fdb.GetPendingChatDescendantQuestion(ctx, chat.ID)
	pending := err == nil
	if !pending {
		require.ErrorIs(t, err, sql.ErrNoRows)
	}
	messages, err := f.db.GetChatMessagesByChatID(ctx, database.GetChatMessagesByChatIDParams{ChatID: chat.ID})
	require.NoError(t, err)
	var text strings.Builder
	for _, message := range messages {
		_, _ = text.Write(message.Content.RawMessage)
	}
	return got.WorkspaceID, pending, text.String()
}

func TestForkRequestWorkspace(t *testing.T) {
	t.Parallel()
	f := newListWorkspacesFixture(t)
	chat := f.chat(t, uuid.NullUUID{})
	mine := f.workspace(t, "mine", database.WorkspaceTable{})
	refused := f.workspace(t, "refused", database.WorkspaceTable{DormantAt: sql.NullTime{Time: time.Now(), Valid: true}})
	hidden := f.workspace(t, "hidden", database.WorkspaceTable{OwnerID: f.sharer.ID})
	me := f.user.Username + "/"

	// Each refusal reads the same.
	want := f.request(t, chat, uuid.NewString(), me+"mine")
	require.True(t, want.IsError)
	for id, name := range map[uuid.UUID]string{refused.ID: me + "refused", hidden.ID: "sharer/hidden", mine.ID: "sharer/mine"} {
		require.Equal(t, want, f.request(t, chat, id.String(), name), name)
	}
	require.Contains(t, f.request(t, chat, "mine", me+"mine").Content, "workspace_id must be")
	_, err := f.fdb.GetPendingChatDescendantQuestion(chatdTestContext(t), chat.ID)
	require.ErrorIs(t, err, sql.ErrNoRows, "a refused call stores nothing")

	// The server stores the workspace that it read.
	resp := f.request(t, chat, mine.ID.String(), strings.ToUpper(me)+"MINE")
	require.False(t, resp.IsError, resp.Content)
	row, err := f.fdb.GetPendingChatDescendantQuestion(chatdTestContext(t), chat.ID)
	require.NoError(t, err)
	require.Equal(t, "call-1", row.ToolCallID)
	require.JSONEq(t, `[{"workspace":{"id":"`+mine.ID.String()+`","name":"mine","owner":"`+f.user.Username+`","template":"base","status":"running"}}]`, string(row.Questions))

	bound := f.chat(t, uuid.NullUUID{})
	_, err = f.db.UpdateChatWorkspaceBinding(chatdTestContext(t), database.UpdateChatWorkspaceBindingParams{ID: bound.ID, WorkspaceID: uuid.NullUUID{UUID: mine.ID, Valid: true}})
	require.NoError(t, err)
	require.Equal(t, fantasy.NewTextErrorResponse(forkWorkspaceNextBound), f.request(t, bound, f.workspace(t, "other", database.WorkspaceTable{}).ID.String(), me+"other"))
}

func TestForkAnswerWorkspaceRequest(t *testing.T) {
	t.Parallel()
	f := newListWorkspacesFixture(t)
	share := func(actions ...policy.Action) database.WorkspaceACL {
		return database.WorkspaceACL{f.user.ID.String(): {Permissions: actions}}
	}
	// pending returns a chat that asked for a workspace that was shared with
	// its owner.
	pending := func(t *testing.T, project uuid.NullUUID) (database.Chat, database.WorkspaceTable) {
		chat := f.chat(t, project)
		workspace := f.workspace(t, "ws-"+uuid.NewString()[:8], database.WorkspaceTable{OwnerID: f.sharer.ID, UserACL: share(policy.ActionRead, policy.ActionSSH)})
		resp := f.request(t, chat, workspace.ID.String(), "sharer/"+workspace.Name)
		require.False(t, resp.IsError, resp.Content)
		return chat, workspace
	}

	t.Run("Approve", func(t *testing.T) {
		t.Parallel()
		chat, workspace := pending(t, uuid.NullUUID{})
		// Two answers at the same time: one wins.
		var group errgroup.Group
		errs := make([]error, 2)
		for i := range errs {
			group.Go(func() error {
				errs[i] = f.answer(t, chat, "call-1", true)
				return nil
			})
		}
		require.NoError(t, group.Wait())
		if errs[0] != nil {
			errs[0], errs[1] = errs[1], errs[0]
		}
		require.NoError(t, errs[0])
		require.ErrorIs(t, errs[1], ErrWorkspaceRequestNotPending)
		bound, waits, text := f.state(t, chat)
		require.Equal(t, workspace.ID, bound.UUID)
		require.False(t, waits)
		require.Equal(t, 1, strings.Count(text, "I approve the request"))
		require.Contains(t, text, chatstate.QuestionAnswerPrefix+"call-1:")
	})

	t.Run("Decline", func(t *testing.T) {
		t.Parallel()
		chat, _ := pending(t, uuid.NullUUID{})
		require.NoError(t, f.answer(t, chat, "call-1", false))
		bound, waits, text := f.state(t, chat)
		require.False(t, bound.Valid)
		require.False(t, waits)
		require.Contains(t, text, "I decline the request")
	})

	// What changed since the request, and the error of an approval. No
	// failure binds the workspace, sends a message or ends the request.
	for _, tc := range []struct {
		name   string
		change func(ctx context.Context, chat database.Chat, workspace database.WorkspaceTable, project uuid.UUID) error
		want   error
	}{
		{"RightLost", func(ctx context.Context, _ database.Chat, w database.WorkspaceTable, _ uuid.UUID) error {
			return f.db.UpdateWorkspaceACLByID(ctx, database.UpdateWorkspaceACLByIDParams{ID: w.ID, UserACL: share(policy.ActionRead), GroupACL: database.WorkspaceACL{}})
		}, ErrWorkspaceRequestRefused},
		{"Renamed", func(ctx context.Context, _ database.Chat, w database.WorkspaceTable, _ uuid.UUID) error {
			_, err := f.db.UpdateWorkspace(ctx, database.UpdateWorkspaceParams{ID: w.ID, Name: "renamed"})
			return err
		}, ErrWorkspaceRequestRefused},
		{"TemplateNotAllowed", func(ctx context.Context, _ database.Chat, _ database.WorkspaceTable, project uuid.UUID) error {
			_, err := f.db.DeleteChatProjectTemplate(ctx, database.DeleteChatProjectTemplateParams{ProjectID: project, TemplateID: f.base.ID})
			return err
		}, ErrWorkspaceRequestRefused},
		{"Running", func(ctx context.Context, c database.Chat, _ database.WorkspaceTable, _ uuid.UUID) error {
			setChatStatus(ctx, t, f.db, c.ID, database.ChatStatusRunning, "")
			return nil
		}, ErrWorkspaceRequestNotPending},
		{"OtherQuestion", func(ctx context.Context, c database.Chat, _ database.WorkspaceTable, _ uuid.UUID) error {
			_, err := f.fdb.UpsertChatDescendantQuestion(ctx, forkdb.UpsertChatDescendantQuestionParams{ChatID: c.ID, ToolCallID: "call-1", Questions: json.RawMessage(`[{"question":"?"}]`)})
			return err
		}, ErrWorkspaceRequestNotPending},
		// The binding is undone when the message cannot be sent.
		{"Archived", func(ctx context.Context, c database.Chat, _ database.WorkspaceTable, _ uuid.UUID) error {
			_, err := f.db.ArchiveChatByID(ctx, c.ID)
			return err
		}, ErrChatArchived},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			project := seedForkTemplateProject(t, f.db, database.ChatProject{OrganizationID: f.org.ID, OwnerID: f.user.ID, LimitTemplates: true}, uuid.Nil, f.base)
			chat, workspace := pending(t, project)
			require.NoError(t, tc.change(chatdTestContext(t), chat, workspace, project.UUID))
			now, err := f.db.GetChatByID(chatdTestContext(t), chat.ID)
			require.NoError(t, err)
			_, err = f.server.PendingWorkspaceRequest(chatdTestContext(t), now)
			require.Equal(t, errors.Is(tc.want, ErrWorkspaceRequestNotPending), errors.Is(err, ErrWorkspaceRequestNotPending), "the card shows only what can be answered")
			require.ErrorIs(t, f.answer(t, chat, "call-1", true), tc.want)
			bound, waits, text := f.state(t, chat)
			require.False(t, bound.Valid)
			require.True(t, waits)
			require.Empty(t, text)
		})
	}

	t.Run("BoundMeanwhile", func(t *testing.T) {
		t.Parallel()
		chat, _ := pending(t, uuid.NullUUID{})
		other := f.workspace(t, "other", database.WorkspaceTable{})
		_, err := f.db.UpdateChatWorkspaceBinding(chatdTestContext(t), database.UpdateChatWorkspaceBindingParams{ID: chat.ID, WorkspaceID: uuid.NullUUID{UUID: other.ID, Valid: true}})
		require.NoError(t, err)
		require.ErrorIs(t, f.answer(t, chat, "call-1", true), ErrWorkspaceRequestRefused)
		bound, _, _ := f.state(t, chat)
		require.Equal(t, other.ID, bound.UUID)
	})

	t.Run("NextMessage", func(t *testing.T) {
		t.Parallel()
		chat, _ := pending(t, uuid.NullUUID{})
		require.ErrorIs(t, f.answer(t, chat, "call-2", true), ErrWorkspaceRequestNotPending)
		_, err := f.server.SendMessage(chatdTestContext(t), SendMessageOptions{ChatID: chat.ID, CreatedBy: chat.OwnerID, Content: []codersdk.ChatMessagePart{codersdk.ChatMessageText("Use none.")}})
		require.NoError(t, err)
		setChatStatus(chatdTestContext(t), t, f.db, chat.ID, database.ChatStatusWaiting, "")
		require.ErrorIs(t, f.answer(t, chat, "call-1", true), ErrWorkspaceRequestNotPending)
	})
}

// TestForkRequestWorkspaceTurn asks in a chat without a workspace and without
// a shell. A refused call does not end the turn, so the model can correct it.
// The accepted call ends it, and the answer starts the next one.
func TestForkRequestWorkspaceTurn(t *testing.T) {
	t.Parallel()
	var id uuid.UUID
	steps := make([][]chattest.AnthropicChunk, 2)
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		authz: true, control: forkCLIControlScope(), experiments: codersdk.Experiments{codersdk.ExperimentForkWorkspaceReuse}, steps: steps,
		setup: func(server *Server, db database.Store, user database.User, org database.Organization) {
			server.forkMayUpload = func(context.Context, database.Workspace) bool { return true }
			template := seedForkTemplate(t, db, database.Template{OrganizationID: org.ID, CreatedBy: user.ID})
			id = dbfake.WorkspaceBuild(t, db, database.WorkspaceTable{Name: "box", OwnerID: user.ID, OrganizationID: org.ID, TemplateID: template.ID}).Do().Workspace.ID
			command := "coder tool request_workspace --workspace_id " + id.String() + " --name " + user.Username
			steps[0], steps[1] = forkCLIBashStep(t, command+"/bax"), forkCLIBashStep(t, command+"/box")
		},
	})
	f.wait(t, database.ChatStatusWaiting)
	require.Len(t, f.streams(), 2, "only the accepted call ends the turn")
	require.Contains(t, promptLoadRequestText(t, f.streams()[1]), "can use no workspace with this workspace_id and name")
	fdb, err := forkdb.From(f.store.db)
	require.NoError(t, err)
	row, err := fdb.GetPendingChatDescendantQuestion(f.ctx, f.chat.ID)
	require.NoError(t, err)

	owner, err := f.server.chatOwnerSubject(f.ctx, f.chat.OwnerID)
	require.NoError(t, err)
	require.NoError(t, f.server.AnswerWorkspaceRequest(dbauthz.As(f.ctx, owner), f.chat, codersdk.ChatWorkspaceRequestAnswer{ToolCallID: row.ToolCallID, Approve: true}))
	require.Eventually(t, func() bool { return len(f.streams()) == 3 }, testutil.WaitLong, testutil.IntervalFast)
	text := promptLoadRequestText(t, f.streams()[2])
	require.Contains(t, text, "I approve the request")
	require.Contains(t, text, `"box"`)
	chat, err := f.store.db.GetChatByID(f.ctx, f.chat.ID)
	require.NoError(t, err)
	require.Equal(t, id, chat.WorkspaceID.UUID)
}

// TestForkWorkspaceReuseNote builds the whole prompt of a turn. The note is
// the only text that the experiment adds, and only a root chat without a
// workspace gets it.
func TestForkWorkspaceReuseNote(t *testing.T) {
	t.Parallel()
	ctx := chatdTestContext(t)
	f := newListWorkspacesFixture(t)
	f.server.aibridgeTransportFactory = aibridgeTestFactoryPointer(&aibridgeTestFactory{})
	f.server.forkCLITurnSource = f.server.forkCLIProductionTurn()
	experiments := f.server.experiments
	prompt := func(t *testing.T, chat database.Chat, on bool) string {
		t.Helper()
		f.server.experiments = codersdk.Experiments{}
		if on {
			f.server.experiments = experiments
		}
		chat, err := f.db.GetChatByID(ctx, chat.ID)
		require.NoError(t, err)
		messages, err := f.db.GetChatMessagesForPromptByChatID(ctx, chat.ID)
		require.NoError(t, err)
		env, err := f.server.buildTurnEnvironment(ctx, generationPrepareInput{Chat: chat, Messages: messages})
		require.NoError(t, err)
		t.Cleanup(env.Close)
		text, err := json.Marshal(env.Prompt)
		require.NoError(t, err)
		require.Contains(t, string(text), "bash-and-coder-tool")
		return string(text)
	}
	bound := func(transition database.WorkspaceTransition) database.Chat {
		chat := f.rootChat(t, nil)
		workspace := f.workspace(t, string(transition), database.WorkspaceTable{})
		if transition != database.WorkspaceTransitionStart {
			dbfake.WorkspaceBuild(t, f.db, workspace).Seed(database.WorkspaceBuild{BuildNumber: 2, Transition: transition}).Do()
		}
		_, err := f.db.UpdateChatWorkspaceBinding(ctx, database.UpdateChatWorkspaceBindingParams{ID: chat.ID, WorkspaceID: uuid.NullUUID{UUID: workspace.ID, Valid: true}})
		require.NoError(t, err)
		return chat
	}

	root := f.rootChat(t, nil)
	on, off := prompt(t, root, true), prompt(t, root, false)
	note, err := json.Marshal(" " + forkWorkspaceReuseNote)
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(on, strings.Trim(string(note), `"`)))
	require.Equal(t, off, strings.Replace(on, strings.Trim(string(note), `"`), "", 1))

	for name, chat := range map[string]database.Chat{
		"child":   f.spawnChild(t, root, map[string]any{}),
		"running": bound(database.WorkspaceTransitionStart),
		"stopped": bound(database.WorkspaceTransitionStop),
	} {
		require.Equal(t, prompt(t, chat, false), prompt(t, chat, true), name)
	}
}
