package agentproc

import (
	"net/url"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/agent/usershell"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

// forkHomeEnvInfo is the system environment with the home directory home.
type forkHomeEnvInfo struct {
	usershell.SystemEnvInfo
	home string
}

func (e forkHomeEnvInfo) HomeDir() (string, error) { return e.home, nil }

// forkPlentyFree reports more free space than any log needs.
func forkPlentyFree(string) (uint64, error) { return 1 << 50, nil }

func TestForkLinesEnd(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		p    string
		k    int64
		end  int64
		ok   bool
		name string
	}{
		{name: "Zero", p: "a\nb\n", k: 0, end: 0, ok: true},
		{name: "First", p: "a\nb\n", k: 1, end: 2, ok: true},
		{name: "All", p: "a\nb\n", k: 2, end: 4, ok: true},
		{name: "TooFew", p: "a\nb", k: 2, end: 0, ok: false},
		{name: "Empty", p: "", k: 1, end: 0, ok: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			end, ok := forkLinesEnd([]byte(tc.p), tc.k)
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.end, end)
		})
	}
}

func TestForkJobLogRange(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		query  string
		offset int64
		limit  int64
		bad    bool
	}{
		{name: "Default", query: "", offset: 0, limit: forkJobLogReadDefault},
		{name: "Given", query: "offset=7&limit=3", offset: 7, limit: 3},
		{name: "Clamped", query: "limit=2097152", offset: 0, limit: forkJobLogReadMax},
		{name: "NegativeOffset", query: "offset=-1", bad: true},
		{name: "TextOffset", query: "offset=x", bad: true},
		{name: "ZeroLimit", query: "limit=0", bad: true},
		{name: "TextLimit", query: "limit=x", bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			q, err := url.ParseQuery(tc.query)
			require.NoError(t, err)
			offset, limit, err := forkJobLogRange(q)
			if tc.bad {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.offset, offset)
			require.Equal(t, tc.limit, limit)
		})
	}
}

func TestForkJobLogQuota(t *testing.T) {
	t.Parallel()
	lim := forkJobLogLimits{chatBytes: 10, agentBytes: 15}
	a, b := uuid.New(), uuid.New()

	t.Run("Cut", func(t *testing.T) {
		t.Parallel()
		var q forkJobLogQuota
		la, lb := &forkJobLog{chatID: a}, &forkJobLog{chatID: b}
		forkRequireReserve(t, &q, lim, la, 6, 6, "")
		forkRequireReserve(t, &q, lim, la, 6, 4, workspacesdk.ForkJobLogCutChatQuota)
		forkRequireReserve(t, &q, lim, lb, 10, 5, workspacesdk.ForkJobLogCutAgentQuota)
		forkRequireReserve(t, &q, lim, lb, 1, 0, workspacesdk.ForkJobLogCutAgentQuota)

		q.release(la, 20)
		require.Zero(t, la.held)
		q.release(lb, 5)
		require.Zero(t, q.agent)
		require.Empty(t, q.chats)
		q.release(la, 0)
		require.Zero(t, q.agent)
	})

	// The chat quota evicts the oldest exited log of the same chat, and
	// leaves an older one of another chat.
	t.Run("ChatEvicts", func(t *testing.T) {
		t.Parallel()
		var q forkJobLogQuota
		other, old, young, next := &forkJobLog{chatID: b}, &forkJobLog{chatID: a}, &forkJobLog{chatID: a}, &forkJobLog{chatID: a}
		forkRequireReserve(t, &q, lim, other, 4, 4, "")
		forkRequireReserve(t, &q, lim, old, 4, 4, "")
		forkRequireReserve(t, &q, lim, young, 4, 4, "")
		q.exitedLog(other)
		q.exitedLog(old)
		q.exitedLog(young)

		forkRequireReserve(t, &q, lim, next, 3, 3, "")
		require.True(t, old.gone)
		require.Equal(t, workspacesdk.ForkJobLogCutEvicted, old.status().Cut)
		require.Empty(t, old.status().Path)
		require.False(t, young.gone)
		require.False(t, other.gone)
		require.Equal(t, int64(7), q.chats[a])
		require.Equal(t, int64(11), q.agent)
		require.Equal(t, []*forkJobLog{other, young}, q.exited)
	})

	// The agent quota evicts the oldest exited log of any chat.
	t.Run("AgentEvicts", func(t *testing.T) {
		t.Parallel()
		var q forkJobLogQuota
		old, young, next := &forkJobLog{chatID: b}, &forkJobLog{chatID: a}, &forkJobLog{chatID: uuid.New()}
		forkRequireReserve(t, &q, lim, old, 7, 7, "")
		forkRequireReserve(t, &q, lim, young, 7, 7, "")
		q.exitedLog(old)
		q.exitedLog(young)

		forkRequireReserve(t, &q, lim, next, 5, 5, "")
		require.True(t, old.gone)
		require.False(t, young.gone)
		require.Equal(t, int64(12), q.agent)
		require.NotContains(t, q.chats, b)
	})

	// Logs give up their bytes oldest first until the new bytes fit.
	t.Run("EvictsSeveral", func(t *testing.T) {
		t.Parallel()
		var q forkJobLogQuota
		logs := []*forkJobLog{{chatID: a}, {chatID: a}, {chatID: a}, {chatID: a}}
		for _, l := range logs {
			forkRequireReserve(t, &q, lim, l, 2, 2, "")
			q.exitedLog(l)
		}
		next := &forkJobLog{chatID: a}
		forkRequireReserve(t, &q, lim, next, 7, 7, "")
		require.True(t, logs[0].gone)
		require.True(t, logs[1].gone)
		require.True(t, logs[2].gone)
		require.False(t, logs[3].gone)
		require.Equal(t, int64(9), q.chats[a])
	})

	// A log is cut only when no exited log is left to evict.
	t.Run("CutsWhenOnlyRunning", func(t *testing.T) {
		t.Parallel()
		var q forkJobLogQuota
		running, exited, next := &forkJobLog{chatID: a}, &forkJobLog{chatID: a}, &forkJobLog{chatID: a}
		forkRequireReserve(t, &q, lim, running, 6, 6, "")
		forkRequireReserve(t, &q, lim, exited, 2, 2, "")
		q.exitedLog(exited)
		forkRequireReserve(t, &q, lim, next, 6, 4, workspacesdk.ForkJobLogCutChatQuota)
		require.True(t, exited.gone)
		require.False(t, running.gone)
		require.Equal(t, int64(10), q.chats[a])
	})

	// An exited log that writes still, as a detached process does, evicts
	// others but not itself, and a log the quota dropped takes no more.
	t.Run("Gone", func(t *testing.T) {
		t.Parallel()
		var q forkJobLogQuota
		old, self := &forkJobLog{chatID: a}, &forkJobLog{chatID: a}
		forkRequireReserve(t, &q, lim, old, 4, 4, "")
		forkRequireReserve(t, &q, lim, self, 4, 4, "")
		q.exitedLog(old)
		q.exitedLog(self)
		forkRequireReserve(t, &q, lim, self, 4, 4, "")
		require.True(t, old.gone)
		forkRequireReserve(t, &q, lim, self, 4, 2, workspacesdk.ForkJobLogCutChatQuota)

		q.drop(self)
		require.Zero(t, q.agent)
		require.Empty(t, q.exited)
		forkRequireReserve(t, &q, lim, self, 1, 0, workspacesdk.ForkJobLogCutEvicted)
		q.exitedLog(self)
		require.Empty(t, q.exited)
	})
}

func forkRequireReserve(t *testing.T, q *forkJobLogQuota, lim forkJobLogLimits, l *forkJobLog, n, want int64, wantCut string) {
	t.Helper()
	got, cut := q.reserve(lim, l, n)
	require.Equal(t, want, got)
	require.Equal(t, wantCut, cut)
}

func TestForkRangeEnd(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		buf     string
		end     int
		growing bool
		want    int
	}{
		{name: "ASCII", buf: "abcd", end: 2, want: 2},
		{name: "Zero", buf: "abcd", end: 0, want: 0},
		{name: "EndsAfterChar", buf: "a\u00e9b", end: 3, want: 3},
		{name: "SplitBacksOff", buf: "a\u00e9b", end: 2, want: 1},
		{name: "SplitFourBacksOff", buf: "ab\U0001F600c", end: 5, want: 2},
		{name: "FirstCharExtends", buf: "\u00e9b", end: 1, want: 2},
		{name: "FirstFourExtends", buf: "\U0001F600c", end: 1, want: 4},
		{name: "FirstCharPartialGrowing", buf: "\xe2\x82", end: 1, growing: true, want: 0},
		{name: "FirstCharPartialDone", buf: "\xe2\x82", end: 1, want: 1},
		{name: "TailPartialGrowing", buf: "ab\xe2\x82", end: 4, growing: true, want: 2},
		{name: "InvalidByte", buf: "\xffb", end: 1, want: 1},
		{name: "InvalidLead", buf: "\xc3b", end: 1, want: 1},
		{name: "LoneContinuation", buf: "\x80\x80\x80\x80\x80", end: 4, want: 4},
		{name: "LoneContinuationGrowing", buf: "\x80", end: 1, growing: true, want: 1},
		{name: "InvalidLeadGrowing", buf: "\xc0", end: 1, growing: true, want: 1},
		{name: "InvalidSecondByteGrowing", buf: "\xe2x", end: 1, growing: true, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, forkRangeEnd([]byte(tc.buf), tc.end, tc.growing))
		})
	}
}

// forkMemLog returns a done log that holds text in memory.
func forkMemLog(t *testing.T, text string) *forkJobLog {
	t.Helper()
	fs := afero.NewMemMapFs()
	require.NoError(t, afero.WriteFile(fs, "/job.log", []byte(text), 0o600))
	return &forkJobLog{fs: fs, path: "/job.log", bytes: int64(len(text))}
}

// forkGrowingMemLog returns a log that holds text in memory and whose file
// is still open.
func forkGrowingMemLog(t *testing.T, text string) *forkJobLog {
	t.Helper()
	l := forkMemLog(t, text)
	f, err := l.fs.Open(l.path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	l.file = f
	return l
}

// Paging through valid UTF-8 with any limit makes progress and never
// splits a character.
func TestForkJobLogReadPaging(t *testing.T) {
	t.Parallel()
	const text = "a\u00e9\u20ac\U0001F600b\U0001F600\u00e9"
	for _, newLog := range []func(*testing.T, string) *forkJobLog{forkMemLog, forkGrowingMemLog} {
		l := newLog(t, text)
		for _, limit := range []int64{1, 2, 3, 5} {
			var got strings.Builder
			for offset := int64(0); offset < int64(len(text)); {
				resp, err := l.read(offset, limit)
				require.NoError(t, err)
				require.Greater(t, resp.NextOffset, offset, "limit %d offset %d", limit, offset)
				require.NotContains(t, resp.Data, "\uFFFD", "limit %d offset %d", limit, offset)
				_, _ = got.WriteString(resp.Data)
				offset = resp.NextOffset
			}
			require.Equal(t, text, got.String())
		}
	}
}

// A growing log whose first character is not all written reads empty, and
// one that is done returns the partial character, which JSON turns into
// U+FFFD. A read of invalid bytes makes progress also with limit 1.
func TestForkJobLogReadPartialChar(t *testing.T) {
	t.Parallel()
	resp, err := forkGrowingMemLog(t, "ab\xe2\x82").read(0, 10)
	require.NoError(t, err)
	require.Equal(t, "ab", resp.Data)
	require.Equal(t, int64(2), resp.NextOffset)
	resp, err = forkGrowingMemLog(t, "ab\xe2\x82").read(2, 10)
	require.NoError(t, err)
	require.Empty(t, resp.Data)
	require.Equal(t, int64(2), resp.NextOffset)
	resp, err = forkMemLog(t, "ab\xe2\x82").read(2, 10)
	require.NoError(t, err)
	require.Equal(t, "\xe2\x82", resp.Data)
	require.Equal(t, int64(4), resp.NextOffset)
	resp, err = forkMemLog(t, "\xff\xfe").read(0, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), resp.NextOffset)

	// Bytes at hand that no character can start with are read from a
	// growing log at once.
	for _, text := range []string{"\xc0", "\xe2\x78"} {
		resp, err = forkGrowingMemLog(t, text).read(0, 1)
		require.NoError(t, err)
		require.Equal(t, int64(1), resp.NextOffset, "%q", text)
		require.Equal(t, text[:1], resp.Data, "%q", text)
	}
}

// forkNoDeleteOpenFs refuses to remove a file that is open, as Windows
// does. Open reports each file it opened on opened, then waits for
// release.
type forkNoDeleteOpenFs struct {
	afero.Fs
	opened  chan struct{}
	release chan struct{}
	mu      sync.Mutex
	open    map[string]int
}

func (fs *forkNoDeleteOpenFs) Open(name string) (afero.File, error) {
	f, err := fs.Fs.Open(name)
	if err != nil {
		return nil, err
	}
	fs.mu.Lock()
	fs.open[name]++
	fs.mu.Unlock()
	fs.opened <- struct{}{}
	<-fs.release
	return &forkCountedFile{File: f, fs: fs, name: name}, nil
}

func (fs *forkNoDeleteOpenFs) Remove(name string) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.open[name] > 0 {
		return xerrors.Errorf("remove %s: the file is open", name)
	}
	return fs.Fs.Remove(name)
}

type forkCountedFile struct {
	afero.File
	fs   *forkNoDeleteOpenFs
	name string
}

func (f *forkCountedFile) Close() error {
	f.fs.mu.Lock()
	f.fs.open[f.name]--
	f.fs.mu.Unlock()
	return f.File.Close()
}

// A read holds the log's lock while its file is open, so an eviction
// during the read waits for it and removes the file also where an open
// file cannot be removed.
func TestForkJobLogEvictDuringRead(t *testing.T) {
	t.Parallel()
	const text = "0123456789"
	fs := &forkNoDeleteOpenFs{
		Fs:      afero.NewMemMapFs(),
		opened:  make(chan struct{}),
		release: make(chan struct{}),
		open:    map[string]int{},
	}
	require.NoError(t, afero.WriteFile(fs, "/job.log", []byte(text), 0o600))
	l := &forkJobLog{logger: slogtest.Make(t, nil), fs: fs, path: "/job.log", bytes: int64(len(text))}

	read := make(chan error, 1)
	go func() {
		_, err := l.read(0, 4)
		read <- err
	}()
	<-fs.opened
	held := !l.mu.TryLock()
	if !held {
		l.mu.Unlock()
	}
	evicted := make(chan struct{})
	go func() {
		l.evict()
		close(evicted)
	}()
	close(fs.release)
	require.NoError(t, <-read)
	<-evicted
	require.True(t, held, "the read did not hold the log's lock while its file was open")
	exists, err := afero.Exists(fs, "/job.log")
	require.NoError(t, err)
	require.False(t, exists)
}

func TestForkFreeBytes(t *testing.T) {
	t.Parallel()
	switch runtime.GOOS {
	case "linux", "darwin", "windows":
	default:
		t.Skip("the agent does not know the free space on this system")
	}
	free, err := forkFreeBytes(t.TempDir())
	require.NoError(t, err)
	require.Positive(t, free)
}
