package forktoolbridge_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/agent/x/forktoolbridge"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/websocket"
)

// relayPair returns a Relay on the agent end of a websocket and the coderd
// end of it.
func relayPair(t *testing.T) (*forktoolbridge.Relay, *websocket.Conn) {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	accepted := make(chan *websocket.Conn, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(rw, r, nil)
		if err != nil {
			return
		}
		accepted <- ws
		<-release
	}))
	peer, resp, err := websocket.Dial(ctx, strings.Replace(srv.URL, "http", "ws", 1), nil)
	require.NoError(t, err)
	if resp.Body != nil {
		_ = resp.Body.Close()
	}
	relay := forktoolbridge.NewRelay(testutil.TryReceive(ctx, t, accepted), 1<<16)
	t.Cleanup(func() {
		// The peer does not read, so a close handshake would wait out
		// its timeout.
		_ = peer.CloseNow()
		_ = relay.Close()
		close(release)
		srv.Close()
	})
	return relay, peer
}

// readRequest reads the next request frame from the coderd end.
func readRequest(ctx context.Context, t *testing.T, peer *websocket.Conn) forkclitool.Frame {
	t.Helper()
	typ, data, err := peer.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, websocket.MessageText, typ)
	frame, err := forkclitool.UnmarshalFrame(data)
	require.NoError(t, err)
	require.True(t, frame.Request())
	return frame
}

func writeFrame(ctx context.Context, t *testing.T, peer *websocket.Conn, frame forkclitool.Frame) {
	t.Helper()
	frame.Version = forkclitool.Version
	line, err := forkclitool.MarshalFrame(frame)
	require.NoError(t, err)
	require.NoError(t, peer.Write(ctx, websocket.MessageText, line))
}

func respond(ctx context.Context, t *testing.T, peer *websocket.Conn, id uint64, result any) {
	t.Helper()
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	writeFrame(ctx, t, peer, forkclitool.Frame{ID: id, Result: raw})
}

type whoamiResult struct {
	whoami forkclitool.Whoami
	err    error
}

func whoami(ctx context.Context, relay *forktoolbridge.Relay) <-chan whoamiResult {
	ch := make(chan whoamiResult, 1)
	go func() {
		w, err := relay.Whoami(ctx, forkclitool.WhoamiRequest{Version: forkclitool.Version})
		ch <- whoamiResult{w, err}
	}()
	return ch
}

func requireCode(t *testing.T, err error, code forkclitool.ErrorCode) {
	t.Helper()
	var cerr *forkclitool.Error
	require.True(t, xerrors.As(err, &cerr), "error %v is not a contract error", err)
	require.Equal(t, code, cerr.Code)
}

func TestRelayRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	relay, peer := relayPair(t)

	// Nothing is sent before Start, and a request that gives up first was
	// never sent.
	early, cancel := context.WithCancel(ctx)
	pending := whoami(early, relay)
	cancel()
	requireCode(t, testutil.TryReceive(ctx, t, pending).err, forkclitool.ErrorCanceled)

	relay.Start()
	got := whoami(ctx, relay)
	frame := readRequest(ctx, t, peer)
	require.Equal(t, forkclitool.MethodWhoami, frame.Method)
	require.EqualValues(t, 1, frame.ID)
	// A response to an ID nothing waits for is dropped.
	respond(ctx, t, peer, 99, forkclitool.Whoami{Version: "other"})
	respond(ctx, t, peer, frame.ID, forkclitool.Whoami{Version: forkclitool.Version})
	res := testutil.TryReceive(ctx, t, got)
	require.NoError(t, res.err)
	require.Equal(t, forkclitool.Version, res.whoami.Version)

	got = whoami(ctx, relay)
	frame = readRequest(ctx, t, peer)
	require.EqualValues(t, 2, frame.ID)
	writeFrame(ctx, t, peer, forkclitool.Frame{ID: frame.ID, Error: forkclitool.NewError(forkclitool.ErrorDenied, "no")})
	requireCode(t, testutil.TryReceive(ctx, t, got).err, forkclitool.ErrorDenied)

	// A result with an unknown field fails without a contract error.
	got = whoami(ctx, relay)
	frame = readRequest(ctx, t, peer)
	writeFrame(ctx, t, peer, forkclitool.Frame{ID: frame.ID, Result: json.RawMessage(`{"version":"x","extra":1}`)})
	res = testutil.TryReceive(ctx, t, got)
	require.Error(t, res.err)
	var cerr *forkclitool.Error
	require.False(t, xerrors.As(res.err, &cerr))
}

func TestRelayBadFrameCloses(t *testing.T) {
	t.Parallel()

	for name, frame := range map[string]forkclitool.Frame{
		"Request": {ID: 1, Method: forkclitool.MethodWhoami, Params: json.RawMessage(`{}`)},
		"IDZero":  {ID: 0, Error: forkclitool.NewError(forkclitool.ErrorUsage, "bad")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitShort)
			relay, peer := relayPair(t)
			relay.Start()
			got := whoami(ctx, relay)
			readRequest(ctx, t, peer)
			writeFrame(ctx, t, peer, frame)
			testutil.TryReceive(ctx, t, relay.Done())
			res := testutil.TryReceive(ctx, t, got)
			require.Error(t, res.err)
			_, err := relay.Whoami(ctx, forkclitool.WhoamiRequest{Version: forkclitool.Version})
			requireCode(t, err, forkclitool.ErrorUnavailable)
		})
	}

	t.Run("Binary", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		relay, peer := relayPair(t)
		relay.Start()
		require.NoError(t, peer.Write(ctx, websocket.MessageBinary, []byte("{}")))
		testutil.TryReceive(ctx, t, relay.Done())
	})
}

// TestRelayDrop checks that a call in flight when the stream drops fails
// with an error outside the contract, so the Server reports it uncertain.
func TestRelayDrop(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	relay, peer := relayPair(t)
	relay.Start()
	got := whoami(ctx, relay)
	readRequest(ctx, t, peer)
	require.NoError(t, peer.Close(websocket.StatusGoingAway, ""))
	testutil.TryReceive(ctx, t, relay.Done())
	res := testutil.TryReceive(ctx, t, got)
	require.Error(t, res.err)
	var cerr *forkclitool.Error
	require.False(t, xerrors.As(res.err, &cerr))

	_, err := relay.Call(ctx, forkclitool.CallRequest{Version: forkclitool.Version})
	requireCode(t, err, forkclitool.ErrorUnavailable)
}

// TestRelayResponseThenDrop checks that a response the peer sends right
// before it drops the stream still reaches the request.
func TestRelayResponseThenDrop(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	relay, peer := relayPair(t)
	relay.Start()
	got := whoami(ctx, relay)
	frame := readRequest(ctx, t, peer)
	respond(ctx, t, peer, frame.ID, forkclitool.Whoami{Version: forkclitool.Version})
	require.NoError(t, peer.CloseNow())
	testutil.TryReceive(ctx, t, relay.Done())
	res := testutil.TryReceive(ctx, t, got)
	require.NoError(t, res.err)
	require.Equal(t, forkclitool.Version, res.whoami.Version)
}

// TestRelayCanceledWriteKeepsStream checks that a request canceled while
// another request is being written, and a request canceled during its own
// write, both leave the stream open for the requests that follow.
func TestRelayCanceledWriteKeepsStream(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	relay, peer := relayPair(t)
	peer.SetReadLimit(-1)
	relay.Start()

	// The peer does not read yet, so a frame larger than the socket
	// buffers blocks in its write.
	big := make([]byte, 64<<20)
	for i := range big {
		big[i] = 'a'
	}
	input, err := json.Marshal(string(big))
	require.NoError(t, err)
	slowCtx, cancelSlow := context.WithCancel(ctx)
	slow := make(chan error, 1)
	go func() {
		_, err := relay.Call(slowCtx, forkclitool.CallRequest{Version: forkclitool.Version, ToolID: "x", Input: input})
		slow <- err
	}()
	typ, reader, err := peer.Reader(ctx)
	require.NoError(t, err)
	require.Equal(t, websocket.MessageText, typ)

	// The slow write has started. A request that waits for it gives up.
	waitCtx, cancelWait := context.WithCancel(ctx)
	waiting := whoami(waitCtx, relay)
	cancelWait()
	requireCode(t, testutil.TryReceive(ctx, t, waiting).err, forkclitool.ErrorCanceled)

	// The slow request gives up during its write, which still completes.
	cancelSlow()
	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	frame, err := forkclitool.UnmarshalFrame(data)
	require.NoError(t, err)
	require.Equal(t, forkclitool.MethodCall, frame.Method)
	require.Error(t, testutil.TryReceive(ctx, t, slow))
	select {
	case <-relay.Done():
		t.Fatal("a canceled request closed the stream")
	default:
	}

	got := whoami(ctx, relay)
	next := readRequest(ctx, t, peer)
	require.Equal(t, forkclitool.MethodWhoami, next.Method)
	respond(ctx, t, peer, next.ID, forkclitool.Whoami{Version: forkclitool.Version})
	res := testutil.TryReceive(ctx, t, got)
	require.NoError(t, res.err)
	require.Equal(t, forkclitool.Version, res.whoami.Version)
}

func TestRelayClosed(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	relay, peer := relayPair(t)
	go func() { _, _, _ = peer.Read(ctx) }()
	require.NoError(t, relay.Close())
	// Close before Start still fails requests instead of blocking them.
	_, err := relay.List(ctx, forkclitool.ListRequest{Version: forkclitool.Version})
	requireCode(t, err, forkclitool.ErrorUnavailable)
}

func TestRelayBusy(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	relay, peer := relayPair(t)
	relay.Start()

	const pending = 128
	var wg sync.WaitGroup
	errs := make(chan error, pending)
	for range pending {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := relay.Whoami(ctx, forkclitool.WhoamiRequest{Version: forkclitool.Version})
			errs <- err
		}()
	}
	ids := make([]uint64, 0, pending)
	for range pending {
		ids = append(ids, readRequest(ctx, t, peer).ID)
	}
	_, err := relay.Whoami(ctx, forkclitool.WhoamiRequest{Version: forkclitool.Version})
	requireCode(t, err, forkclitool.ErrorBusy)

	for _, id := range ids {
		respond(ctx, t, peer, id, forkclitool.Whoami{Version: forkclitool.Version})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}
