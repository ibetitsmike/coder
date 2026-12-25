package chatd

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	fantasyanthropic "charm.land/fantasy/providers/anthropic"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

const (
	forkAttachPath  = "/tmp/build.log"
	forkAttachInput = `{"path":"` + forkAttachPath + `"}`
	forkAttachPlan  = "/home/coder/.coder/plans/PLAN-replay.md"
	forkAttachPNG   = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGP4n539HwAHFwLVF8kc1wAAAABJRU5ErkJggg=="
)

// forkAttachConn serves one workspace file to attach_file and propose_plan,
// and screenshots to the computer tool. Its first read_file waits for its
// context to end.
type forkAttachConn struct {
	*forkCLIStopConn

	mu      sync.Mutex
	content string
	gone    bool
}

func newForkAttachConn(content string) *forkAttachConn {
	return &forkAttachConn{forkCLIStopConn: newForkCLIStopConn(), content: content}
}

func (c *forkAttachConn) set(content string, gone bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.content, c.gone = content, gone
}

func (c *forkAttachConn) ReadFile(_ context.Context, path string, _, _ int64) (io.ReadCloser, string, error) {
	c.record("attach " + path)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gone {
		return nil, "", os.ErrNotExist
	}
	return io.NopCloser(strings.NewReader(c.content)), "text/plain", nil
}

func (*forkAttachConn) ExecuteDesktopAction(context.Context, workspacesdk.DesktopAction) (workspacesdk.DesktopActionResponse, error) {
	return workspacesdk.DesktopActionResponse{ScreenshotData: forkAttachPNG}, nil
}

// TestForkAttachFileReplayServerStop stops the server after attach_file
// stored its file and while another call of the step still runs, as a deploy
// does. The next server runs the step again and finishes it, and the chat
// holds the file once. It runs on a turn of the Bash CLI, beside a bash
// call, and on a turn with the flat tools, as in a computer use chat.
func TestForkAttachFileReplayServerStop(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		flat    bool
		sibling []chattest.AnthropicChunk
	}{
		{name: "BashCLI", sibling: forkCLIBashStep(t, forkCLILiteralRead)},
		{name: "FlatTools", flat: true, sibling: chattest.AnthropicToolCallChunks("read_file", `{"path":"/tmp/a.txt"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conn := newForkAttachConn("build output\n")
			opts := forkCLIParkOptions{
				authz:    true,
				conn:     conn,
				ready:    true,
				noSource: tc.flat,
				steps: [][]chattest.AnthropicChunk{forkCLITwoCallStep(
					chattest.AnthropicToolCallChunks("attach_file", forkAttachInput), tc.sibling)},
			}
			if !tc.flat {
				opts.control = forkCLIControlScope()
			}
			f := newForkCLIParkFixture(t, opts)
			files := func() []database.GetChatFileMetadataByChatIDRow {
				rows, err := f.store.db.GetChatFileMetadataByChatID(f.ctx, f.chat.ID)
				require.NoError(t, err)
				return rows
			}
			testutil.RequireReceive(f.ctx, t, conn.started)
			testutil.Eventually(f.ctx, t, func(context.Context) bool { return len(files()) == 1 }, testutil.IntervalFast)
			stored := files()[0].ID
			f.stop(t)
			require.Empty(t, f.toolParts(t, codersdk.ChatMessagePartTypeToolResult), "the stopped step commits nothing")

			f.server = f.serve()
			f.wait(t, database.ChatStatusWaiting)
			results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
			require.Len(t, results, 2)
			require.False(t, results[0].IsError, string(results[0].Result))
			require.Equal(t, stored, forkAttachFileID(t, string(results[0].Result)))
			require.Len(t, files(), 1, "the replay stores no second file")
			require.Equal(t, stored, files()[0].ID)
			require.Equal(t, 2, strings.Count(strings.Join(conn.recorded(), "\n"), "attach "), "attach_file ran on both servers")
		})
	}
}

// TestForkAttachFileReplayLiteral stops the server while a literal
// `coder tool attach_file` runs and its file is already stored. The call is
// replay safe, so the next server runs it again and gets the stored file.
func TestForkAttachFileReplayLiteral(t *testing.T) {
	t.Parallel()
	stored := make(chan string, 1)
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		conn:    newForkAttachConn("build output\n"),
		ready:   true,
		control: forkCLIControlScope(),
		steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, "coder tool attach_file --path "+forkAttachPath)},
		wrapControl: func(tool fantasy.AgentTool) fantasy.AgentTool {
			if tool.Info().Name != attachFileToolName {
				return tool
			}
			return forkCLIStubTool{AgentTool: tool, run: func(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
				resp, err := tool.Run(ctx, call)
				select {
				case stored <- resp.Content:
					<-ctx.Done()
					return fantasy.ToolResponse{}, ctx.Err()
				default:
					return resp, err
				}
			}}
		},
	})
	testutil.Eventually(f.ctx, t, func(context.Context) bool { return len(stored) == 1 }, testutil.IntervalFast)
	f.stop(t)
	requireForkCLIReleased(t, f.stopped(t))

	f.server = f.serve()
	f.wait(t, database.ChatStatusWaiting)
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 1)
	var result forkCLIBashResult
	require.NoError(t, json.Unmarshal(results[0].Result, &result))
	require.True(t, result.Success, result.Output)
	require.Len(t, result.Attachments, 1)
	id := forkAttachFileID(t, testutil.RequireReceive(f.ctx, t, stored))
	require.Equal(t, id, *result.Attachments[0].FileID)
	files, err := f.store.db.GetChatFileMetadataByChatID(f.ctx, f.chat.ID)
	require.NoError(t, err)
	require.Len(t, files, 1)
}

func forkAttachFileID(t *testing.T, result string) uuid.UUID {
	t.Helper()
	var out struct {
		FileID uuid.UUID `json:"file_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(result), &out), result)
	require.NotEqual(t, uuid.Nil, out.FileID, result)
	return out.FileID
}

type forkAttachFixture struct {
	ctx    context.Context
	db     database.Store
	sqlDB  *sql.DB
	server *Server
	chat   database.Chat
	orgID  uuid.UUID
	conn   *forkAttachConn
	clock  *quartz.Mock
}

func newForkAttachFixture(t *testing.T) *forkAttachFixture {
	t.Helper()
	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	user, _, model := seedInternalChatDeps(t, db)
	workspace, _, _ := seedWorkspaceBinding(t, db, user.ID)
	return &forkAttachFixture{
		ctx:    chatdTestContext(t),
		db:     db,
		sqlDB:  sqlDB,
		server: newStoreChatAttachmentTestServer(db),
		orgID:  workspace.OrganizationID,
		conn:   newForkAttachConn("build output\n"),
		clock:  quartz.NewMock(t),
		chat: dbgen.Chat(t, db, database.Chat{
			OrganizationID:    workspace.OrganizationID,
			OwnerID:           user.ID,
			WorkspaceID:       uuid.NullUUID{UUID: workspace.ID, Valid: true},
			LastModelConfigID: model.ID,
		}),
	}
}

// step runs calls as the step of message messageID, on tools that a new
// server built. A second run with the same arguments is a replay.
func (f *forkAttachFixture) step(t *testing.T, messageID int64, calls ...fantasy.ToolCallContent) []fantasy.ToolResultContent {
	t.Helper()
	chat := f.chat
	store := f.server.newStoreChatAttachmentFunc(&turnWorkspaceContext{chatStateMu: &sync.Mutex{}, currentChat: &chat})
	conn := func(context.Context) (workspacesdk.AgentConn, error) { return f.conn, nil }
	planPath := func(context.Context) (string, string, error) { return forkAttachPlan, "/home/coder", nil }
	geometry := workspacesdk.DefaultDesktopGeometry()
	return forkExecuteToolStep(f.ctx, t, []fantasy.AgentTool{
		chattool.AttachFile(chattool.AttachFileOptions{GetWorkspaceConn: conn, StoreFile: store}),
		chattool.ProposePlan(chattool.ProposePlanOptions{GetWorkspaceConn: conn, ResolvePlanPath: planPath, StoreFile: store, IsPlanTurn: true}),
		chattool.NewComputerUseTool(codersdk.ChatComputerUseProviderAnthropic, fantasyanthropic.ComputerUse20251124,
			geometry.DeclaredWidth, geometry.DeclaredHeight, conn, store, f.clock, testutil.Logger(t)),
	}, f.chat.ID, messageID, calls)
}

func (f *forkAttachFixture) fileIDs(t *testing.T) []uuid.UUID {
	t.Helper()
	rows, err := f.db.GetChatFileMetadataByChatID(f.ctx, f.chat.ID)
	require.NoError(t, err)
	ids := make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	return ids
}

func forkAttachCall(id string) fantasy.ToolCallContent {
	return fantasy.ToolCallContent{ToolCallID: id, ToolName: "attach_file", Input: forkAttachInput}
}

func forkAttachText(t *testing.T, result fantasy.ToolResultContent) string {
	t.Helper()
	text, ok := result.Result.(fantasy.ToolResultOutputContentText)
	require.True(t, ok, "%s: %v", result.ToolName, result.Result)
	return text.Text
}

// TestForkAttachmentReplay runs steps with native tools that store files
// again, as the next server does when the results of a step were lost.
func TestForkAttachmentReplay(t *testing.T) {
	t.Parallel()

	t.Run("DistinctCalls", func(t *testing.T) {
		t.Parallel()
		f := newForkAttachFixture(t)
		calls := []fantasy.ToolCallContent{forkAttachCall("a"), forkAttachCall("b")}
		first := f.step(t, 1, calls...)
		require.Equal(t, first, f.step(t, 1, calls...))
		later := f.step(t, 2, forkAttachCall("a"))
		require.ElementsMatch(t, []uuid.UUID{
			forkAttachFileID(t, forkAttachText(t, first[0])),
			forkAttachFileID(t, forkAttachText(t, first[1])),
			forkAttachFileID(t, forkAttachText(t, later[0])),
		}, f.fileIDs(t), "each call has its own file, and so has a later step with the same provider ID")
	})

	t.Run("AttachmentLimit", func(t *testing.T) {
		t.Parallel()
		f := newForkAttachFixture(t)
		var existing []uuid.UUID
		for range storeChatAttachmentTestCap {
			existing = append(existing, insertLinkedChatFile(f.ctx, t, f.db, f.chat.ID, f.chat.OwnerID, f.orgID, "old.txt", "text/plain", []byte("old")))
		}
		first := f.step(t, 1, forkAttachCall("a"))
		want := append(existing[1:], forkAttachFileID(t, forkAttachText(t, first[0])))
		require.ElementsMatch(t, want, f.fileIDs(t))
		require.Equal(t, first, f.step(t, 1, forkAttachCall("a")))
		require.ElementsMatch(t, want, f.fileIDs(t), "the replay pushes out no file")
	})

	t.Run("ChangedSource", func(t *testing.T) {
		t.Parallel()
		f := newForkAttachFixture(t)
		first := f.step(t, 1, forkAttachCall("a"))
		f.conn.set("another and longer build output\n", false)
		require.Equal(t, first, f.step(t, 1, forkAttachCall("a")), "the result has the size of the stored file")
		file, err := f.db.GetChatFileByID(f.ctx, forkAttachFileID(t, forkAttachText(t, first[0])))
		require.NoError(t, err)
		require.Equal(t, "build output\n", string(file.Data))
		require.Len(t, f.fileIDs(t), 1)
	})

	t.Run("SourceGone", func(t *testing.T) {
		t.Parallel()
		f := newForkAttachFixture(t)
		first := f.step(t, 1, forkAttachCall("a"))
		f.conn.set("", true)
		replay := f.step(t, 1, forkAttachCall("a"))
		failed, ok := replay[0].Result.(fantasy.ToolResultOutputContentError)
		require.True(t, ok, "%v", replay[0].Result)
		require.ErrorContains(t, failed.Error, os.ErrNotExist.Error())
		require.Equal(t, []uuid.UUID{forkAttachFileID(t, forkAttachText(t, first[0]))}, f.fileIDs(t))
	})

	t.Run("ProposePlan", func(t *testing.T) {
		t.Parallel()
		f := newForkAttachFixture(t)
		call := fantasy.ToolCallContent{ToolCallID: "a", ToolName: "propose_plan", Input: `{"path":"` + forkAttachPlan + `"}`}
		first := f.step(t, 1, call)
		require.Equal(t, first, f.step(t, 1, call))
		require.Equal(t, []uuid.UUID{forkAttachFileID(t, forkAttachText(t, first[0]))}, f.fileIDs(t))
	})

	// The model gets the new screenshot of a replay, so the chat stores it.
	t.Run("ScreenshotStoresEachRun", func(t *testing.T) {
		t.Parallel()
		f := newForkAttachFixture(t)
		call := fantasy.ToolCallContent{ToolCallID: "a", ToolName: "computer", Input: `{"action":"screenshot"}`}
		f.step(t, 1, call)
		f.clock.Advance(time.Second)
		f.step(t, 1, call)
		require.Len(t, f.fileIDs(t), 2)
	})

	// Both runs of one call are in their transactions at the same time: the
	// first waits for the chat row, and the second for the file of the first.
	t.Run("ConcurrentRuns", func(t *testing.T) {
		t.Parallel()
		f := newForkAttachFixture(t)
		lock, err := f.sqlDB.BeginTx(f.ctx, nil)
		require.NoError(t, err)
		defer func() { _ = lock.Rollback() }()
		_, err = lock.ExecContext(f.ctx, "SELECT id FROM chats WHERE id = $1 FOR UPDATE", f.chat.ID)
		require.NoError(t, err)

		ctx := workspacesdk.WithToolCallID(f.ctx, uuid.New())
		type run struct {
			file chattool.AttachmentMetadata
			err  error
		}
		runs := make(chan run, 2)
		for range 2 {
			go func() {
				file, err := f.server.storeChatAttachment(ctx, f.chat, "build.log", forkAttachPath, []byte("build output\n"))
				runs <- run{file, err}
			}()
		}
		testutil.Eventually(f.ctx, t, func(ctx context.Context) bool {
			var onChat, onFile int
			err := f.sqlDB.QueryRowContext(ctx, `
SELECT COUNT(*) FILTER (WHERE query LIKE '%-- name: LockChatByID%'),
	COUNT(*) FILTER (WHERE query LIKE '%-- name: InsertChatFileIfAbsent%')
FROM pg_stat_activity
WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&onChat, &onFile)
			return err == nil && onChat == 1 && onFile == 1
		}, testutil.IntervalFast)
		require.NoError(t, lock.Rollback())

		first, second := testutil.RequireReceive(f.ctx, t, runs), testutil.RequireReceive(f.ctx, t, runs)
		require.NoError(t, first.err)
		require.NoError(t, second.err)
		require.Equal(t, first.file, second.file)
		require.Equal(t, []uuid.UUID{first.file.FileID}, f.fileIDs(t))
	})
}

// TestForkAttachmentReplayForeignFile finds a file with the ID of the call
// that the chat may not reuse. The call fails and links nothing.
func TestForkAttachmentReplayForeignFile(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// change makes the row foreign before it is stored, and link links
		// it to another chat.
		change func(t *testing.T, f *forkAttachFixture, file *forkdb.InsertChatFileIfAbsentParams)
		link   bool
	}{
		{name: "Owner", change: func(t *testing.T, f *forkAttachFixture, file *forkdb.InsertChatFileIfAbsentParams) {
			file.OwnerID = dbgen.User(t, f.db, database.User{}).ID
		}},
		{name: "Organization", change: func(t *testing.T, f *forkAttachFixture, file *forkdb.InsertChatFileIfAbsentParams) {
			file.OrganizationID = dbgen.Organization(t, f.db, database.Organization{}).ID
		}},
		{name: "Chat", link: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newForkAttachFixture(t)
			ctx := workspacesdk.WithToolCallID(f.ctx, uuid.New())
			id, ok := forkAttachmentFileID(ctx, f.chat.ID, forkAttachPath)
			require.True(t, ok)
			file := forkdb.InsertChatFileIfAbsentParams{
				ID: id, OwnerID: f.chat.OwnerID, OrganizationID: f.orgID, Name: "a.txt", Mimetype: "text/plain", Data: []byte("foreign"),
			}
			if tc.change != nil {
				tc.change(t, f, &file)
			}
			fdb, err := forkdb.From(f.db)
			require.NoError(t, err)
			_, err = fdb.InsertChatFileIfAbsent(ctx, file)
			require.NoError(t, err)
			if tc.link {
				other := dbgen.Chat(t, f.db, database.Chat{
					OrganizationID: f.orgID, OwnerID: f.chat.OwnerID, LastModelConfigID: f.chat.LastModelConfigID,
				})
				require.NoError(t, chatstate.LinkFiles(ctx, f.db, other.ID, []uuid.UUID{id}, storeChatAttachmentTestCap))
			}
			_, err = f.server.storeChatAttachment(ctx, f.chat, "build.log", forkAttachPath, []byte("build output\n"))
			require.ErrorIs(t, err, chatstate.ErrChatFileUnavailable)
			require.Empty(t, f.fileIDs(t))
		})
	}
}
