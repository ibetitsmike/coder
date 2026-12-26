//go:build linux

package chatd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/forkchatfiles"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
)

// saveFileStore runs onPiece before each read of a piece.
type saveFileStore struct {
	database.Store
	onPiece func(forkdb.GetChatFilePieceParams)
}

type saveFileQueries struct {
	forkdb.Store
	onPiece func(forkdb.GetChatFilePieceParams)
}

func (s saveFileStore) ForkUnwrap() database.Store { return s.Store }
func (s saveFileStore) ForkWrap(q forkdb.Store) forkdb.Store {
	return saveFileQueries{Store: q, onPiece: s.onPiece}
}

func (q saveFileQueries) GetChatFilePiece(ctx context.Context, arg forkdb.GetChatFilePieceParams) ([]byte, error) {
	q.onPiece(arg)
	return q.Store.GetChatFilePiece(ctx, arg)
}

// saveFileConn answers an upload like an agent without the upload route.
type saveFileConn struct{ workspacesdk.AgentConn }

func (saveFileConn) UploadChatFile(context.Context, workspacesdk.UploadChatFileRequest) (workspacesdk.AgentUploadChatFileResponse, error) {
	return workspacesdk.AgentUploadChatFileResponse{}, codersdk.NewError(http.StatusNotFound, codersdk.Response{})
}

// TestForkSaveChatFile calls the tool against a real agent. The database
// enforces the permissions of the chat owner.
func TestForkSaveChatFile(t *testing.T) {
	t.Parallel()
	ctx := dbauthz.AsChatd(testutil.Context(t, testutil.WaitSuperLong))
	db, ps := dbtestutil.NewDB(t)
	user, org, model := promptLoadSeedDeps(t, db, "http://127.0.0.1:0")
	workspace, _, dbAgent := forkSeedWorkspaceBindingInOrg(t, db, user.ID, org.ID)
	agent := newForkCLIE2EAgent(t, dbAgent.ID)

	onSecondPiece := func() {}
	authz := rbac.NewStrictCachingAuthorizer(prometheus.NewRegistry())
	store := saveFileStore{Store: dbauthz.New(db, authz, slogtest.Make(t, nil), nil), onPiece: func(arg forkdb.GetChatFilePieceParams) {
		if arg.StartAt > 1 {
			onSecondPiece()
		}
	}}
	server := newInternalTestServer(t, store, ps, withInternalTestServerExperiments(codersdk.Experiments{
		codersdk.ExperimentForkChatStoredFiles, codersdk.ExperimentForkNestedSubagents,
	}))
	mayUpload := true
	server.forkMayUpload = func(ctx context.Context, got database.Workspace) bool {
		actor, _ := dbauthz.ActorFromContext(ctx)
		require.Equal(t, user.ID.String(), actor.ID, "the check is about the owner")
		require.Equal(t, workspace.ID, got.ID)
		return mayUpload
	}

	newChat := func(parent uuid.UUID) database.Chat {
		return dbgen.Chat(t, db, database.Chat{
			OrganizationID: org.ID, OwnerID: user.ID, LastModelConfigID: model.ID,
			WorkspaceID:  uuid.NullUUID{UUID: workspace.ID, Valid: true},
			ParentChatID: uuid.NullUUID{UUID: parent, Valid: parent != uuid.Nil},
			RootChatID:   uuid.NullUUID{UUID: parent, Valid: parent != uuid.Nil},
		})
	}
	data := []byte("PK\x03\x04")
	newFile := func(chatID uuid.UUID, name string, limit int32) uuid.UUID {
		file, err := db.InsertChatFile(ctx, database.InsertChatFileParams{
			OwnerID: user.ID, OrganizationID: org.ID, Name: name, Mimetype: "application/zip", Data: data,
		})
		require.NoError(t, err)
		if chatID != uuid.Nil {
			rejected, err := db.LinkChatFiles(ctx, database.LinkChatFilesParams{ChatID: chatID, FileIds: []uuid.UUID{file.ID}, MaxFileLinks: limit})
			require.NoError(t, err)
			require.Zero(t, rejected)
		}
		return file.ID
	}
	binding := workspaceBinding{conn: agent.conn, workspaceID: workspace.ID}
	var bindingErr error
	save := func(chat database.Chat, fileID string) fantasy.ToolResponse {
		tool := server.saveChatFileTool(chat.ID, func(context.Context) (workspaceBinding, error) { return binding, bindingErr })
		input, err := json.Marshal(saveChatFileArgs{FileID: fileID})
		require.NoError(t, err)
		resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "call", Name: saveChatFileToolName, Input: string(input)})
		require.NoError(t, err)
		return resp
	}
	dir := func(chat database.Chat) string {
		return filepath.Join(agent.home, ".coder", "chats", chat.ID.String(), "files")
	}
	requireSaved := func(chat database.Chat, fileID uuid.UUID, name string) {
		t.Helper()
		resp := save(chat, fileID.String())
		require.False(t, resp.IsError, resp.Content)
		var got saveChatFileResult
		require.NoError(t, json.Unmarshal([]byte(resp.Content), &got))
		require.Equal(t, saveChatFileResult{Path: filepath.Join(dir(chat), name), Name: name, Size: int64(len(data))}, got)
		onDisk, err := os.ReadFile(got.Path)
		require.NoError(t, err)
		require.True(t, bytes.Equal(data, onDisk))
	}
	requireRefused := func(chat database.Chat, fileID, want string) {
		t.Helper()
		resp := save(chat, fileID)
		require.True(t, resp.IsError)
		require.Contains(t, resp.Content, want)
		// The agent removes its temporary file when it sees the end of the
		// connection, which can be after the tool returned.
		testutil.Eventually(ctx, t, func(context.Context) bool {
			entries, err := os.ReadDir(dir(chat))
			return len(entries) == 0 && (err == nil || os.IsNotExist(err))
		}, testutil.IntervalFast, "a refusal leaves no file")
	}

	root := newChat(uuid.Nil)
	child := newChat(root.ID)
	grandchild := newChat(child.ID)
	file := newFile(root.ID, "../re lease.zip", 50)
	requireSaved(root, file, "re_lease.zip")
	requireSaved(root, file, "re_lease_2.zip")
	requireSaved(root, newFile(root.ID, "???", 50), "attachment")
	requireSaved(child, file, "re_lease.zip")
	requireSaved(grandchild, file, "re_lease.zip")

	// Neither another chat of the owner nor the parent of the chat that has
	// the file may save it.
	const notAttached = "not attached to this chat or a parent chat"
	other := newChat(uuid.Nil)
	requireRefused(other, file.String(), notAttached)
	requireRefused(other, newFile(newChat(other.ID).ID, "a.zip", 50).String(), notAttached)
	requireRefused(other, newFile(uuid.Nil, "a.zip", 50).String(), notAttached)
	requireRefused(other, "release.zip", "must be the UUID")

	stranger := dbgen.User(t, db, database.User{})
	foreign, err := db.InsertChatFile(ctx, database.InsertChatFileParams{OwnerID: stranger.ID, OrganizationID: org.ID, Name: "a.zip", Mimetype: "application/zip", Data: data})
	require.NoError(t, err)
	requireRefused(other, foreign.ID.String(), "does not exist")

	// The file limit of the chat pushes the file out while its second piece
	// is read.
	small := data
	data = bytes.Repeat(small, forkchatfiles.PieceBytes/len(small)+1)
	evicted := newFile(other.ID, "old.zip", 50)
	data = small
	var kept uuid.UUID
	onSecondPiece = func() { kept = newFile(other.ID, "new.zip", 1) }
	requireRefused(other, evicted.String(), "deleted while it was read")
	onSecondPiece = func() {}
	requireRefused(other, evicted.String(), "Ask the user to attach it again")

	mayUpload = false
	requireRefused(other, kept.String(), "may not write files")
	server.forkMayUpload = nil
	requireRefused(other, kept.String(), "may not write files")
	server.forkMayUpload = func(context.Context, database.Workspace) bool { return true }

	for _, deleted := range []bool{true, false} {
		require.NoError(t, db.UpdateWorkspaceDeletedByID(ctx, database.UpdateWorkspaceDeletedByIDParams{ID: workspace.ID, Deleted: deleted}))
		if deleted {
			requireRefused(other, kept.String(), "may not write files")
		}
	}

	bindingErr = errChatHasNoWorkspace
	requireRefused(other, kept.String(), errChatHasNoWorkspace.Error())
	bindingErr = nil
	binding.workspaceID = uuid.New()
	requireRefused(other, kept.String(), "the workspace of this chat changed")
	binding.workspaceID = uuid.Nil
	unbound := dbgen.Chat(t, db, database.Chat{OrganizationID: org.ID, OwnerID: user.ID, LastModelConfigID: model.ID})
	requireRefused(unbound, newFile(unbound.ID, "a.zip", 50).String(), "the workspace of this chat changed")
	binding = workspaceBinding{conn: saveFileConn{}, workspaceID: workspace.ID}
	requireRefused(other, kept.String(), "Restart the workspace")

	binding.conn = agent.conn
	requireSaved(other, kept, "new.zip")
}

// TestForkCLIE2ESaveChatFile sends a message with a stored file and lets the
// model save it, as a whole bash call and in a script. With the experiment
// off, a message from before still runs a turn, which says that the file
// cannot be saved, and neither the list nor --help has the tool.
func TestForkCLIE2ESaveChatFile(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"Literal", "Script", "Off"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var save atomic.Pointer[string]
			experiments := codersdk.Experiments{codersdk.ExperimentForkChatStoredFiles}
			if name == "Off" {
				experiments = codersdk.Experiments{codersdk.ExperimentForkViewImage}
			}
			f := newForkCLIE2E(t, forkCLIE2EOptions{
				chatOrg: true, control: true, experiments: experiments,
				configure: func(server *Server) {
					server.forkMayUpload = func(context.Context, database.Workspace) bool { return true }
				},
				step: func(i int, _ *chattest.AnthropicRequest) []chattest.AnthropicChunk {
					switch i {
					case 1:
						return forkCLIBashStep(t, *save.Load())
					case 2:
						return forkCLIBashStep(t, "coder tool list")
					case 3:
						return forkCLIBashStep(t, "coder tool save_chat_file --help")
					}
					return nil
				},
			})
			f.wait(t, database.ChatStatusWaiting)

			data := []byte("PK\x03\x04 content the model must not see")
			file, err := f.db.InsertChatFile(f.ctx, database.InsertChatFileParams{
				OwnerID: f.chat.OwnerID, OrganizationID: f.chat.OrganizationID, Name: "a.zip", Mimetype: "application/zip", Data: data,
			})
			require.NoError(t, err)
			command := "coder tool save_chat_file --file_id " + file.ID.String()
			run := command
			if name == "Script" {
				run = forkCLIE2EClient(t, saveChatFileToolName, "--file_id", file.ID.String()) + "; echo rc=$?"
			}
			save.Store(&run)
			part := codersdk.ChatMessageFile(file.ID, "application/zip", "a.zip")
			size := int64(len(data))
			part.StoredFileSize = &size
			_, err = f.server.SendMessage(f.ctx, SendMessageOptions{
				ChatID: f.chat.ID, CreatedBy: f.chat.OwnerID, Content: []codersdk.ChatMessagePart{part}, BusyBehavior: SendMessageBusyBehaviorQueue,
			})
			require.NoError(t, err)
			f.awaitStreams(t, 5)
			f.wait(t, database.ChatStatusWaiting)

			streams := f.streams()
			require.Len(t, streams, 5)
			prompt, err := json.Marshal(streams[1].Messages)
			require.NoError(t, err)
			require.NotContains(t, string(prompt), "content the model must not see")
			results := f.results(t)
			require.Len(t, results, 3)
			saved, list, help := string(results[0].Result), string(results[1].Result), string(results[2].Result)
			path := filepath.Join(f.agent.home, ".coder", "chats", f.chat.ID.String(), "files", "a.zip")
			if name == "Off" {
				require.Contains(t, string(prompt), "cannot be saved into the workspace now")
				require.NotContains(t, saved, path)
				require.NoFileExists(t, path)
				require.Contains(t, list, viewImageToolName)
				require.NotContains(t, list, saveChatFileToolName)
				require.NotContains(t, help, "file_id")
				return
			}
			require.Contains(t, string(prompt), command)
			require.Contains(t, saved, path)
			onDisk, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, data, onDisk)
			require.Contains(t, list, saveChatFileToolName)
			require.Contains(t, help, "file_id")
			require.Contains(t, help, "a second call saves a second copy")
		})
	}
}
