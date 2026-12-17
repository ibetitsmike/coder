package chatd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatfiles"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

const stagedFileTestHome = "/home/coder"

// fakeStagedFileConn is a workspace agent that keeps the files uploaded
// to it. Like the agent, it publishes an upload under a name no file holds
// yet and adds a suffix when the name is taken. onWrite runs after the body
// was read and before the file is kept; an error from it fails the upload
// after the agent received the bytes, like a reply lost on the way back.
// When readLimit is set, the agent reads at most that many bytes, keeps
// them and answers. When earlyErr is set, the agent answers with it at
// once while a transport goroutine goes on reading the body: one chunk,
// then, after lateResume closed, the rest, with the result in lateErr.
// readErr fails ReadFileInRoot, and respond, when set, changes the answer
// to an upload. Any other AgentConn call panics.
type fakeStagedFileConn struct {
	workspacesdk.AgentConn

	mu         sync.Mutex
	files      map[string][]byte
	writes     int
	readLimit  int64
	earlyErr   error
	lateResume chan struct{}
	lateErr    error
	readErr    error
	onWrite    func(ctx context.Context, path string) error
	respond    func(workspacesdk.AgentUploadChatFileResponse) workspacesdk.AgentUploadChatFileResponse
	late       sync.WaitGroup
}

func (*fakeStagedFileConn) LS(_ context.Context, _ string, req workspacesdk.LSRequest) (workspacesdk.LSResponse, error) {
	if req.Relativity != workspacesdk.LSRelativityHome {
		return workspacesdk.LSResponse{}, xerrors.Errorf("unexpected relativity %q", req.Relativity)
	}
	return workspacesdk.LSResponse{AbsolutePathString: stagedFileTestHome}, nil
}

func (c *fakeStagedFileConn) ReadFileInRoot(_ context.Context, root, name string, offset, limit int64) (io.ReadCloser, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.readErr != nil {
		return nil, "", c.readErr
	}
	if !filepath.IsAbs(root) || filepath.IsAbs(name) || !filepath.IsLocal(name) {
		return nil, "", codersdk.NewError(http.StatusBadRequest, codersdk.Response{Message: "bad root or path"})
	}
	data, ok := c.files[filepath.Join(root, name)]
	if !ok {
		return nil, "", codersdk.NewError(http.StatusNotFound, codersdk.Response{Message: "file not found"})
	}
	if offset != 0 || limit <= 0 {
		return nil, "", xerrors.Errorf("unexpected range %d+%d", offset, limit)
	}
	return io.NopCloser(io.LimitReader(bytes.NewReader(data), limit)), "application/octet-stream", nil
}

func (c *fakeStagedFileConn) UploadChatFile(ctx context.Context, req workspacesdk.UploadChatFileRequest) (workspacesdk.AgentUploadChatFileResponse, error) {
	c.mu.Lock()
	c.writes++
	onWrite, earlyErr, respond := c.onWrite, c.earlyErr, c.respond
	body := req.Body
	if c.readLimit > 0 {
		body = io.LimitReader(body, c.readLimit)
	}
	c.mu.Unlock()
	if earlyErr != nil {
		c.late.Go(func() {
			_, _ = io.CopyN(io.Discard, body, StagedFileChunkBytes)
			<-c.lateResume
			_, c.lateErr = io.Copy(io.Discard, body)
		})
		return workspacesdk.AgentUploadChatFileResponse{}, earlyErr
	}
	data, err := io.ReadAll(body)
	if err != nil {
		// The agent removes its temporary file and keeps nothing.
		return workspacesdk.AgentUploadChatFileResponse{}, err
	}
	dir := fmt.Sprintf("%s/.coder/chats/%s/files", stagedFileTestHome, req.ChatID)
	if onWrite != nil {
		if err := onWrite(ctx, dir+"/"+req.Name); err != nil {
			return workspacesdk.AgentUploadChatFileResponse{}, err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for n := 1; ; n++ {
		name := req.Name
		if n > 1 {
			name = chatfiles.AddCollisionSuffix(req.Name, n)
		}
		path := dir + "/" + name
		if _, taken := c.files[path]; taken {
			continue
		}
		c.files[path] = data
		resp := workspacesdk.AgentUploadChatFileResponse{Path: path, Name: name, Size: int64(len(data))}
		if respond != nil {
			resp = respond(resp)
		}
		return resp, nil
	}
}

func (c *fakeStagedFileConn) put(path string, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.files[path] = data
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

// blockingChunkStore holds the first chunk read until release is closed.
type blockingChunkStore struct {
	forkdb.Store
	once    sync.Once
	started chan struct{}
	release chan struct{}
}

func (s *blockingChunkStore) GetChatStagedFileChunk(ctx context.Context, arg forkdb.GetChatStagedFileChunkParams) ([]byte, error) {
	s.once.Do(func() { close(s.started) })
	<-s.release
	return s.Store.GetChatStagedFileChunk(ctx, arg)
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

// retry marks file as claimed again after an attempt whose result is
// unknown.
func (h *stagedFileHarness) retry(t *testing.T, file forkdb.ChatStagedFile) forkdb.ChatStagedFile {
	t.Helper()
	h.exec(t, "UPDATE chat_staged_files SET attempts = 2 WHERE id = $1", file.ID)
	return h.get(t, file)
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

	t.Run("SameNameTwoUploads", func(t *testing.T) {
		t.Parallel()
		h := newStagedFileHarness(t)
		data := stagedTestBytes(size)
		file := h.stage(t, "report.bin", data)
		other := h.stage(t, "report.bin", stagedTestBytes(10))

		first, err := h.copy(t, file)
		require.NoError(t, err)
		second, err := h.copy(t, other)
		require.NoError(t, err)
		require.Equal(t, stagedTestPath(h.chat.ID, other), second, "files with one name get their own paths")

		files, writes := h.conn.snapshot()
		require.Equal(t, 2, writes)
		require.Len(t, files, 2)
		require.True(t, bytes.Equal(data, files[first]))
	})

	// The first attempt copied the file and its reply was lost. The next
	// attempt finds the exact bytes under the name of the file and adopts
	// them instead of copying again.
	t.Run("RetryAdoptsEarlierCopy", func(t *testing.T) {
		t.Parallel()
		h := newStagedFileHarness(t)
		data := stagedTestBytes(size)
		file := h.stage(t, "report.bin", data)
		h.conn.onWrite = func(context.Context, string) error { return xerrors.New("reply lost") }
		_, err := h.copy(t, file)
		require.ErrorContains(t, err, "reply lost")
		h.conn.onWrite = nil
		h.conn.put(stagedTestPath(h.chat.ID, file), data)

		path, err := h.copy(t, h.retry(t, file))
		require.NoError(t, err)
		require.Equal(t, stagedTestPath(h.chat.ID, file), path)
		files, writes := h.conn.snapshot()
		require.Equal(t, 1, writes, "the retry does not copy again")
		require.Len(t, files, 1)
	})

	// The file under the name of the upload no longer holds its bytes, as
	// after an edit. The retry keeps it as it is and copies to a new name.
	t.Run("EditedCopyNotOverwritten", func(t *testing.T) {
		t.Parallel()
		h := newStagedFileHarness(t)
		data := stagedTestBytes(size)
		file := h.stage(t, "report.bin", data)
		first, err := h.copy(t, file)
		require.NoError(t, err)
		edited := append(bytes.Clone(data[:len(data)-1]), data[len(data)-1]^1)
		h.conn.put(first, edited)

		path, err := h.copy(t, h.retry(t, file))
		require.NoError(t, err)
		require.NotEqual(t, first, path)
		files, writes := h.conn.snapshot()
		require.Equal(t, 2, writes)
		require.True(t, bytes.Equal(edited, files[first]), "the edited file is kept")
		require.True(t, bytes.Equal(data, files[path]))
	})

	// The copy of an attempt that lost its lease lands while the next
	// attempt uploads. Neither replaces the other.
	t.Run("LateStaleWrite", func(t *testing.T) {
		t.Parallel()
		h := newStagedFileHarness(t)
		data := stagedTestBytes(size)
		file := h.stage(t, "report.bin", data)
		stale := []byte("stale")
		h.conn.onWrite = func(_ context.Context, path string) error {
			h.conn.put(path, stale)
			return nil
		}

		path, err := h.copy(t, h.retry(t, file))
		require.NoError(t, err)
		require.NotEqual(t, stagedTestPath(h.chat.ID, file), path)
		files, _ := h.conn.snapshot()
		require.Equal(t, stale, files[stagedTestPath(h.chat.ID, file)])
		require.True(t, bytes.Equal(data, files[path]))
	})

	// A failed look for an earlier copy ends the attempt before it writes,
	// so a later attempt looks again.
	t.Run("LookupFails", func(t *testing.T) {
		t.Parallel()
		h := newStagedFileHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(10))
		h.conn.readErr = xerrors.New("agent gone")

		_, err := h.copy(t, h.retry(t, file))
		require.ErrorContains(t, err, "agent gone")
		_, writes := h.conn.snapshot()
		require.Zero(t, writes)
	})

	// Only a missing name proves there is no earlier copy. A refusal or a
	// limit of the agent leaves the result unknown, so the attempt ends
	// before it writes.
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusConflict, http.StatusTooManyRequests} {
		t.Run(fmt.Sprintf("LookupStatus%d", status), func(t *testing.T) {
			t.Parallel()
			h := newStagedFileHarness(t)
			file := h.stage(t, "report.bin", stagedTestBytes(10))
			h.conn.readErr = codersdk.NewError(status, codersdk.Response{Message: "refused"})

			_, err := h.copy(t, h.retry(t, file))
			require.ErrorContains(t, err, "look for an earlier copy")
			files, writes := h.conn.snapshot()
			require.Zero(t, writes)
			require.Empty(t, files)
		})
	}

	// The agent kept the bytes at a path that is not the upload of this
	// file in the upload directory of the chat. The copy fails instead of
	// returning that path.
	for _, tc := range []struct {
		name    string
		respond func(file forkdb.ChatStagedFile, resp workspacesdk.AgentUploadChatFileResponse) workspacesdk.AgentUploadChatFileResponse
	}{
		{"OutsideUploadDir", func(_ forkdb.ChatStagedFile, resp workspacesdk.AgentUploadChatFileResponse) workspacesdk.AgentUploadChatFileResponse {
			resp.Path = filepath.Join(stagedFileTestHome, resp.Name)
			return resp
		}},
		{"OtherName", func(_ forkdb.ChatStagedFile, resp workspacesdk.AgentUploadChatFileResponse) workspacesdk.AgentUploadChatFileResponse {
			resp.Name = "report.bin"
			resp.Path = filepath.Join(filepath.Dir(resp.Path), resp.Name)
			return resp
		}},
		{"NameLeavesDir", func(file forkdb.ChatStagedFile, resp workspacesdk.AgentUploadChatFileResponse) workspacesdk.AgentUploadChatFileResponse {
			resp.Name = file.ID.String() + "-/../../x"
			resp.Path = filepath.Join(filepath.Dir(resp.Path), resp.Name)
			return resp
		}},
		{"PathDiffersFromName", func(file forkdb.ChatStagedFile, resp workspacesdk.AgentUploadChatFileResponse) workspacesdk.AgentUploadChatFileResponse {
			resp.Path = filepath.Join(filepath.Dir(resp.Path), file.ID.String()+"-other.bin")
			return resp
		}},
		{"NoPath", func(_ forkdb.ChatStagedFile, resp workspacesdk.AgentUploadChatFileResponse) workspacesdk.AgentUploadChatFileResponse {
			resp.Path = ""
			return resp
		}},
	} {
		t.Run("UnexpectedPath"+tc.name, func(t *testing.T) {
			t.Parallel()
			h := newStagedFileHarness(t)
			file := h.stage(t, "report.bin", stagedTestBytes(10))
			h.conn.respond = func(resp workspacesdk.AgentUploadChatFileResponse) workspacesdk.AgentUploadChatFileResponse {
				return tc.respond(file, resp)
			}

			path, err := h.copy(t, file)
			require.ErrorContains(t, err, "unexpected path")
			require.Empty(t, path)
		})
	}

	// A collision variant of the name is a valid path.
	t.Run("CollisionVariantPath", func(t *testing.T) {
		t.Parallel()
		h := newStagedFileHarness(t)
		data := stagedTestBytes(10)
		file := h.stage(t, "report.bin", data)
		taken := stagedTestPath(h.chat.ID, file)
		h.conn.put(taken, []byte("other"))

		path, err := h.copy(t, file)
		require.NoError(t, err)
		require.Equal(t, filepath.Join(filepath.Dir(taken), chatfiles.AddCollisionSuffix(filepath.Base(taken), 2)), path)
	})

	// A first attempt has no earlier copy to look for.
	t.Run("FirstAttemptDoesNotLook", func(t *testing.T) {
		t.Parallel()
		h := newStagedFileHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(10))
		h.conn.readErr = xerrors.New("agent gone")

		_, err := h.copy(t, file)
		require.NoError(t, err)
	})

	// A long name with multibyte runes is shortened for the ID and a
	// collision suffix, and every copy keeps the ID and valid UTF-8.
	t.Run("LongMultibyteName", func(t *testing.T) {
		t.Parallel()
		h := newStagedFileHarness(t)
		data := stagedTestBytes(10)
		file := h.stage(t, strings.Repeat("日本", 40)+".pdf", data)
		first, err := h.copy(t, file)
		require.NoError(t, err)
		h.conn.put(first, []byte("edited"))
		second, err := h.copy(t, h.retry(t, file))
		require.NoError(t, err)
		require.NotEqual(t, first, second)

		for _, p := range []string{first, second} {
			base := filepath.Base(p)
			require.LessOrEqual(t, len(base), chatfiles.MaxWorkspaceUploadFileNameBytes)
			require.True(t, utf8.ValidString(base), base)
			require.True(t, strings.HasPrefix(base, file.ID.String()+"-"), base)
			require.True(t, strings.HasSuffix(base, ".pdf"), base)
		}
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
		require.ErrorIs(t, err, errStagedFileIncomplete)
	})

	// The agent answers while the transport still reads the body and the
	// sender still reads the database. The copy returns the answer only
	// after the sender ended, so no state is shared with it.
	t.Run("EarlyReturnRace", func(t *testing.T) {
		t.Parallel()
		h := newStagedFileHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(size))
		h.conn.earlyErr = xerrors.New("agent refused")
		h.conn.lateResume = make(chan struct{})
		store := &blockingChunkStore{Store: h.fdb, started: make(chan struct{}), release: make(chan struct{})}

		ctx := testutil.Context(t, testutil.WaitLong)
		done := make(chan error, 1)
		go func() {
			_, err := h.server.copyStagedFile(ctx, store, h.agentID, file)
			done <- err
		}()
		testutil.TryReceive(ctx, t, store.started)
		require.Never(t, func() bool {
			return len(done) > 0
		}, testutil.IntervalMedium, testutil.IntervalFast, "the copy returned while the sender ran")
		close(store.release)
		err := testutil.TryReceive(ctx, t, done)
		require.ErrorContains(t, err, "agent refused")
		close(h.conn.lateResume)
		h.conn.late.Wait()
		require.ErrorIs(t, h.conn.lateErr, io.ErrClosedPipe, "the body ends when the copy returns")
		files, _ := h.conn.snapshot()
		require.Empty(t, files)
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

func TestStagedFileUploadName(t *testing.T) {
	t.Parallel()

	id := uuid.MustParse("0b8c4c0e-7d5e-4d1c-9a33-3f7f3a2f61a0")
	prefix := id.String() + "-"
	// The longest name that the agent never shortens for a suffix.
	limit := chatfiles.MaxWorkspaceUploadFileNameBytes - len("_1000")
	budget := limit - len(prefix)
	for _, tc := range []struct {
		name, input, want string
	}{
		{"Short", "report.pdf", prefix + "report.pdf"},
		{"AtBoundary", strings.Repeat("a", budget-4) + ".pdf", prefix + strings.Repeat("a", budget-4) + ".pdf"},
		{"OverBoundary", strings.Repeat("a", budget-3) + ".pdf", prefix + strings.Repeat("a", budget-4) + ".pdf"},
		{"LongestStored", strings.Repeat("b", 251) + ".bin", prefix + strings.Repeat("b", budget-4) + ".bin"},
		// Three-byte runes do not divide the budget, so the cut steps back
		// to the start of a rune.
		{"Multibyte", strings.Repeat("日", 80) + ".txt", prefix + strings.Repeat("日", (budget-4)/3) + ".txt"},
		{"LongExtension", "a." + strings.Repeat("x", 250), prefix + "a." + strings.Repeat("x", budget-2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := stagedFileUploadName(forkdb.ChatStagedFile{ID: id, Name: tc.input})
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.LessOrEqual(t, len(got), limit)
			require.True(t, utf8.ValidString(got))
			// The last suffix the agent may add keeps the whole name.
			suffixed := chatfiles.AddCollisionSuffix(got, 1000)
			require.LessOrEqual(t, len(suffixed), chatfiles.MaxWorkspaceUploadFileNameBytes)
			require.True(t, strings.HasPrefix(suffixed, prefix), suffixed)
		})
	}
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
