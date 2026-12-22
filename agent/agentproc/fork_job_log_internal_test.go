package agentproc

import (
	"net/url"
	"runtime"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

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
	var q forkJobLogQuota
	a, b := uuid.New(), uuid.New()

	got, cut := q.reserve(lim, a, 6)
	require.Equal(t, int64(6), got)
	require.Empty(t, cut)
	got, cut = q.reserve(lim, a, 6)
	require.Equal(t, int64(4), got)
	require.Equal(t, workspacesdk.ForkJobLogCutChatQuota, cut)
	got, cut = q.reserve(lim, b, 10)
	require.Equal(t, int64(5), got)
	require.Equal(t, workspacesdk.ForkJobLogCutAgentQuota, cut)
	got, cut = q.reserve(lim, b, 1)
	require.Zero(t, got)
	require.Equal(t, workspacesdk.ForkJobLogCutAgentQuota, cut)

	q.release(a, 10)
	q.release(b, 5)
	require.Zero(t, q.agent)
	require.Empty(t, q.chats)
	q.release(a, 0)
	require.Zero(t, q.agent)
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
