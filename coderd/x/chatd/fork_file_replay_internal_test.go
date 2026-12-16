package chatd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk/agentconnmock"
	"github.com/coder/coder/v2/testutil"
)

type forkFileReplayFixture struct {
	db     database.Store
	rawDB  *sql.DB
	server *Server
	owner  database.User
	orgID  uuid.UUID
	chat   database.Chat
	conn   *agentconnmock.MockAgentConn

	mu    sync.Mutex
	files map[string][]byte
	reads int
	// home and resolveErr drive the plan path resolver, and conns and
	// resolves count the workspace connections and plan path resolutions.
	home       string
	resolveErr error
	conns      int
	resolves   int
}

func newForkFileReplayFixture(t *testing.T) *forkFileReplayFixture {
	t.Helper()
	db, _, rawDB := dbtestutil.NewDBWithSQLDB(t)
	user, _, model := seedInternalChatDeps(t, db)
	workspace, _, _ := seedWorkspaceBinding(t, db, user.ID)
	f := &forkFileReplayFixture{
		db:    db,
		rawDB: rawDB,
		server: &Server{
			db:          db,
			chatLimits:  Limits{MaxAttachmentsPerChat: storeChatAttachmentTestCap}.withDefaults(),
			experiments: codersdk.Experiments{codersdk.ExperimentForkToolOrdering},
		},
		owner: user,
		orgID: workspace.OrganizationID,
		files: map[string][]byte{},
		home:  "/home/coder",
	}
	f.chat = f.newChat(t, user.ID, workspace.ID, model.ID)
	f.conn = agentconnmock.NewMockAgentConn(gomock.NewController(t))
	f.conn.EXPECT().ReadFile(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, path string, _, _ int64) (io.ReadCloser, string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.reads++
			data, ok := f.files[path]
			if !ok {
				return nil, "", os.ErrNotExist
			}
			return io.NopCloser(bytes.NewReader(data)), "", nil
		}).AnyTimes()
	return f
}

func (f *forkFileReplayFixture) newChat(t *testing.T, ownerID, workspaceID, modelID uuid.UUID) database.Chat {
	t.Helper()
	return dbgen.Chat(t, f.db, database.Chat{
		OrganizationID:    f.orgID,
		OwnerID:           ownerID,
		WorkspaceID:       uuid.NullUUID{UUID: workspaceID, Valid: true},
		LastModelConfigID: modelID,
	})
}

func (f *forkFileReplayFixture) setFile(path string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if data == nil {
		delete(f.files, path)
		return
	}
	f.files[path] = data
}

// planPath is the chat-specific plan path of chat under the current home.
func (f *forkFileReplayFixture) planPath(chat database.Chat) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.home + "/.coder/plans/PLAN-" + chat.ID.String() + ".md"
}

// setHome changes the home the plan path resolver reports, and err makes the
// resolver and the workspace connection fail, as when the workspace is gone.
func (f *forkFileReplayFixture) setHome(home string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.home = home
	f.resolveErr = err
}

// workspaceUses is how many times the tools asked for the workspace
// connection or resolved the plan path.
func (f *forkFileReplayFixture) workspaceUses() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.conns + f.resolves
}

func (f *forkFileReplayFixture) resolve(chat database.Chat) func(context.Context) (string, string, error) {
	return func(context.Context) (string, string, error) {
		path := f.planPath(chat)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.resolves++
		if f.resolveErr != nil {
			return "", "", f.resolveErr
		}
		return path, f.home, nil
	}
}

// rawTools builds attach_file and propose_plan the way a plan turn of chat
// does, and tools wraps them for replay.
func (f *forkFileReplayFixture) rawTools(chat database.Chat) []fantasy.AgentTool {
	var chatMu sync.Mutex
	current := chat
	store := f.server.newStoreChatAttachmentFunc(&turnWorkspaceContext{chatStateMu: &chatMu, currentChat: &current})
	getConn := func(context.Context) (workspacesdk.AgentConn, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.conns++
		if f.resolveErr != nil {
			return nil, f.resolveErr
		}
		return f.conn, nil
	}
	resolve := f.resolve(chat)
	return []fantasy.AgentTool{
		chattool.AttachFile(chattool.AttachFileOptions{GetWorkspaceConn: getConn, StoreFile: store}),
		chattool.ProposePlan(chattool.ProposePlanOptions{
			GetWorkspaceConn: getConn,
			ResolvePlanPath:  resolve,
			StoreFile:        store,
			IsPlanTurn:       true,
		}),
	}
}

func (f *forkFileReplayFixture) tools(chat database.Chat) []fantasy.AgentTool {
	return f.server.withForkReplaySafeFiles(f.rawTools(chat), chat)
}

// recordedPlanPath is the plan_path of the record of every call of chat, by
// file ID.
func (f *forkFileReplayFixture) recordedPlanPaths(ctx context.Context, t *testing.T, chatID uuid.UUID) map[uuid.UUID]sql.NullString {
	t.Helper()
	rows, err := f.rawDB.QueryContext(ctx, "SELECT file_id, plan_path FROM chat_tool_call_files WHERE chat_id = $1", chatID)
	require.NoError(t, err)
	defer rows.Close()
	paths := map[uuid.UUID]sql.NullString{}
	for rows.Next() {
		var fileID uuid.UUID
		var path sql.NullString
		require.NoError(t, rows.Scan(&fileID, &path))
		paths[fileID] = path
	}
	require.NoError(t, rows.Err())
	return paths
}

func (f *forkFileReplayFixture) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

func (f *forkFileReplayFixture) recordCount(ctx context.Context, t *testing.T, chatID uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, f.rawDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM chat_tool_call_files WHERE chat_id = $1", chatID).Scan(&n))
	return n
}

func forkFileIDs(files []database.GetChatFileMetadataByChatIDRow) []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(files))
	for _, file := range files {
		ids = append(ids, file.ID)
	}
	return ids
}

// forkResultFileID is the file_id of a successful attach_file or
// propose_plan result.
func forkResultFileID(t *testing.T, tr fantasy.ToolResultContent) uuid.UUID {
	t.Helper()
	text, ok := tr.Result.(fantasy.ToolResultOutputContentText)
	require.True(t, ok, "%s result is %T: %v", tr.ToolName, tr.Result, tr.Result)
	var out struct {
		FileID uuid.UUID `json:"file_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(text.Text), &out))
	require.NotEqual(t, uuid.Nil, out.FileID)
	return out.FileID
}

func forkResultError(t *testing.T, tr fantasy.ToolResultContent) string {
	t.Helper()
	result, ok := tr.Result.(fantasy.ToolResultOutputContentError)
	require.True(t, ok, "%s result is %T: %v", tr.ToolName, tr.Result, tr.Result)
	require.NotNil(t, result.Error)
	return result.Error.Error()
}

func (f *forkFileReplayFixture) chatFiles(ctx context.Context, t *testing.T, chatID uuid.UUID) []database.GetChatFileMetadataByChatIDRow {
	t.Helper()
	files, err := f.db.GetChatFileMetadataByChatID(ctx, chatID)
	require.NoError(t, err)
	return files
}

func forkFileCall(id, tool, input string) fantasy.ToolCallContent {
	return fantasy.ToolCallContent{ToolCallID: id, ToolName: tool, Input: input}
}

// TestForkFileReplay replays attach_file and propose_plan calls whose
// results were lost. A replay of the same call returns the first file and
// takes no second slot.
func TestForkFileReplay(t *testing.T) {
	t.Parallel()

	t.Run("ReplayTakesNoSlot", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		f := newForkFileReplayFixture(t)
		f.setFile("/tmp/build.log", []byte("build output"))
		planPath := f.planPath(f.chat)
		f.setFile(planPath, []byte("# Plan\n"))

		calls := []fantasy.ToolCallContent{
			forkFileCall("call-attach", "attach_file", `{"path":"/tmp/build.log"}`),
			forkFileCall("call-plan", "propose_plan", `{}`),
		}
		// The two calls run in parallel, as a step runs them, and both store.
		first := forkRunToolStep(ctx, t, f.tools(f.chat), f.chat.ID, 1, calls)
		reads := f.readCount()
		replay := forkRunToolStep(ctx, t, f.tools(f.chat), f.chat.ID, 1, calls)
		require.Equal(t, first, replay)
		require.Equal(t, reads, f.readCount(), "a replay reads nothing from the workspace")
		require.ElementsMatch(t,
			[]uuid.UUID{forkResultFileID(t, first[0]), forkResultFileID(t, first[1])},
			forkFileIDs(f.chatFiles(ctx, t, f.chat.ID)))

		// An explicit path with padding replays to the same result too.
		padded := []fantasy.ToolCallContent{
			forkFileCall("call-padded", "propose_plan", `{"path":"  `+planPath+` "}`),
			forkFileCall("call-named", "attach_file", `{"path":" /tmp/build.log ","name":"out.txt"}`),
		}
		first = forkRunToolStep(ctx, t, f.tools(f.chat), f.chat.ID, 2, padded)
		replay = forkRunToolStep(ctx, t, f.tools(f.chat), f.chat.ID, 2, padded)
		require.Equal(t, first, replay)
		require.Len(t, f.chatFiles(ctx, t, f.chat.ID), storeChatAttachmentTestCap)
	})

	// The turn gets the wrapped tools through appendForkTools.
	t.Run("TurnToolsAreWrapped", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		f := newForkFileReplayFixture(t)
		f.setFile("/tmp/build.log", []byte("build output"))
		f.setFile(f.planPath(f.chat), []byte("# Plan\n"))
		turnTools := func() []fantasy.AgentTool {
			tools, err := f.server.appendForkTools(ctx, f.rawTools(f.chat), f.chat, f.chat.LastModelConfigID)
			require.NoError(t, err)
			return tools
		}
		calls := []fantasy.ToolCallContent{
			forkFileCall("call-attach", "attach_file", `{"path":"/tmp/build.log"}`),
			forkFileCall("call-plan", "propose_plan", `{}`),
		}
		first := forkRunToolStep(ctx, t, turnTools(), f.chat.ID, 1, calls)
		replay := forkRunToolStep(ctx, t, turnTools(), f.chat.ID, 1, calls)
		require.Equal(t, first, replay)
		require.Len(t, f.chatFiles(ctx, t, f.chat.ID), 2)
	})

	// A propose_plan call with no path stores the plan at the path chatd
	// resolved. Its replay returns that path even when the workspace is gone
	// or its home changed, and does not reach the workspace at all.
	t.Run("EmptyPathPlanReplaysWithoutWorkspace", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		f := newForkFileReplayFixture(t)
		planPath := f.planPath(f.chat)
		f.setFile(planPath, []byte("# Plan\n"))
		f.setFile("/tmp/build.log", []byte("build output"))
		calls := []fantasy.ToolCallContent{
			forkFileCall("call-plan", "propose_plan", `{}`),
			forkFileCall("call-explicit", "propose_plan", `{"path":" `+planPath+` "}`),
			forkFileCall("call-attach", "attach_file", `{"path":"/tmp/build.log"}`),
		}
		first := forkRunToolStep(ctx, t, f.tools(f.chat), f.chat.ID, 1, calls)
		require.Contains(t, first[0].Result.(fantasy.ToolResultOutputContentText).Text, planPath)

		// Only the resolved path of the call with no path is stored.
		require.Equal(t, map[uuid.UUID]sql.NullString{
			forkResultFileID(t, first[0]): {String: planPath, Valid: true},
			forkResultFileID(t, first[1]): {},
			forkResultFileID(t, first[2]): {},
		}, f.recordedPlanPaths(ctx, t, f.chat.ID))

		uses := f.workspaceUses()
		f.setHome("/home/coder", xerrors.New("workspace is unavailable"))
		replay := forkRunToolStep(ctx, t, f.tools(f.chat), f.chat.ID, 1, calls)
		require.Equal(t, first, replay)

		f.setHome("/home/other", nil)
		replay = forkRunToolStep(ctx, t, f.tools(f.chat), f.chat.ID, 1, calls)
		require.Equal(t, first, replay)
		require.Equal(t, uses, f.workspaceUses(), "a replay neither connects to the workspace nor resolves the plan path")
		require.Len(t, f.chatFiles(ctx, t, f.chat.ID), 3)
	})

	t.Run("ChangedOrDeletedSourceKeepsFirstFile", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		f := newForkFileReplayFixture(t)
		planPath := f.planPath(f.chat)
		f.setFile("/tmp/build.log", []byte("first output"))
		f.setFile(planPath, []byte("# First plan\n"))
		calls := []fantasy.ToolCallContent{
			forkFileCall("call-attach", "attach_file", `{"path":"/tmp/build.log"}`),
			forkFileCall("call-plan", "propose_plan", `{}`),
		}
		first := forkRunToolStep(ctx, t, f.tools(f.chat), f.chat.ID, 1, calls)

		f.setFile("/tmp/build.log", []byte("changed output that is longer"))
		f.setFile(planPath, nil)
		replay := forkRunToolStep(ctx, t, f.tools(f.chat), f.chat.ID, 1, calls)
		require.Equal(t, first, replay)

		attached, err := f.db.GetChatFileByID(ctx, forkResultFileID(t, first[0]))
		require.NoError(t, err)
		require.Equal(t, []byte("first output"), attached.Data)
		plan, err := f.db.GetChatFileByID(ctx, forkResultFileID(t, first[1]))
		require.NoError(t, err)
		require.Equal(t, []byte("# First plan\n"), plan.Data)
		require.Len(t, f.chatFiles(ctx, t, f.chat.ID), 2)
	})

	t.Run("IdenticalCallsAreDistinct", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		f := newForkFileReplayFixture(t)
		f.setFile("/tmp/build.log", []byte("build output"))
		calls := []fantasy.ToolCallContent{
			forkFileCall("call-1", "attach_file", `{"path":"/tmp/build.log"}`),
			forkFileCall("call-2", "attach_file", `{"path":"/tmp/build.log"}`),
		}
		first := forkRunToolStep(ctx, t, f.tools(f.chat), f.chat.ID, 1, calls)
		require.NotEqual(t, forkResultFileID(t, first[0]), forkResultFileID(t, first[1]))
		replay := forkRunToolStep(ctx, t, f.tools(f.chat), f.chat.ID, 1, calls)
		require.Equal(t, first, replay)
		require.Len(t, f.chatFiles(ctx, t, f.chat.ID), 2)
	})

	t.Run("StepsAndChatsAreSeparate", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		f := newForkFileReplayFixture(t)
		f.setFile("/tmp/build.log", []byte("build output"))
		calls := []fantasy.ToolCallContent{forkFileCall("call-attach", "attach_file", `{"path":"/tmp/build.log"}`)}

		step1 := forkRunToolStep(ctx, t, f.tools(f.chat), f.chat.ID, 1, calls)
		step2 := forkRunToolStep(ctx, t, f.tools(f.chat), f.chat.ID, 2, calls)
		require.NotEqual(t, forkResultFileID(t, step1[0]), forkResultFileID(t, step2[0]),
			"a provider call ID that comes back in a later step is a new call")
		require.Len(t, f.chatFiles(ctx, t, f.chat.ID), 2)

		other := f.newChat(t, f.owner.ID, f.chat.WorkspaceID.UUID, f.chat.LastModelConfigID)
		otherStep := forkRunToolStep(ctx, t, f.tools(other), other.ID, 1, calls)
		otherID := forkResultFileID(t, otherStep[0])
		require.NotEqual(t, forkResultFileID(t, step1[0]), otherID)
		require.Equal(t, []uuid.UUID{otherID}, forkFileIDs(f.chatFiles(ctx, t, other.ID)))
		require.Len(t, f.chatFiles(ctx, t, f.chat.ID), 2)
	})

	t.Run("EvictedFileIsNotStoredAgain", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		f := newForkFileReplayFixture(t)
		f.setFile("/tmp/build.log", []byte("build output"))
		attach := func(id string) []fantasy.ToolCallContent {
			return []fantasy.ToolCallContent{forkFileCall(id, "attach_file", `{"path":"/tmp/build.log"}`)}
		}
		first := forkRunToolStep(ctx, t, f.tools(f.chat), f.chat.ID, 1, attach("call-old"))
		evicted := forkResultFileID(t, first[0])
		for i := range storeChatAttachmentTestCap {
			forkRunToolStep(ctx, t, f.tools(f.chat), f.chat.ID, int64(i+2), attach(fmt.Sprintf("call-%d", i)))
		}
		before := forkFileIDs(f.chatFiles(ctx, t, f.chat.ID))
		require.Len(t, before, storeChatAttachmentTestCap)
		require.NotContains(t, before, evicted)

		reads := f.readCount()
		replay := forkExecuteToolStep(ctx, t, f.tools(f.chat), f.chat.ID, 1, attach("call-old"))
		require.Contains(t, forkResultError(t, replay[0]), "removed from the chat")
		require.Equal(t, reads, f.readCount())
		require.Equal(t, before, forkFileIDs(f.chatFiles(ctx, t, f.chat.ID)),
			"the replay neither stores the file again nor evicts another one")
	})

	t.Run("RecordOfAnotherChatFileIsRefused", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		f := newForkFileReplayFixture(t)
		f.setFile("/tmp/build.log", []byte("build output"))
		calls := []fantasy.ToolCallContent{forkFileCall("call-x", "attach_file", `{"path":"/tmp/build.log"}`)}

		other := f.newChat(t, f.owner.ID, f.chat.WorkspaceID.UUID, f.chat.LastModelConfigID)
		otherFile := forkResultFileID(t, forkRunToolStep(ctx, t, f.tools(other), other.ID, 1, calls)[0])
		_, err := f.rawDB.ExecContext(ctx,
			"INSERT INTO chat_tool_call_files (chat_id, tool_call_id, file_id) VALUES ($1, $2, $3)",
			f.chat.ID, chattool.ToolCallID(f.chat.ID, 1, "call-x"), otherFile)
		require.NoError(t, err)

		reads := f.readCount()
		replay := forkExecuteToolStep(ctx, t, f.tools(f.chat), f.chat.ID, 1, calls)
		require.Contains(t, forkResultError(t, replay[0]), "no longer belongs to this chat")
		require.Equal(t, reads, f.readCount())
		require.Empty(t, f.chatFiles(ctx, t, f.chat.ID), "the file is not linked to this chat")
		require.Equal(t, []uuid.UUID{otherFile}, forkFileIDs(f.chatFiles(ctx, t, other.ID)))
	})

	t.Run("ConcurrentRunsAtCapStoreOnce", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		f := newForkFileReplayFixture(t)
		f.setFile("/tmp/build.log", []byte("build output"))
		var existing []uuid.UUID
		for i := range storeChatAttachmentTestCap {
			existing = append(existing, insertLinkedChatFile(ctx, t, f.db, f.chat.ID, f.owner.ID, f.orgID,
				fmt.Sprintf("existing-%02d.txt", i), "text/plain", []byte("existing")))
		}

		// Hold the first run inside its link, under the chat row lock, so the
		// second run waits for that lock while the first is uncommitted.
		lockKey := int64(uuid.New().ID())
		_, err := f.rawDB.ExecContext(ctx, fmt.Sprintf(`
CREATE FUNCTION test_block_chat_file_link() RETURNS trigger AS $$
BEGIN
	PERFORM pg_advisory_xact_lock(%d);
	RETURN NEW;
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER test_block_chat_file_link
BEFORE INSERT ON chat_file_links
FOR EACH ROW EXECUTE FUNCTION test_block_chat_file_link();
`, lockKey))
		require.NoError(t, err)
		barrierConn, err := f.rawDB.Conn(ctx)
		require.NoError(t, err)
		barrierReleased := false
		t.Cleanup(func() {
			if !barrierReleased {
				_, _ = barrierConn.ExecContext(context.Background(), "SELECT pg_advisory_unlock($1)", lockKey)
			}
			_ = barrierConn.Close()
		})
		_, err = barrierConn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", lockKey)
		require.NoError(t, err)

		tool := f.tools(f.chat)[0]
		callCtx := workspacesdk.WithToolCallID(ctx, chattool.ToolCallID(f.chat.ID, 1, "call-attach"))
		call := fantasy.ToolCall{ID: "call-attach", Name: "attach_file", Input: `{"path":"/tmp/build.log"}`}
		type runResult struct {
			resp fantasy.ToolResponse
			err  error
		}
		results := make(chan runResult, 2)
		for range 2 {
			go func() {
				resp, err := tool.Run(callCtx, call)
				results <- runResult{resp: resp, err: err}
			}()
		}

		testutil.Eventually(ctx, t, func(ctx context.Context) bool {
			var linkWaits, chatLockWaits int
			err := f.rawDB.QueryRowContext(ctx, `
SELECT
	COUNT(*) FILTER (
		WHERE query LIKE '%-- name: LinkChatFilesAfterLock%'
		AND wait_event = 'advisory'
	),
	COUNT(*) FILTER (
		WHERE query LIKE '%-- name: LockChatByID%'
		AND wait_event_type = 'Lock'
	)
FROM pg_stat_activity
WHERE datname = current_database()
	AND pid <> pg_backend_pid()
`).Scan(&linkWaits, &chatLockWaits)
			return err == nil && linkWaits == 1 && chatLockWaits == 1
		}, testutil.IntervalFast, "wait for the second run to wait on the chat lock of the first")
		require.NoError(t, ctx.Err())

		_, err = barrierConn.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", lockKey)
		barrierReleased = true
		require.NoError(t, err)

		var responses []fantasy.ToolResponse
		for range 2 {
			select {
			case r := <-results:
				require.NoError(t, r.err)
				require.False(t, r.resp.IsError, r.resp.Content)
				responses = append(responses, r.resp)
			case <-ctx.Done():
				require.Failf(t, "tool run did not finish", "context ended: %v", ctx.Err())
			}
		}
		require.Equal(t, responses[0], responses[1])
		var out struct {
			FileID uuid.UUID `json:"file_id"`
		}
		require.NoError(t, json.Unmarshal([]byte(responses[0].Content), &out))

		// One file took one slot and evicted only the oldest attachment.
		require.ElementsMatch(t, []uuid.UUID{existing[1], existing[2], out.FileID},
			forkFileIDs(f.chatFiles(ctx, t, f.chat.ID)))
		var fileCount int
		require.NoError(t, f.rawDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM chat_files").Scan(&fileCount))
		require.Equal(t, storeChatAttachmentTestCap, fileCount, "the second run rolled back its file")
		require.Equal(t, 1, f.recordCount(ctx, t, f.chat.ID))
	})

	t.Run("ChatDeleteRemovesRecords", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		f := newForkFileReplayFixture(t)
		f.setFile("/tmp/build.log", []byte("build output"))
		calls := []fantasy.ToolCallContent{forkFileCall("call-attach", "attach_file", `{"path":"/tmp/build.log"}`)}
		forkRunToolStep(ctx, t, f.tools(f.chat), f.chat.ID, 1, calls)
		require.Equal(t, 1, f.recordCount(ctx, t, f.chat.ID))

		_, err := f.rawDB.ExecContext(ctx, "DELETE FROM chats WHERE id = $1", f.chat.ID)
		require.NoError(t, err)
		require.Zero(t, f.recordCount(ctx, t, f.chat.ID))
	})

	t.Run("NoToolCallIDStoresAgain", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		f := newForkFileReplayFixture(t)
		f.setFile("/tmp/build.log", []byte("build output"))
		tool := f.tools(f.chat)[0]
		call := fantasy.ToolCall{ID: "call-attach", Name: "attach_file", Input: `{"path":"/tmp/build.log"}`}
		for range 2 {
			resp, err := tool.Run(ctx, call)
			require.NoError(t, err)
			require.False(t, resp.IsError, resp.Content)
		}
		// Without a tool call ID the call runs at least once, as before.
		require.Len(t, f.chatFiles(ctx, t, f.chat.ID), 2)
		require.Zero(t, f.recordCount(ctx, t, f.chat.ID))
	})

	t.Run("ExperimentOffStoresAgain", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		f := newForkFileReplayFixture(t)
		f.server.experiments = nil
		f.setFile("/tmp/build.log", []byte("build output"))
		calls := []fantasy.ToolCallContent{forkFileCall("call-attach", "attach_file", `{"path":"/tmp/build.log"}`)}
		forkRunToolStep(ctx, t, f.tools(f.chat), f.chat.ID, 1, calls)
		forkRunToolStep(ctx, t, f.tools(f.chat), f.chat.ID, 1, calls)
		require.Len(t, f.chatFiles(ctx, t, f.chat.ID), 2)
		require.Zero(t, f.recordCount(ctx, t, f.chat.ID))
	})
}
