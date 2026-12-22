package forktoolbridge

import (
	"context"
	"encoding/json"
	"sync"

	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/websocket"
)

const (
	// maxRelayPending bounds the requests that wait for coderd. The
	// Server bounds calls by Limits.MaxConcurrentCalls and other requests
	// by maxReadRequests per connection, so this is only a backstop.
	maxRelayPending = 128
	// relayFrameOverhead is the room a response frame needs beyond its
	// result.
	relayFrameOverhead = 64 << 10
)

// Relay is the Upstream of a bridged process. It sends each request as one
// text message holding a forkclitool.Frame on the bridged process stream,
// with an ID it picks from 1, and waits for the response of that ID. It
// sends nothing before Start, so the agent can write BridgedStarted first.
//
// A request that finds the stream closed before it is written fails with
// unavailable, and one whose ctx ends first fails with canceled. After the
// write, a failure is not part of the contract, so the Server reports a
// call as uncertain and never resends it on its own.
type Relay struct {
	ws      *websocket.Conn
	ctx     context.Context
	cancel  context.CancelFunc
	started chan struct{}
	done    chan struct{}
	start   sync.Once
	stop    sync.Once

	mu      sync.Mutex
	closed  bool
	nextID  uint64
	pending map[uint64]chan forkclitool.Frame
}

// NewRelay takes ownership of ws. maxResultBytes is the result limit that
// coderd agreed to.
func NewRelay(ws *websocket.Conn, maxResultBytes int64) *Relay {
	ws.SetReadLimit(maxResultBytes + relayFrameOverhead)
	ctx, cancel := context.WithCancel(context.Background())
	return &Relay{
		ws:      ws,
		ctx:     ctx,
		cancel:  cancel,
		started: make(chan struct{}),
		done:    make(chan struct{}),
		pending: make(map[uint64]chan forkclitool.Frame),
	}
}

// Start lets requests through and starts reading responses.
func (r *Relay) Start() {
	r.start.Do(func() {
		close(r.started)
		go r.read()
	})
}

// Done is closed once the stream is closed.
func (r *Relay) Done() <-chan struct{} { return r.done }

// Close closes the stream and fails every waiting request. It waits for the
// close handshake of the peer, which the websocket bounds to 5 seconds.
func (r *Relay) Close() error {
	r.closeWith(websocket.StatusNormalClosure, "")
	return nil
}

func (r *Relay) closeWith(code websocket.StatusCode, reason string) {
	r.stop.Do(func() {
		r.mu.Lock()
		r.closed = true
		r.mu.Unlock()
		close(r.done)
		_ = r.ws.Close(code, reason)
		r.cancel()
	})
}

// read delivers responses to their requests. A response to an ID nothing
// waits for is dropped: its request gave up. Any other frame breaks the
// protocol and closes the stream.
func (r *Relay) read() {
	for {
		typ, data, err := r.ws.Read(r.ctx)
		if err != nil {
			r.closeWith(websocket.StatusGoingAway, "")
			return
		}
		frame, err := forkclitool.UnmarshalFrame(data)
		if typ != websocket.MessageText || err != nil || frame.Request() || frame.ID == 0 {
			r.closeWith(websocket.StatusPolicyViolation, "invalid frame")
			return
		}
		r.mu.Lock()
		ch, ok := r.pending[frame.ID]
		delete(r.pending, frame.ID)
		r.mu.Unlock()
		if ok {
			ch <- frame
		}
	}
}

func (r *Relay) Whoami(ctx context.Context, req forkclitool.WhoamiRequest) (forkclitool.Whoami, error) {
	return roundTrip[forkclitool.Whoami](ctx, r, forkclitool.MethodWhoami, req)
}

func (r *Relay) List(ctx context.Context, req forkclitool.ListRequest) (forkclitool.ListResult, error) {
	return roundTrip[forkclitool.ListResult](ctx, r, forkclitool.MethodList, req)
}

func (r *Relay) Describe(ctx context.Context, req forkclitool.DescribeRequest) (forkclitool.DescribeResult, error) {
	return roundTrip[forkclitool.DescribeResult](ctx, r, forkclitool.MethodDescribe, req)
}

func (r *Relay) Call(ctx context.Context, req forkclitool.CallRequest) (forkclitool.CallResult, error) {
	return roundTrip[forkclitool.CallResult](ctx, r, forkclitool.MethodCall, req)
}

func (r *Relay) Cancel(ctx context.Context, req forkclitool.CancelRequest) (forkclitool.CancelResult, error) {
	return roundTrip[forkclitool.CancelResult](ctx, r, forkclitool.MethodCancel, req)
}

var (
	errRelayClosed = forkclitool.NewError(forkclitool.ErrorUnavailable, "the chat is not connected")
	errRelayBusy   = forkclitool.NewError(forkclitool.ErrorBusy, "too many requests wait for the chat")
	errRelayCancel = forkclitool.NewError(forkclitool.ErrorCanceled, "the request was canceled before it was sent")
)

func roundTrip[T any](ctx context.Context, r *Relay, method forkclitool.Method, req any) (T, error) {
	var zero T
	params, err := json.Marshal(req)
	if err != nil {
		return zero, forkclitool.NewError(forkclitool.ErrorInternal, "the request cannot be encoded")
	}
	select {
	case <-r.started:
	case <-r.done:
		return zero, errRelayClosed
	case <-ctx.Done():
		return zero, errRelayCancel
	}

	ch := make(chan forkclitool.Frame, 1)
	r.mu.Lock()
	switch {
	case r.closed:
		r.mu.Unlock()
		return zero, errRelayClosed
	case len(r.pending) >= maxRelayPending:
		r.mu.Unlock()
		return zero, errRelayBusy
	case ctx.Err() != nil:
		r.mu.Unlock()
		return zero, errRelayCancel
	}
	r.nextID++
	id := r.nextID
	r.pending[id] = ch
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.pending, id)
		r.mu.Unlock()
	}()

	line, err := forkclitool.MarshalFrame(forkclitool.Frame{Version: forkclitool.Version, ID: id, Method: method, Params: params})
	if err != nil {
		return zero, forkclitool.NewError(forkclitool.ErrorInternal, "the request cannot be encoded")
	}
	if err := r.ws.Write(ctx, websocket.MessageText, line); err != nil {
		r.closeWith(websocket.StatusInternalError, "")
		return zero, xerrors.Errorf("send request: %w", err)
	}
	select {
	case frame := <-ch:
		if frame.Error != nil {
			return zero, frame.Error
		}
		var result T
		if err := decodeParams(frame.Result, &result); err != nil {
			return zero, xerrors.Errorf("decode result: %w", err)
		}
		return result, nil
	case <-r.done:
		return zero, xerrors.New("the chat disconnected before the response")
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}
