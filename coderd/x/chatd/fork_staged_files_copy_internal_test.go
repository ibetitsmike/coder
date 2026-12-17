package chatd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

const stagedFileTestHome = "/home/coder"

// fakeStagedFileConn is a workspace agent that keeps the files written to
// it. onWrite runs after the body was read and before the file is kept; an
// error from it fails the write after the agent received the bytes, like a
// reply lost on the way back. When readLimit is set, the agent reads at
// most that many bytes and keeps them. Any other AgentConn call panics.
type fakeStagedFileConn struct {
	workspacesdk.AgentConn

	mu        sync.Mutex
	files     map[string][]byte
	writes    int
	readLimit int64
	onWrite   func(ctx context.Context, path string) error
}

func (*fakeStagedFileConn) LS(_ context.Context, _ string, req workspacesdk.LSRequest) (workspacesdk.LSResponse, error) {
	if req.Relativity != workspacesdk.LSRelativityHome {
		return workspacesdk.LSResponse{}, xerrors.Errorf("unexpected relativity %q", req.Relativity)
	}
	return workspacesdk.LSResponse{AbsolutePathString: stagedFileTestHome}, nil
}

func (c *fakeStagedFileConn) WriteFile(ctx context.Context, path string, body io.Reader) error {
	c.mu.Lock()
	c.writes++
	onWrite := c.onWrite
	if c.readLimit > 0 {
		body = io.LimitReader(body, c.readLimit)
	}
	c.mu.Unlock()
	data, err := io.ReadAll(body)
	if err != nil {
		// The agent removes its temporary file and keeps nothing.
		return err
	}
	if onWrite != nil {
		if err := onWrite(ctx, path); err != nil {
			return err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.files[path] = data
	return nil
}

func (c *fakeStagedFileConn) snapshot() (map[string][]byte, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	files := make(map[string][]byte, len(c.files))
	for path, data := range c.files {
		files[path] = data
	}
	return files, c.writes
}

// stagedFileHarness holds a chat with staged files and a server whose
// agent connections reach conn.
type stagedFileHarness struct {
	f         *workerTestFixture
	fdb       forkdb.Store
	server    *Server
	chat      database.Chat
	messageID int64
	conn      *fakeStagedFileConn
	agentID   uuid.UUID
	dials     int
}

// newStagedFileHarness returns a harness whose chat is bound to a
// workspace.
func newStagedFileHarness(t *testing.T, opts ...internalTestServerOpt) *stagedFileHarness {
	t.Helper()
	h := newUnboundStagedFileHarness(t, opts...)
	h.bind(t)
	return h
}

func newUnboundStagedFileHarness(t *testing.T, opts ...internalTestServerOpt) *stagedFileHarness {
	t.Helper()
	f := newWorkerTestFixture(t)
	fdb, err := forkdb.From(f.db)
	require.NoError(t, err)
	chat := f.createWakeupChat(t)
	h := &stagedFileHarness{
		f:    f,
		fdb:  fdb,
		chat: chat,
		conn: &fakeStagedFileConn{files: map[string][]byte{}},
	}
	messages, err := f.db.GetChatMessagesByChatID(testutil.Context(t, testutil.WaitShort), database.GetChatMessagesByChatIDParams{ChatID: chat.ID})
	require.NoError(t, err)
	require.NotEmpty(t, messages)
	h.messageID = messages[0].ID

	h.server = newUnstartedServer(t, f.pubsub, f.db, opts...)
	h.server.agentConnFn = func(_ context.Context, agentID uuid.UUID) (workspacesdk.AgentConn, func(), error) {
		h.dials++
		if agentID != h.agentID {
			return nil, nil, xerrors.Errorf("dial of unexpected agent %s", agentID)
		}
		return h.conn, func() {}, nil
	}
	return h
}

// bind binds the chat to a new workspace with one agent and returns the
// workspace.
func (h *stagedFileHarness) bind(t *testing.T) uuid.UUID {
	t.Helper()
	workspace, _, agent := h.f.bindProcessWorkspace(t, h.chat)
	h.agentID = agent.ID
	return workspace.ID
}

func stagedTestBytes(size int) []byte {
	data := make([]byte, size)
	_, _ = rand.New(rand.NewSource(int64(size))).Read(data) //nolint:gosec // Synthetic test bytes.
	return data
}

// stage uploads data as a staged file of the chat and submits it with the
// first message of the chat.
func (h *stagedFileHarness) stage(t *testing.T, name string, data []byte) forkdb.ChatStagedFile {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitLong)
	file, err := ReserveStagedFile(ctx, h.f.db, h.chat.ID, name, "application/octet-stream", int64(len(data)))
	require.NoError(t, err)
	file, err = WriteStagedFile(ctx, h.fdb, file, bytes.NewReader(data))
	require.NoError(t, err)
	ids, err := h.fdb.SubmitChatStagedFiles(ctx, forkdb.SubmitChatStagedFilesParams{
		MessageID: h.messageID,
		ChatID:    h.chat.ID,
		Ids:       []uuid.UUID{file.ID},
	})
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{file.ID}, ids)
	return h.get(t, file)
}

func (h *stagedFileHarness) get(t *testing.T, file forkdb.ChatStagedFile) forkdb.ChatStagedFile {
	t.Helper()
	current, err := h.fdb.GetChatStagedFile(testutil.Context(t, testutil.WaitShort), forkdb.GetChatStagedFileParams{ID: file.ID, ChatID: file.ChatID})
	require.NoError(t, err)
	return current
}

func (h *stagedFileHarness) chunkCount(t *testing.T, file forkdb.ChatStagedFile) int {
	t.Helper()
	var count int
	require.NoError(t, h.f.sqlDB.QueryRowContext(testutil.Context(t, testutil.WaitShort),
		"SELECT count(*) FROM chat_staged_file_chunks WHERE staged_file_id = $1", file.ID).Scan(&count))
	return count
}

func (h *stagedFileHarness) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	_, err := h.f.sqlDB.ExecContext(testutil.Context(t, testutil.WaitShort), query, args...)
	require.NoError(t, err)
}

func (h *stagedFileHarness) copy(t *testing.T, file forkdb.ChatStagedFile) (string, error) {
	t.Helper()
	return h.server.copyStagedFile(testutil.Context(t, testutil.WaitLong), h.fdb, h.agentID, file)
}

func stagedTestPath(chatID uuid.UUID, file forkdb.ChatStagedFile) string {
	return fmt.Sprintf("%s/.coder/chats/%s/files/%s-%s", stagedFileTestHome, chatID, file.ID, file.Name)
}

func TestCopyStagedFile(t *testing.T) {
	t.Parallel()

	// Two full chunks and a partial one.
	const size = 2*StagedFileChunkBytes + StagedFileChunkBytes/2 + 7

	t.Run("ExactBytesAndPath", func(t *testing.T) {
		t.Parallel()
		h := newStagedFileHarness(t)
		data := stagedTestBytes(size)
		file := h.stage(t, "report.bin", data)

		path, err := h.copy(t, file)
		require.NoError(t, err)
		require.Equal(t, stagedTestPath(h.chat.ID, file), path)
		files, writes := h.conn.snapshot()
		require.Equal(t, 1, writes)
		require.Len(t, files, 1)
		require.True(t, bytes.Equal(data, files[path]), "the workspace holds the exact bytes")
		require.Equal(t, 3, h.chunkCount(t, file), "a copy keeps the stored bytes")
	})

	// A second copy of the same file writes the same path, so it replaces
	// what the first one wrote instead of leaving a second file.
	t.Run("SamePathAgain", func(t *testing.T) {
		t.Parallel()
		h := newStagedFileHarness(t)
		data := stagedTestBytes(size)
		file := h.stage(t, "report.bin", data)
		other := h.stage(t, "report.bin", stagedTestBytes(10))

		first, err := h.copy(t, file)
		require.NoError(t, err)
		second, err := h.copy(t, file)
		require.NoError(t, err)
		require.Equal(t, first, second)
		otherPath, err := h.copy(t, other)
		require.NoError(t, err)
		require.NotEqual(t, first, otherPath, "files with one name get their own paths")

		files, writes := h.conn.snapshot()
		require.Equal(t, 3, writes)
		require.Len(t, files, 2)
		require.True(t, bytes.Equal(data, files[first]))
	})

	t.Run("CorruptBytes", func(t *testing.T) {
		t.Parallel()
		h := newStagedFileHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(size))
		h.exec(t, "UPDATE chat_staged_file_chunks SET data = $1 WHERE staged_file_id = $2 AND seq = 1",
			make([]byte, StagedFileChunkBytes), file.ID)

		_, err := h.copy(t, file)
		require.ErrorIs(t, err, errStagedFileCorrupt)
		files, writes := h.conn.snapshot()
		require.Equal(t, 1, writes)
		require.Empty(t, files, "the agent keeps no damaged file")
	})

	t.Run("MissingChunk", func(t *testing.T) {
		t.Parallel()
		h := newStagedFileHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(size))
		h.exec(t, "DELETE FROM chat_staged_file_chunks WHERE staged_file_id = $1 AND seq = 2", file.ID)

		_, err := h.copy(t, file)
		require.ErrorIs(t, err, errStagedFileCorrupt)
		files, _ := h.conn.snapshot()
		require.Empty(t, files)
	})

	// The agent answers before it read the whole body. The copy fails.
	t.Run("AgentStopsReading", func(t *testing.T) {
		t.Parallel()
		h := newStagedFileHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(size))
		h.conn.readLimit = StagedFileChunkBytes

		_, err := h.copy(t, file)
		require.ErrorContains(t, err, "did not read the whole file")
	})

	t.Run("DialFails", func(t *testing.T) {
		t.Parallel()
		h := newStagedFileHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(10))

		_, err := h.server.copyStagedFile(testutil.Context(t, testutil.WaitLong), h.fdb, uuid.New(), file)
		require.ErrorContains(t, err, "connect to workspace agent")
		_, writes := h.conn.snapshot()
		require.Zero(t, writes)
	})
}

func TestRenewStagedFileLease(t *testing.T) {
	t.Parallel()

	// claim leases the staged file of a new harness and returns it with
	// a renewal that runs until the test ends.
	claim := func(t *testing.T) (*stagedFileHarness, forkdb.ChatStagedFile, context.Context, *quartz.Mock) {
		t.Helper()
		clock := quartz.NewMock(t)
		h := newStagedFileHarness(t, withInternalTestServerClock(clock))
		h.stage(t, "report.bin", stagedTestBytes(10))
		ctx := testutil.Context(t, testutil.WaitLong)
		file, err := h.fdb.ClaimChatStagedFile(ctx, forkdb.ClaimChatStagedFileParams{
			ChatID:       h.chat.ID,
			AttemptID:    uuid.New(),
			LeaseSeconds: stagedFileLeaseSeconds,
		})
		require.NoError(t, err)

		trap := clock.Trap().NewTicker("chatd", "staged-files", "renew")
		defer trap.Close()
		renewCtx, cancel := context.WithCancelCause(ctx)
		t.Cleanup(func() { cancel(nil) })
		stop := h.server.renewStagedFileLease(renewCtx, h.fdb, file, cancel)
		t.Cleanup(stop)
		trap.MustWait(ctx).MustRelease(ctx)
		return h, file, renewCtx, clock
	}
	// tick advances the clock until the renewal ticker fired once.
	tick := func(t *testing.T, clock *quartz.Mock) {
		t.Helper()
		ctx := testutil.Context(t, testutil.WaitShort)
		for advanced := time.Duration(0); advanced < stagedFileLeaseRenewInterval; {
			d, w := clock.AdvanceNext()
			w.MustWait(ctx)
			advanced += d
		}
	}

	t.Run("Renews", func(t *testing.T) {
		t.Parallel()
		h, file, renewCtx, clock := claim(t)
		h.exec(t, "UPDATE chat_staged_files SET lease_expires_at = clock_timestamp() + interval '5 seconds' WHERE id = $1", file.ID)

		tick(t, clock)
		ctx := testutil.Context(t, testutil.WaitShort)
		testutil.Eventually(ctx, t, func(context.Context) bool {
			current := h.get(t, file)
			return current.LeaseExpiresAt.Valid && time.Until(current.LeaseExpiresAt.Time) > 30*time.Second
		}, testutil.IntervalFast)
		require.NoError(t, renewCtx.Err())
	})

	// The lease ended before the renewal. The renewal cancels the attempt
	// instead of extending a lease another attempt may claim.
	t.Run("Lost", func(t *testing.T) {
		t.Parallel()
		h, file, renewCtx, clock := claim(t)
		h.exec(t, "UPDATE chat_staged_files SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE id = $1", file.ID)

		tick(t, clock)
		testutil.TryReceive(testutil.Context(t, testutil.WaitShort), t, renewCtx.Done())
		require.ErrorIs(t, context.Cause(renewCtx), errStagedFileLeaseLost)
		require.True(t, h.get(t, file).LeaseExpiresAt.Time.Before(time.Now()))
	})
}
