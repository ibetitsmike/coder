//go:build linux

package agentproc

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/agent/agentchat"
	"github.com/coder/coder/v2/agent/agenttoolcall"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
	"github.com/coder/websocket"
)

// forkBridgedPeerEnv makes TestForkBridgedPeerHelper a `coder tool` client
// of CODER_TOOL_BRIDGE: it sends hello and whoami and prints each response.
const forkBridgedPeerEnv = "AGENTPROC_TEST_BRIDGED_PEER"

func TestForkBridgedPeerHelper(t *testing.T) {
	t.Parallel()
	if os.Getenv(forkBridgedPeerEnv) == "" {
		t.Skip("helper process")
	}
	conn, err := net.Dial("unix", strings.TrimPrefix(os.Getenv(forkclitool.BridgeEnv), "unix:"))
	require.NoError(t, err)
	defer conn.Close()
	r := bufio.NewReader(conn)
	for id, req := range []struct {
		method forkclitool.Method
		params any
	}{
		{forkclitool.MethodHello, forkclitool.Hello{Versions: []string{forkclitool.Version}}},
		{forkclitool.MethodWhoami, forkclitool.WhoamiRequest{Version: forkclitool.Version}},
	} {
		raw, err := json.Marshal(req.params)
		require.NoError(t, err)
		line, err := forkclitool.MarshalFrame(forkclitool.Frame{Version: forkclitool.Version, ID: uint64(id + 1), Method: req.method, Params: raw}) //nolint:gosec // Two requests.
		require.NoError(t, err)
		_, err = conn.Write(line)
		require.NoError(t, err)
		resp, err := r.ReadBytes('\n')
		require.NoError(t, err)
		_, _ = fmt.Printf("PEER %s", resp)
	}
}

// forkBridgedTestAPI returns an API with a tool call table, served with the
// chat and tool call middleware the agent uses, and the cancel route.
func forkBridgedTestAPI(t *testing.T, clock quartz.Clock) (*API, http.Handler) {
	t.Helper()
	api, _ := forkTestAPI(t, clock)
	table := agenttoolcall.New(quartz.NewReal(), api.CancelToolCall)
	api.ForkSetToolCalls(table)
	r := chi.NewRouter()
	r.Use(agentchat.Middleware, table.Middleware)
	r.Mount("/tool-calls", table.Routes())
	r.Mount("/", api.Routes())
	return api, r
}

func forkBridgedStart(command string) forkclitool.BridgedStart {
	return forkclitool.BridgedStart{
		Version:    forkclitool.BridgedVersion,
		ToolCallID: uuid.New(),
		BindingID:  uuid.New(),
		Process:    forkclitool.ProcessRequest{Command: command, Env: map[string]string{"FORK_TEST": "1"}},
		TTLMS:      testutil.WaitLong.Milliseconds(),
		Limits: forkclitool.Limits{
			MaxRequestBytes:    1 << 16,
			MaxResultBytes:     1 << 16,
			MaxConcurrentCalls: 2,
			CallTimeoutMS:      testutil.WaitShort.Milliseconds(),
		},
	}
}

// forkOpenBridged sends start on a new bridged stream of chatID and returns
// the stream and the agent's answer.
func forkOpenBridged(ctx context.Context, t *testing.T, handler http.Handler, chatID uuid.UUID, start forkclitool.BridgedStart) (*websocket.Conn, forkclitool.BridgedStarted) {
	t.Helper()
	ws, code := forkDialBridged(t, handler, forkChatHeaders(chatID, uuid.Nil))
	require.Equal(t, http.StatusSwitchingProtocols, code)
	data, err := json.Marshal(start)
	require.NoError(t, err)
	require.NoError(t, ws.Write(ctx, websocket.MessageText, data))
	typ, data, err := ws.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, websocket.MessageText, typ)
	var started forkclitool.BridgedStarted
	require.NoError(t, json.Unmarshal(data, &started))
	require.Equal(t, forkclitool.BridgedVersion, started.Version)
	return ws, started
}

func forkRequireStreamClosed(ctx context.Context, t *testing.T, ws *websocket.Conn) {
	t.Helper()
	_, _, err := ws.Read(ctx)
	require.Error(t, err)
	require.NoError(t, ctx.Err(), "the stream stayed open")
}

func TestForkBridged(t *testing.T) {
	t.Parallel()

	t.Run("ToolCallsReachCoderd", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		api, handler := forkBridgedTestAPI(t, quartz.NewReal())
		sink := testutil.NewFakeSink(t)
		api.logger = sink.Logger()
		chatID := uuid.New()
		start := forkBridgedStart(fmt.Sprintf("%s=1 exec %q -test.run='^TestForkBridgedPeerHelper$' -test.v", forkBridgedPeerEnv, os.Args[0]))
		start.Process.Env["FORK_TEST"] = "bridge-env-" + uuid.NewString()

		ws, started := forkOpenBridged(ctx, t, handler, chatID, start)
		require.Nil(t, started.Error)
		require.True(t, started.Bridged)
		require.False(t, started.Replayed)
		require.Equal(t, start.ToolCallID.String(), started.ProcessID)
		digest, err := forkclitool.HexLaunchDigest(forkclitool.BridgedLaunch(start, chatID))
		require.NoError(t, err)
		require.Equal(t, digest, started.LaunchDigest)

		proc, ok := api.manager.get(chatID, started.ProcessID)
		require.True(t, ok)
		sid, err := unix.Getsid(proc.cmd.Process.Pid)
		require.NoError(t, err)
		require.Equal(t, proc.cmd.Process.Pid, sid, "the process leads its own session")

		// Hello stays local, so whoami is the first request coderd sees.
		_, data, err := ws.Read(ctx)
		require.NoError(t, err)
		frame, err := forkclitool.UnmarshalFrame(data)
		require.NoError(t, err)
		require.Equal(t, forkclitool.MethodWhoami, frame.Method)
		result, err := json.Marshal(forkclitool.Whoami{Version: forkclitool.Version, Grant: forkclitool.Grant{ChatID: chatID, ProcessID: started.ProcessID}})
		require.NoError(t, err)
		line, err := forkclitool.MarshalFrame(forkclitool.Frame{Version: forkclitool.Version, ID: frame.ID, Result: result})
		require.NoError(t, err)
		require.NoError(t, ws.Write(ctx, websocket.MessageText, line))

		// The stream closes once the process exits.
		forkRequireStreamClosed(ctx, t, ws)
		testutil.TryReceive(ctx, t, proc.done)
		out, _ := proc.output()
		require.Contains(t, out, chatID.String(), out)
		require.Contains(t, out, "--- PASS: TestForkBridgedPeerHelper", out)

		// The agent logs the admitted hello with its grant scope, and never
		// the command, its environment or the socket.
		admitted := sink.Entries(func(e slog.SinkEntry) bool { return e.Message == "tool bridge hello admitted" })
		require.Len(t, admitted, 1)
		require.Equal(t, slog.LevelDebug, admitted[0].Level)
		fields := map[string]any{}
		for _, f := range admitted[0].Fields {
			fields[f.Name] = f.Value
		}
		require.Equal(t, chatID, fields["chat_id"])
		require.Equal(t, start.ToolCallID, fields["tool_call_id"])
		require.Equal(t, forkclitool.Version, fields["version"])
		require.Contains(t, fields, "capabilities")
		for _, e := range sink.Entries() {
			line := fmt.Sprint(e.Message, e.Fields)
			require.NotContains(t, line, start.Process.Command)
			require.NotContains(t, line, start.Process.Env["FORK_TEST"])
			require.NotContains(t, line, forkclitool.BridgeEnv)
			require.NotContains(t, line, "unix:")
		}
	})

	t.Run("RepeatReplaysWithoutBridge", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		api, handler := forkBridgedTestAPI(t, quartz.NewReal())
		chatID := uuid.New()
		start := forkBridgedStart("sleep 60")

		first, started := forkOpenBridged(ctx, t, handler, chatID, start)
		require.True(t, started.Bridged)
		again, replayed := forkOpenBridged(ctx, t, handler, chatID, start)
		require.Nil(t, replayed.Error)
		require.True(t, replayed.Replayed)
		require.False(t, replayed.Bridged)
		require.Empty(t, replayed.LaunchDigest)
		require.Equal(t, started.ProcessID, replayed.ProcessID)
		forkRequireStreamClosed(ctx, t, again)

		// A plain start of the same tool call returns the same process.
		w := forkPost(t, handler, "/start", start.Process, forkChatHeaders(chatID, start.ToolCallID))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp workspacesdk.StartProcessResponse
		require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
		require.Equal(t, started.ProcessID, resp.ID)
		require.Len(t, api.manager.list(chatID), 1)
		forkKill(ctx, t, api, chatID, started.ProcessID)
		forkRequireStreamClosed(ctx, t, first)
	})

	t.Run("DropKeepsProcess", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		api, handler := forkBridgedTestAPI(t, quartz.NewReal())
		chatID := uuid.New()
		ws, started := forkOpenBridged(ctx, t, handler, chatID, forkBridgedStart("sleep 60"))
		require.True(t, started.Bridged)
		require.NoError(t, ws.Close(websocket.StatusGoingAway, ""))

		require.Eventually(t, func() bool { return api.fork.bridgedStreams.Load() == 0 }, testutil.WaitShort, testutil.IntervalFast)
		proc, ok := api.manager.get(chatID, started.ProcessID)
		require.True(t, ok)
		require.True(t, proc.info().Running)
		forkKill(ctx, t, api, chatID, started.ProcessID)
	})

	t.Run("CanceledToolCall", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		api, handler := forkBridgedTestAPI(t, quartz.NewReal())
		chatID := uuid.New()
		start := forkBridgedStart("sleep 60")
		w := forkPost(t, handler, "/tool-calls/"+start.ToolCallID.String()+"/cancel", nil, forkChatHeaders(chatID, uuid.Nil))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())

		ws, started := forkOpenBridged(ctx, t, handler, chatID, start)
		require.NotNil(t, started.Error)
		require.Equal(t, forkclitool.ErrorCanceled, started.Error.Code)
		require.Empty(t, started.ProcessID)
		forkRequireStreamClosed(ctx, t, ws)
		require.Empty(t, api.manager.list(chatID))
	})

	t.Run("TTLCountsFromReceipt", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		mClock := quartz.NewMock(t)
		api, handler := forkBridgedTestAPI(t, mClock)
		chatID := uuid.New()
		start := forkBridgedStart("sleep 60")
		ttl := 10 * time.Minute
		start.TTLMS = ttl.Milliseconds()
		const late = time.Minute

		now := mClock.Trap().Now()
		expiry := mClock.Trap().AfterFunc("forktoolbridge", "expiry")
		defer expiry.Close()
		timer := mClock.Trap().NewTimer("agentproc", "bridged")
		defer timer.Close()

		ws, code := forkDialBridged(t, handler, forkChatHeaders(chatID, uuid.Nil))
		require.Equal(t, http.StatusSwitchingProtocols, code)
		data, err := json.Marshal(start)
		require.NoError(t, err)
		require.NoError(t, ws.Write(ctx, websocket.MessageText, data))

		// The agent reads the start, then the process start takes late.
		received := now.MustWait(ctx)
		require.Contains(t, received.Tags, "bridged")
		received.MustRelease(ctx)
		starting := now.MustWait(ctx)
		mClock.Advance(late).MustWait(ctx)
		starting.MustRelease(ctx)
		now.Close()

		call := expiry.MustWait(ctx)
		require.Equal(t, ttl-late, call.Duration, "the binding expires a TTL after receipt")
		call.MustRelease(ctx)
		call = timer.MustWait(ctx)
		require.Equal(t, ttl-late, call.Duration, "the stream ends a TTL after receipt")
		call.MustRelease(ctx)

		_, data, err = ws.Read(ctx)
		require.NoError(t, err)
		var started forkclitool.BridgedStarted
		require.NoError(t, json.Unmarshal(data, &started))
		require.Nil(t, started.Error)
		require.True(t, started.Bridged)
		forkKill(ctx, t, api, chatID, started.ProcessID)
		forkRequireStreamClosed(ctx, t, ws)
	})

	t.Run("TooManyStreams", func(t *testing.T) {
		t.Parallel()
		api, handler := forkBridgedTestAPI(t, quartz.NewReal())
		chatID := uuid.New()
		api.fork.bridgedStreams.Store(forkMaxBridgedStreams)
		_, code := forkDialBridged(t, handler, forkChatHeaders(chatID, uuid.Nil))
		require.Equal(t, http.StatusServiceUnavailable, code)
		require.EqualValues(t, forkMaxBridgedStreams, api.fork.bridgedStreams.Load())
		require.Empty(t, api.manager.list(chatID))
	})

	t.Run("InvalidStart", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		api, handler := forkBridgedTestAPI(t, quartz.NewReal())
		chatID := uuid.New()
		ws, code := forkDialBridged(t, handler, forkChatHeaders(chatID, uuid.Nil))
		require.Equal(t, http.StatusSwitchingProtocols, code)
		require.NoError(t, ws.Write(ctx, websocket.MessageText, []byte(`{"version":"`+forkclitool.BridgedVersion+`","process":{}}`)))
		_, _, err := ws.Read(ctx)
		require.Equal(t, websocket.StatusPolicyViolation, websocket.CloseStatus(err))
		require.Empty(t, api.manager.list(chatID))
	})

	t.Run("OtherVersion", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		api, handler := forkBridgedTestAPI(t, quartz.NewReal())
		chatID := uuid.New()
		ws, code := forkDialBridged(t, handler, forkChatHeaders(chatID, uuid.Nil))
		require.Equal(t, http.StatusSwitchingProtocols, code)
		require.NoError(t, ws.Write(ctx, websocket.MessageText, []byte(`{"version":"x","future":true}`)))
		typ, data, err := ws.Read(ctx)
		require.NoError(t, err)
		require.Equal(t, websocket.MessageText, typ)
		var started forkclitool.BridgedStarted
		require.NoError(t, json.Unmarshal(data, &started))
		require.Equal(t, forkclitool.BridgedVersion, started.Version)
		require.NotNil(t, started.Error)
		require.Equal(t, forkclitool.ErrorVersionMismatch, started.Error.Code)
		require.Empty(t, started.ProcessID)
		_, _, err = ws.Read(ctx)
		require.Equal(t, websocket.StatusNormalClosure, websocket.CloseStatus(err))
		require.Empty(t, api.manager.list(chatID))
	})
}

// TestForkBridgedKillsTree checks that a kill of a bridged process through
// the signal route or a tool call cancel also kills what it put in the
// background, because the process leads its own session and process group.
func TestForkBridgedKillsTree(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"Signal", "Cancel"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			api, handler := forkBridgedTestAPI(t, quartz.NewReal())
			chatID := uuid.New()
			start := forkBridgedStart("sleep 300 & echo child=$!; wait")
			ws, started := forkOpenBridged(ctx, t, handler, chatID, start)
			require.True(t, started.Bridged)
			proc, ok := api.manager.get(chatID, started.ProcessID)
			require.True(t, ok)

			var child int
			require.Eventually(t, func() bool {
				out, _ := proc.output()
				_, after, found := strings.Cut(out, "child=")
				if !found || !strings.Contains(after, "\n") {
					return false
				}
				child, _ = strconv.Atoi(strings.TrimSpace(strings.SplitN(after, "\n", 2)[0]))
				return child > 0
			}, testutil.WaitShort, testutil.IntervalFast)

			if name == "Signal" {
				w := forkPost(t, handler, "/"+started.ProcessID+"/signal", workspacesdk.SignalProcessRequest{Signal: "kill"}, forkChatHeaders(chatID, uuid.Nil))
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			} else {
				w := forkPost(t, handler, "/tool-calls/"+start.ToolCallID.String()+"/cancel", nil, forkChatHeaders(chatID, uuid.Nil))
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			}
			testutil.TryReceive(ctx, t, proc.done)
			forkRequireStreamClosed(ctx, t, ws)
			require.Eventually(t, func() bool { return forkProcessGone(child) }, testutil.WaitShort, testutil.IntervalFast)
		})
	}
}

// forkKill kills the process tree of id and waits for the process to exit,
// so the test does not wait out the cleanup of a running process.
func forkKill(ctx context.Context, t *testing.T, api *API, chatID uuid.UUID, id string) {
	t.Helper()
	proc, ok := api.manager.get(chatID, id)
	require.True(t, ok)
	require.NoError(t, api.manager.signal(chatID, id, "kill"))
	testutil.TryReceive(ctx, t, proc.done)
}

// forkProcessGone reports whether pid no longer runs. A zombie that waits
// for its reaper does not run.
func forkProcessGone(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return true
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	// The state follows the command name in parentheses.
	i := strings.LastIndexByte(string(data), ')')
	return i >= 0 && i+2 < len(data) && data[i+2] == 'Z'
}
