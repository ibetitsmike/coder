//go:build !windows

package agentproc

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// newForkLogTest is newForkJobTest whose logs have the caps edit sets on
// the default caps.
func newForkLogTest(t *testing.T, edit func(*forkJobLogLimits)) forkJobTest {
	t.Helper()
	f := newForkJobTest(t)
	f.setLimits(edit)
	return f
}

func (f forkJobTest) setLimits(edit func(*forkJobLogLimits)) {
	lim := forkDefaultJobLogLimits()
	if edit != nil {
		edit(&lim)
	}
	f.api.manager.fork.logLimits = &lim
}

// logDir returns the directory of the job logs of chat chatID.
func (f forkJobTest) logDir(t *testing.T, chatID uuid.UUID) string {
	t.Helper()
	home, err := f.api.manager.envInfo.HomeDir()
	require.NoError(t, err)
	return forkChatJobLogDir(home, chatID)
}

// quotaAgent and quotaChats return the bytes the logs of the agent hold
// and the number of chats whose logs hold any.
func (f forkJobTest) quotaAgent() int64 {
	q := &f.api.manager.fork.logQuota
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.agent
}

func (f forkJobTest) quotaChats() int {
	q := &f.api.manager.fork.logQuota
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.chats)
}

// jobLog returns the log status of id once it ended.
func (f forkJobTest) jobLog(ctx context.Context, t *testing.T, id string) (*workspacesdk.ForkJobLog, workspacesdk.ProcessOutputResponse) {
	t.Helper()
	resp := f.waitEnded(ctx, t, id)
	require.NotNil(t, resp.Log)
	return resp.Log, resp
}

// readLog reads the log of id of chat chatID with the query query.
func (f forkJobTest) readLog(ctx context.Context, t *testing.T, chatID uuid.UUID, id, query string) (int, workspacesdk.ForkReadJobLogResponse, string) {
	t.Helper()
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("/%s/fork-log?%s", id, query), nil)
	if chatID != uuid.Nil {
		for k, v := range forkChatHeaders(chatID, uuid.Nil) {
			r.Header[k] = v
		}
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	var resp workspacesdk.ForkReadJobLogResponse
	if w.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	}
	return w.Code, resp, w.Body.String()
}

func TestForkJobLogHoldsOutput(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkJobTest(t)

	id, _ := f.start(t, forkJobRequest(`printf 'one\ntwo\n'; printf 'err\n' >&2; printf 'tail'`, nil))
	log, resp := f.jobLog(ctx, t, id)
	const want = "one\ntwo\nerr\ntail"
	require.Equal(t, want, resp.Output)
	dir := f.logDir(t, f.chatID)
	require.Equal(t, workspacesdk.ForkJobLog{Path: filepath.Join(dir, id+".log"), Bytes: int64(len(want)), Lines: 3}, *log)

	data, err := os.ReadFile(log.Path)
	require.NoError(t, err)
	require.Equal(t, want, string(data))
	info, err := os.Stat(log.Path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	info, err = os.Stat(dir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())

	list := f.api.manager.list(f.chatID)
	require.Len(t, list, 1)
	require.Equal(t, log, list[0].Log)

	code, read, body := f.readLog(ctx, t, f.chatID, id, "")
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, workspacesdk.ForkReadJobLogResponse{Data: want, NextOffset: int64(len(want)), Size: int64(len(want))}, read)

	code, read, body = f.readLog(ctx, t, f.chatID, id, "offset=4&limit=3")
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, "two", read.Data)
	require.Equal(t, int64(4), read.Offset)
	require.Equal(t, int64(7), read.NextOffset)

	for _, q := range []string{"offset=16", "offset=100"} {
		code, read, body = f.readLog(ctx, t, f.chatID, id, q)
		require.Equal(t, http.StatusOK, code, body)
		require.Empty(t, read.Data)
		require.Equal(t, read.Offset, read.NextOffset)
		require.Equal(t, int64(len(want)), read.Size)
	}

	for _, q := range []string{"offset=-1", "offset=x", "limit=0"} {
		code, _, body = f.readLog(ctx, t, f.chatID, id, q)
		require.Equal(t, http.StatusBadRequest, code, body)
		require.Contains(t, body, "Invalid log range.")
	}

	code, _, body = f.readLog(ctx, t, uuid.New(), id, "")
	require.Equal(t, http.StatusNotFound, code, body)
	code, _, body = f.readLog(ctx, t, f.chatID, uuid.NewString(), "")
	require.Equal(t, http.StatusNotFound, code, body)
}

// The log holds output the head and tail of the process output drop, and
// one read returns at most forkJobLogReadMax bytes.
func TestForkJobLogKeepsAllOutput(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkJobTest(t)
	const size = 3 << 19

	id, _ := f.start(t, forkJobRequest(fmt.Sprintf(`head -c %d /dev/zero | tr '\0' a; printf end`, size), nil))
	log, resp := f.jobLog(ctx, t, id)
	require.NotNil(t, resp.Truncated)
	require.Equal(t, int64(size+3), log.Bytes)
	require.Empty(t, log.Cut)

	code, read, body := f.readLog(ctx, t, f.chatID, id, "limit=2097152")
	require.Equal(t, http.StatusOK, code, body)
	require.Len(t, read.Data, forkJobLogReadMax)
	require.Equal(t, int64(forkJobLogReadMax), read.NextOffset)

	code, read, body = f.readLog(ctx, t, f.chatID, id, fmt.Sprintf("offset=%d&limit=2097152", read.NextOffset))
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, strings.Repeat("a", size-forkJobLogReadMax)+"end", read.Data)
	require.Equal(t, int64(size+3), read.NextOffset)
	require.False(t, read.Growing)
}

// Invalid UTF-8 reads as U+FFFD, and a range does not split a character.
func TestForkJobLogReadsInvalidUTF8(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkJobTest(t)

	id, _ := f.start(t, forkJobRequest(`printf 'a\377b\303\251'`, nil))
	log, _ := f.jobLog(ctx, t, id)
	require.Equal(t, int64(5), log.Bytes)
	code, read, body := f.readLog(ctx, t, f.chatID, id, "")
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, "a\uFFFDb\u00e9", read.Data)
	code, read, body = f.readLog(ctx, t, f.chatID, id, "limit=4")
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, "a\uFFFDb", read.Data)
	require.Equal(t, int64(3), read.NextOffset)
	code, read, body = f.readLog(ctx, t, f.chatID, id, "offset=3&limit=1")
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, "\u00e9", read.Data)
	require.Equal(t, int64(5), read.NextOffset)
}

func TestForkJobLogCaps(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)

	t.Run("JobBytes", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkLogTest(t, func(l *forkJobLogLimits) { l.jobBytes = 10 })
		id, _ := f.start(t, forkJobRequest(`printf '0123\n456789abcdef'`, nil))
		log, resp := f.jobLog(ctx, t, id)
		require.Equal(t, "0123\n456789abcdef", resp.Output)
		require.Equal(t, int64(10), log.Bytes)
		require.Equal(t, int64(1), log.Lines)
		require.Equal(t, workspacesdk.ForkJobLogCutJobBytes, log.Cut)
		data, err := os.ReadFile(log.Path)
		require.NoError(t, err)
		require.Equal(t, "0123\n45678", string(data))
		code, read, body := f.readLog(ctx, t, f.chatID, id, "")
		require.Equal(t, http.StatusOK, code, body)
		require.Equal(t, workspacesdk.ForkJobLogCutJobBytes, read.Cut)
		require.False(t, read.Growing)
	})

	t.Run("JobLines", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkLogTest(t, func(l *forkJobLogLimits) { l.jobLines = 2 })
		id, _ := f.start(t, forkJobRequest(`printf 'a\nb\nc\nd\n'`, nil))
		log, resp := f.jobLog(ctx, t, id)
		require.Equal(t, "a\nb\nc\nd\n", resp.Output)
		require.Equal(t, workspacesdk.ForkJobLog{Path: log.Path, Bytes: 4, Lines: 2, Cut: workspacesdk.ForkJobLogCutJobLines}, *log)
		data, err := os.ReadFile(log.Path)
		require.NoError(t, err)
		require.Equal(t, "a\nb\n", string(data))
	})

	// The second job evicts the log of the first, which exited. With the
	// first still running, the second is cut.
	t.Run("ChatQuota", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkLogTest(t, func(l *forkJobLogLimits) { l.chatBytes = 10 })
		first, _ := f.start(t, forkJobRequest(`printf 012345`, nil))
		firstLog, _ := f.jobLog(ctx, t, first)
		require.Equal(t, int64(6), firstLog.Bytes)
		require.Empty(t, firstLog.Cut)

		second, _ := f.start(t, forkJobRequest(`printf 6789ab`, nil))
		log, resp := f.jobLog(ctx, t, second)
		require.Equal(t, "6789ab", resp.Output)
		require.Equal(t, int64(6), log.Bytes)
		require.Empty(t, log.Cut)
		f.requireEvicted(ctx, t, first, firstLog.Path)

		other := forkJobTest{api: f.api, handler: f.handler, chatID: uuid.New()}
		id, _ := other.start(t, forkJobRequest(`printf 012345`, nil))
		log, _ = other.jobLog(ctx, t, id)
		require.Equal(t, int64(6), log.Bytes)
		require.Empty(t, log.Cut)
		require.FileExists(t, log.Path)
	})

	t.Run("ChatQuotaRunning", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkLogTest(t, func(l *forkJobLogLimits) { l.chatBytes = 10 })
		gate := forkGate(t)
		f.startHolding(ctx, t, gate)
		second, _ := f.start(t, forkJobRequest(`printf 6789ab`, nil))
		log, _ := f.jobLog(ctx, t, second)
		require.Equal(t, int64(4), log.Bytes)
		require.Equal(t, workspacesdk.ForkJobLogCutChatQuota, log.Cut)
		forkRelease(t, gate)
	})

	t.Run("AgentQuota", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkLogTest(t, func(l *forkJobLogLimits) { l.agentBytes = 10 })
		first, _ := f.start(t, forkJobRequest(`printf 012345`, nil))
		firstLog, _ := f.jobLog(ctx, t, first)
		require.Equal(t, int64(6), firstLog.Bytes)

		other := forkJobTest{api: f.api, handler: f.handler, chatID: uuid.New()}
		id, _ := other.start(t, forkJobRequest(`printf 6789ab`, nil))
		log, _ := other.jobLog(ctx, t, id)
		require.Equal(t, int64(6), log.Bytes)
		require.Empty(t, log.Cut)
		f.requireEvicted(ctx, t, first, firstLog.Path)
	})

	t.Run("AgentQuotaRunning", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkLogTest(t, func(l *forkJobLogLimits) { l.agentBytes = 10 })
		gate := forkGate(t)
		f.startHolding(ctx, t, gate)
		other := forkJobTest{api: f.api, handler: f.handler, chatID: uuid.New()}
		id, _ := other.start(t, forkJobRequest(`printf 6789ab`, nil))
		log, _ := other.jobLog(ctx, t, id)
		require.Equal(t, int64(4), log.Bytes)
		require.Equal(t, workspacesdk.ForkJobLogCutAgentQuota, log.Cut)
		forkRelease(t, gate)
	})
}

// startHolding starts a job that writes 6 bytes to its log and runs until
// gate is released, and returns once the log holds them.
func (f forkJobTest) startHolding(ctx context.Context, t *testing.T, gate string) string {
	t.Helper()
	id, _ := f.start(t, forkJobRequest(`printf 012345; read x < "$G"`, map[string]string{"G": gate}))
	proc, ok := f.api.manager.get(f.chatID, id)
	require.True(t, ok)
	testutil.Eventually(ctx, t, func(context.Context) bool {
		return proc.fork.log.status().Bytes == 6
	}, testutil.IntervalFast)
	return id
}

// requireEvicted checks that the quota evicted the log of id, whose file
// was path.
func (f forkJobTest) requireEvicted(ctx context.Context, t *testing.T, id, path string) {
	t.Helper()
	resp, _ := f.output(ctx, t, id)
	require.NotNil(t, resp.Log)
	require.Equal(t, workspacesdk.ForkJobLogCutEvicted, resp.Log.Cut)
	require.Empty(t, resp.Log.Path)
	require.NoFileExists(t, path)
	code, _, body := f.readLog(ctx, t, f.chatID, id, "")
	require.Equal(t, http.StatusNotFound, code, body)
	require.Contains(t, body, workspacesdk.ForkJobLogCutEvicted)
}

// advanceToReap fires the timers of clock until the manager forgot id.
func (f forkJobTest) advanceToReap(ctx context.Context, t *testing.T, clock *quartz.Mock, id string) {
	t.Helper()
	for {
		if _, ok := f.api.manager.get(f.chatID, id); !ok {
			return
		}
		_, w := clock.AdvanceNext()
		w.MustWait(ctx)
	}
}

// The manager removes a log, and gives its bytes back to the quota, when it
// reaps the process and when it closes.
func TestForkJobLogRemoved(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)

	t.Run("Reap", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		clock := quartz.NewMock(t)
		api, handler := forkTestAPI(t, clock)
		f := forkJobTest{api: api, handler: handler, chatID: uuid.New()}
		id, _ := f.start(t, forkJobRequest(`printf 012345`, nil))
		log, _ := f.jobLog(ctx, t, id)
		require.FileExists(t, log.Path)
		require.Equal(t, int64(6), f.quotaAgent())

		f.advanceToReap(ctx, t, clock, id)
		require.NoFileExists(t, log.Path)
		require.Zero(t, f.quotaAgent())
		require.Zero(t, f.quotaChats())
	})

	t.Run("Close", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkJobTest(t)
		gate := forkGate(t)
		done, _ := f.start(t, forkJobRequest(`printf 012345`, nil))
		doneLog, _ := f.jobLog(ctx, t, done)
		running, _ := f.start(t, forkJobRequest(`printf up; read x < "$G"`, map[string]string{"G": gate}))
		proc, ok := f.api.manager.get(f.chatID, running)
		require.True(t, ok)
		testutil.Eventually(ctx, t, func(context.Context) bool {
			return proc.fork.log.status().Bytes == 2
		}, testutil.IntervalFast)
		runningLog := proc.fork.log.status()

		code, read, body := f.readLog(ctx, t, f.chatID, running, "")
		require.Equal(t, http.StatusOK, code, body)
		require.Equal(t, "up", read.Data)
		require.True(t, read.Growing)

		require.NoError(t, f.api.Close())
		require.NoFileExists(t, doneLog.Path)
		require.NoFileExists(t, runningLog.Path)
		require.Zero(t, f.quotaAgent())
		code, _, body = f.readLog(ctx, t, f.chatID, done, "")
		require.Equal(t, http.StatusNotFound, code, body)
		require.Contains(t, body, "has no log")
	})
}

func TestForkJobLogLowDisk(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)

	t.Run("AtStart", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkJobTest(t)
		f.api.manager.fork.freeBytes = func(string) (uint64, error) { return 1 << 20, nil }
		id, _ := f.start(t, forkJobRequest(`printf hi`, nil))
		log, resp := f.jobLog(ctx, t, id)
		require.Equal(t, "hi", resp.Output)
		require.Equal(t, workspacesdk.ForkJobLog{Cut: workspacesdk.ForkJobLogCutLowDisk}, *log)
		entries, err := os.ReadDir(f.logDir(t, f.chatID))
		require.NoError(t, err)
		require.Empty(t, entries)
		code, read, body := f.readLog(ctx, t, f.chatID, id, "")
		require.Equal(t, http.StatusOK, code, body)
		require.Equal(t, workspacesdk.ForkReadJobLogResponse{Cut: workspacesdk.ForkJobLogCutLowDisk}, read)
	})

	t.Run("WhileRunning", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkLogTest(t, func(l *forkJobLogLimits) { l.checkEvery = 4 })
		var low atomic.Bool
		f.api.manager.fork.freeBytes = func(string) (uint64, error) {
			if low.Load() {
				return 0, nil
			}
			return 1 << 50, nil
		}
		gate := forkGate(t)
		id, _ := f.start(t, forkJobRequest(`printf abc; read x < "$G"; printf defgh`, map[string]string{"G": gate}))
		proc, ok := f.api.manager.get(f.chatID, id)
		require.True(t, ok)
		testutil.Eventually(ctx, t, func(context.Context) bool {
			return proc.fork.log.status().Bytes == 3
		}, testutil.IntervalFast)
		low.Store(true)
		forkRelease(t, gate)

		log, resp := f.jobLog(ctx, t, id)
		require.Equal(t, "abcdefgh", resp.Output)
		require.Equal(t, int64(3), log.Bytes)
		require.Equal(t, workspacesdk.ForkJobLogCutLowDisk, log.Cut)
		data, err := os.ReadFile(log.Path)
		require.NoError(t, err)
		require.Equal(t, "abc", string(data))
	})
}

// forkFullFs fails the creation of files, or writes to them once they took
// left bytes together, as a full disk does.
type forkFullFs struct {
	afero.Fs
	failOpen bool

	mu   sync.Mutex
	left int
}

func (fs *forkFullFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if fs.failOpen && flag&os.O_CREATE != 0 {
		return nil, &os.PathError{Op: "open", Path: name, Err: syscall.ENOSPC}
	}
	f, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &forkFullFile{File: f, fs: fs}, nil
}

type forkFullFile struct {
	afero.File
	fs *forkFullFs
}

func (f *forkFullFile) Write(p []byte) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	n := min(len(p), f.fs.left)
	f.fs.left -= n
	written, err := f.File.Write(p[:n])
	if err == nil && written < len(p) {
		err = syscall.ENOSPC
	}
	return written, err
}

// A log that cannot be created or written is cut, and the job and its
// process output go on.
func TestForkJobLogWriteFails(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)

	t.Run("Create", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkJobTest(t)
		f.api.manager.fs = &forkFullFs{Fs: afero.NewOsFs(), failOpen: true}
		id, _ := f.start(t, forkJobRequest(`printf hi`, nil))
		log, resp := f.jobLog(ctx, t, id)
		require.Equal(t, "hi", resp.Output)
		require.Equal(t, 0, *resp.ExitCode)
		require.Equal(t, workspacesdk.ForkJobLog{Cut: workspacesdk.ForkJobLogCutWriteFailed}, *log)
	})

	t.Run("Write", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkJobTest(t)
		f.api.manager.fs = &forkFullFs{Fs: afero.NewOsFs(), left: 5}
		id, _ := f.start(t, forkJobRequest(`printf abcdefgh; echo more`, nil))
		log, resp := f.jobLog(ctx, t, id)
		require.Equal(t, "abcdefghmore\n", resp.Output)
		require.Equal(t, 0, *resp.ExitCode)
		require.Equal(t, int64(5), log.Bytes)
		require.Equal(t, workspacesdk.ForkJobLogCutWriteFailed, log.Cut)
		require.Equal(t, int64(5), f.quotaAgent())
		data, err := os.ReadFile(log.Path)
		require.NoError(t, err)
		require.Equal(t, "abcde", string(data))
	})
}

// Only a job a chat started has a log.
func TestForkJobLogOnlyForChats(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkJobTest(t)

	w := forkPost(t, f.handler, "/start", forkJobRequest(`printf hi`, nil), http.Header{})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var started workspacesdk.StartProcessResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &started))
	proc, ok := f.api.manager.get(uuid.Nil, started.ID)
	require.True(t, ok)
	testutil.TryReceive(ctx, t, proc.done)
	require.Nil(t, proc.fork.log)
	code, _, body := f.readLog(ctx, t, uuid.Nil, started.ID, "")
	require.Equal(t, http.StatusNotFound, code, body)
	require.Contains(t, body, "has no log")

	id, _ := f.start(t, workspacesdk.StartProcessRequest{Command: "printf hi"})
	f.waitEnded(ctx, t, id)
	code, _, body = f.readLog(ctx, t, f.chatID, id, "")
	require.Equal(t, http.StatusNotFound, code, body)
	require.Contains(t, body, "has no log")
}

// One reap timer serves all jobs. It fires for the job that exited first,
// is set again for the next, and stops when the manager closes.
func TestForkJobLogReapTimer(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	clock := quartz.NewMock(t)
	afterFunc := clock.Trap().AfterFunc("agentproc", "reap")
	defer afterFunc.Close()
	reset := clock.Trap().TimerReset("agentproc", "reap")
	defer reset.Close()
	api, handler := forkTestAPI(t, clock)
	f := forkJobTest{api: api, handler: handler, chatID: uuid.New()}

	first, _ := f.start(t, forkJobRequest(`printf a`, nil))
	afterFunc.MustWait(ctx).MustRelease(ctx)
	f.waitEnded(ctx, t, first)
	clock.Advance(time.Minute).MustWait(ctx)

	// The second job exits later, so the timer stays as it is. A new
	// timer or a reset would block in its trap.
	second, _ := f.start(t, forkJobRequest(`printf b`, nil))
	f.waitEnded(ctx, t, second)

	d, w := clock.AdvanceNext()
	reset.MustWait(ctx).MustRelease(ctx)
	w.MustWait(ctx)
	require.Equal(t, exitedProcessReapAge+time.Second-time.Minute, d)
	_, ok := f.api.manager.get(f.chatID, first)
	require.False(t, ok)
	_, ok = f.api.manager.get(f.chatID, second)
	require.True(t, ok)
	d, ok = clock.Peek()
	require.True(t, ok)
	require.Equal(t, time.Minute, d)

	require.NoError(t, f.api.Close())
	_, ok = clock.Peek()
	require.False(t, ok, "Close stops the reap timer")
}

// The first job log of an agent run removes the job logs older than
// forkJobLogLeftoverAge. It keeps younger logs, files not named like a log,
// links, and what lies behind a linked directory.
func TestForkJobLogSweepsLeftovers(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	clock := quartz.NewMock(t)
	api, handler := forkTestAPI(t, clock)
	f := forkJobTest{api: api, handler: handler, chatID: uuid.New()}
	home, err := api.manager.envInfo.HomeDir()
	require.NoError(t, err)
	old := clock.Now().Add(-forkJobLogLeftoverAge - time.Hour)
	young := clock.Now().Add(-forkJobLogLeftoverAge + time.Hour)
	write := func(path string, at time.Time) string {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
		require.NoError(t, os.Chtimes(path, at, at))
		return path
	}
	logName := func() string { return uuid.NewString() + ".log" }

	dir := forkChatJobLogDir(home, uuid.New())
	gone := write(filepath.Join(dir, logName()), old)
	kept := []string{
		write(filepath.Join(dir, logName()), young),
		write(filepath.Join(dir, "notes.log"), old),
		write(filepath.Join(dir, uuid.NewString()+".txt"), old),
		write(filepath.Join(dir, strings.ToUpper(uuid.NewString())+".log"), old),
	}

	target := write(filepath.Join(t.TempDir(), logName()), old)
	link := filepath.Join(dir, logName())
	require.NoError(t, os.Symlink(target, link))
	tv := unix.NsecToTimeval(old.UnixNano())
	require.NoError(t, unix.Lutimes(link, []unix.Timeval{tv, tv}))

	linkedJobs := t.TempDir()
	kept = append(kept, target, write(filepath.Join(linkedJobs, logName()), old))
	jobsLink := forkChatJobLogDir(home, uuid.New())
	require.NoError(t, os.MkdirAll(filepath.Dir(jobsLink), 0o700))
	require.NoError(t, os.Symlink(linkedJobs, jobsLink))

	linkedChat := t.TempDir()
	kept = append(kept, write(filepath.Join(linkedChat, "jobs", logName()), old))
	require.NoError(t, os.Symlink(linkedChat, filepath.Dir(forkChatJobLogDir(home, uuid.New()))))

	id, _ := f.start(t, forkJobRequest(`printf hi`, nil))
	f.waitEnded(ctx, t, id)
	require.NoFileExists(t, gone)
	for _, path := range kept {
		require.FileExists(t, path)
	}
	_, err = os.Lstat(link)
	require.NoError(t, err)

	// Only the first log sweeps.
	later := write(filepath.Join(dir, logName()), old)
	id, _ = f.start(t, forkJobRequest(`printf hi`, nil))
	f.waitEnded(ctx, t, id)
	require.FileExists(t, later)
}

// Jobs of one chat that write at the same time evict each other's logs
// once they exit, and the quota matches the bytes the logs hold.
func TestForkJobLogEvictRace(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkLogTest(t, func(l *forkJobLogLimits) { l.chatBytes = 12 })
	ids := make([]string, 8)
	for i := range ids {
		ids[i], _ = f.start(t, forkJobRequest(`for i in 1 2 3; do printf ab; done`, nil))
	}
	for _, id := range ids {
		f.waitEnded(ctx, t, id)
	}
	var held int64
	for _, id := range ids {
		resp, _ := f.output(ctx, t, id)
		require.NotNil(t, resp.Log)
		if resp.Log.Cut == workspacesdk.ForkJobLogCutEvicted {
			require.Empty(t, resp.Log.Path)
			continue
		}
		held += resp.Log.Bytes
		data, err := os.ReadFile(resp.Log.Path)
		require.NoError(t, err)
		require.Len(t, data, int(resp.Log.Bytes))
	}
	require.LessOrEqual(t, held, int64(12))
	require.Equal(t, held, f.quotaAgent())

	// Every job exited, so a new one takes what it needs from them.
	id, _ := f.start(t, forkJobRequest(`printf abcdef`, nil))
	log, _ := f.jobLog(ctx, t, id)
	require.Equal(t, int64(6), log.Bytes)
	require.Empty(t, log.Cut)
}
