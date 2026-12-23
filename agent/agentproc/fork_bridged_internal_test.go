package agentproc

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/agent/x/forktoolbridge"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
	"github.com/coder/websocket"
)

func TestForkLaunchZeroValue(t *testing.T) {
	t.Parallel()

	cmd := exec.Command("true")
	cmd.Env = []string{"A=1"}
	attr := procSysProcAttr()
	cmd.SysProcAttr = attr
	forkLaunch{}.apply(cmd)
	require.Equal(t, []string{"A=1"}, cmd.Env)
	require.Same(t, attr, cmd.SysProcAttr)

	forkLaunch{env: []string{"B=2"}, setsid: true}.apply(cmd)
	require.Equal(t, []string{"A=1", "B=2"}, cmd.Env)
	require.NotNil(t, cmd.SysProcAttr)
}

func TestForkLogServeBridge(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	sink := testutil.NewFakeSink(t)
	logger := sink.Logger()

	forkLogServeBridge(ctx, logger, xerrors.Errorf("bind: %w", forktoolbridge.ErrProcessExited))
	forkLogServeBridge(ctx, logger, xerrors.New("the root process does not lead its session"))
	entries := sink.Entries()
	require.Len(t, entries, 2)
	require.Equal(t, slog.LevelDebug, entries[0].Level)
	require.Equal(t, "command ended before the tool bridge opened", entries[0].Message)
	require.Equal(t, slog.LevelWarn, entries[1].Level)
	require.Equal(t, "serve tool bridge", entries[1].Message)
}

// forkDialBridged dials the bridged route of handler for chatID with extra
// headers and returns the HTTP status of a refusal.
func forkDialBridged(t *testing.T, handler http.Handler, header http.Header) (*websocket.Conn, int) {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	ws, resp, err := websocket.Dial(ctx, strings.Replace(forkHTTPServer(t, handler), "http", "ws", 1)+"/fork-bridged", &websocket.DialOptions{HTTPHeader: header})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		require.NotNil(t, resp, err)
		return nil, resp.StatusCode
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	return ws, http.StatusSwitchingProtocols
}

func TestForkBridgedRefusals(t *testing.T) {
	t.Parallel()

	api, handler := forkTestAPI(t, quartz.NewReal())
	chatID := uuid.New()

	_, code := forkDialBridged(t, handler, forkChatHeaders(uuid.Nil, uuid.Nil))
	require.Equal(t, http.StatusBadRequest, code)
	_, code = forkDialBridged(t, handler, forkChatHeaders(chatID, uuid.New()))
	require.Equal(t, http.StatusBadRequest, code)
	// Without a tool call table the agent cannot bridge.
	_, code = forkDialBridged(t, handler, forkChatHeaders(chatID, uuid.Nil))
	require.Equal(t, http.StatusNotImplemented, code)
	require.Empty(t, api.manager.list(chatID))
}

func forkHTTPServer(t *testing.T, handler http.Handler) string {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv.URL
}
