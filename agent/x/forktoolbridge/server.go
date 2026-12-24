// Package forktoolbridge serves the local channel of the `coder tool` CLI
// (#717) for one bridged process on the agent (#722). It speaks the frames
// of codersdk/x/forkclitool, answers hello locally and forwards every other
// request to an Upstream. Nothing starts a Server yet.
package forktoolbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/quartz"
)

const (
	// maxSocketPath stays below the smallest sun_path of the supported
	// platforms.
	maxSocketPath = 100
	// helloTimeout bounds how long a connection may wait before hello.
	helloTimeout = 10 * time.Second
	// writeTimeout bounds one response write. A write that misses it closes
	// the connection.
	writeTimeout = 10 * time.Second
	// maxReadRequests bounds whoami, list and describe requests in flight
	// on one connection.
	maxReadRequests = 4
	// DefaultMaxConns bounds the connections of one Server.
	DefaultMaxConns = 8
)

// Upstream forwards the requests of one binding. It must return when ctx is
// done. A contract failure is a *forkclitool.Error. Any other error from
// Call means the outcome of the call is unknown.
type Upstream interface {
	Whoami(ctx context.Context, req forkclitool.WhoamiRequest) (forkclitool.Whoami, error)
	List(ctx context.Context, req forkclitool.ListRequest) (forkclitool.ListResult, error)
	Describe(ctx context.Context, req forkclitool.DescribeRequest) (forkclitool.DescribeResult, error)
	Call(ctx context.Context, req forkclitool.CallRequest) (forkclitool.CallResult, error)
	Cancel(ctx context.Context, req forkclitool.CancelRequest) (forkclitool.CancelResult, error)
}

// Verifier admits the peer of a new connection.
type Verifier interface {
	Verify(conn *net.UnixConn) (Peer, error)
}

// Peer is an admitted peer. Check runs before each request, and a failure
// closes the connection.
type Peer interface {
	Check() error
}

type Config struct {
	Upstream     Upstream
	Verifier     Verifier
	Limits       forkclitool.Limits
	Capabilities []forkclitool.Capability
	// ExpiresAt closes the Server.
	ExpiresAt time.Time
	// MaxConns defaults to DefaultMaxConns.
	MaxConns int
	Clock    quartz.Clock
	Logger   slog.Logger
}

// ErrProcessExited means the process has exited.
var ErrProcessExited = xerrors.New("the process has exited")

var errSocketPathTooLong = xerrors.Errorf("socket path is longer than %d bytes", maxSocketPath)

// fallbackSocketParent holds the socket when the temporary directory gives a
// path that is too long.
const fallbackSocketParent = "/tmp"

// Listener is the socket of one binding, in a directory only the agent user
// can enter.
type Listener struct {
	dir  string
	path string
	ln   *net.UnixListener
}

// Listen creates a socket in a new directory under parent.
func Listen(parent string) (*Listener, error) {
	parent, err := filepath.Abs(parent)
	if err != nil {
		return nil, xerrors.Errorf("resolve socket parent: %w", err)
	}
	dir, err := os.MkdirTemp(parent, "tb")
	if err != nil {
		return nil, xerrors.Errorf("create socket directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, xerrors.Errorf("restrict socket directory: %w", err)
	}
	path := filepath.Join(dir, "s")
	if len(path) > maxSocketPath {
		_ = os.RemoveAll(dir)
		return nil, errSocketPathTooLong
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, xerrors.Errorf("listen: %w", err)
	}
	return &Listener{dir: dir, path: path, ln: ln}, nil
}

// ListenTemp creates a socket under the temporary directory, or under /tmp
// when that path would be too long.
func ListenTemp() (*Listener, error) {
	parent := os.TempDir()
	ln, err := Listen(parent)
	if errors.Is(err, errSocketPathTooLong) && filepath.Clean(parent) != fallbackSocketParent {
		return Listen(fallbackSocketParent)
	}
	return ln, err
}

// Locator is the CODER_TOOL_BRIDGE value of the socket.
func (l *Listener) Locator() string { return "unix:" + l.path }

// Close closes the socket and removes its directory.
func (l *Listener) Close() error {
	err := l.ln.Close()
	if rmErr := os.RemoveAll(l.dir); rmErr != nil && err == nil {
		err = rmErr
	}
	return err
}

// Server serves one Listener until Close or ExpiresAt.
type Server struct {
	cfg      Config
	listener *Listener
	ctx      context.Context
	cancel   context.CancelFunc
	expiry   *quartz.Timer
	wg       sync.WaitGroup

	mu     sync.Mutex
	closed bool
	conns  map[*conn]struct{}
	// calls holds every call this Server forwarded, by RequestID, so a
	// RequestID never runs twice.
	calls    map[uuid.UUID]*call
	inFlight int
	// finished lists the finished calls that keep their outcome, oldest
	// first.
	finished []uuid.UUID
}

// Serve takes ownership of l and serves it.
func Serve(l *Listener, cfg Config) (*Server, error) {
	if cfg.Upstream == nil || cfg.Verifier == nil {
		return nil, xerrors.New("upstream and verifier are required")
	}
	limits := cfg.Limits
	if limits.MaxRequestBytes <= 0 || limits.MaxResultBytes <= 0 || limits.MaxConcurrentCalls <= 0 || limits.CallTimeoutMS <= 0 {
		return nil, xerrors.New("every limit must be positive")
	}
	if cfg.MaxConns <= 0 {
		cfg.MaxConns = DefaultMaxConns
	}
	if cfg.Clock == nil {
		cfg.Clock = quartz.NewReal()
	}
	until := cfg.ExpiresAt.Sub(cfg.Clock.Now())
	if until <= 0 {
		return nil, xerrors.New("the binding has expired")
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:      cfg,
		listener: l,
		ctx:      ctx,
		cancel:   cancel,
		conns:    make(map[*conn]struct{}),
		calls:    make(map[uuid.UUID]*call),
	}
	s.mu.Lock()
	s.expiry = cfg.Clock.AfterFunc(until, func() { _ = s.Close() }, "forktoolbridge", "expiry")
	s.wg.Add(1)
	s.mu.Unlock()
	go s.accept()
	return s, nil
}

// Close revokes the binding: it stops accepting, closes every connection,
// cancels forwarded calls and waits for them to return.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	conns := make([]*conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	expiry := s.expiry
	s.mu.Unlock()

	expiry.Stop()
	s.cancel()
	err := s.listener.Close()
	for _, c := range conns {
		c.shutdown()
	}
	s.wg.Wait()
	return err
}

func (s *Server) accept() {
	defer s.wg.Done()
	for {
		nc, err := s.listener.ln.AcceptUnix()
		if err != nil {
			return
		}
		s.admit(nc)
	}
}

func (s *Server) admit(nc *net.UnixConn) {
	peer, err := s.cfg.Verifier.Verify(nc)
	if err != nil {
		s.cfg.Logger.Debug(s.ctx, "tool bridge peer rejected")
		_ = nc.Close()
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	c := &conn{
		s: s, nc: nc, peer: peer, ctx: ctx, cancel: cancel,
		calls:   newSlots(s.cfg.Limits.MaxConcurrentCalls),
		reads:   newSlots(maxReadRequests),
		cancels: newSlots(maxCancelRequests),
	}
	s.mu.Lock()
	if s.closed || len(s.conns) >= s.cfg.MaxConns {
		s.mu.Unlock()
		cancel()
		c.closeWith(forkclitool.NewError(forkclitool.ErrorBusy, "too many connections"))
		return
	}
	s.conns[c] = struct{}{}
	s.wg.Add(1)
	s.mu.Unlock()
	go c.serve()
}

type conn struct {
	s    *Server
	nc   *net.UnixConn
	peer Peer
	// ctx ends with the connection or the Server.
	ctx    context.Context
	cancel context.CancelFunc
	wmu    sync.Mutex
	// hmu orders new handlers against shutdown.
	hmu      sync.Mutex
	handlers sync.WaitGroup
	// calls, reads and cancels are this connection's slots for each kind
	// of request.
	calls   slots
	reads   slots
	cancels slots
}

// slots bounds one kind of request on a connection.
type slots struct {
	// requests holds the requests being handled.
	requests chan struct{}
	// replies holds the handlers that are running or waiting to write. It
	// is as large as requests, so the reader waits for it only while
	// responses are not being read.
	replies chan struct{}
}

func newSlots(n int) slots {
	return slots{requests: make(chan struct{}, n), replies: make(chan struct{}, n)}
}

// shutdown runs after the Server context ends. It waits for the handlers,
// which then answer, and closes the connection.
func (c *conn) shutdown() {
	c.hmu.Lock()
	defer c.hmu.Unlock()
	c.handlers.Wait()
	_ = c.nc.Close()
}

var errFrameTooLarge = xerrors.New("frame too large")

func (c *conn) serve() {
	defer func() {
		_ = c.nc.Close()
		c.cancel()
		c.handlers.Wait()
		c.s.mu.Lock()
		delete(c.s.conns, c)
		c.s.mu.Unlock()
		c.s.wg.Done()
	}()

	reader := bufio.NewReader(c.nc)
	limit := int64(forkclitool.MaxHelloBytes)
	hello := false
	_ = c.nc.SetReadDeadline(time.Now().Add(helloTimeout))
	for {
		line, err := readLine(reader, limit)
		if errors.Is(err, errFrameTooLarge) {
			c.closeWith(forkclitool.NewError(forkclitool.ErrorTooLarge, "the frame exceeds the request limit"))
			return
		}
		if err != nil {
			return
		}
		frame, err := forkclitool.UnmarshalFrame(line)
		if err != nil || !frame.Request() {
			c.closeWith(forkclitool.NewError(forkclitool.ErrorUsage, "the frame is not a valid request"))
			return
		}
		if c.peer.Check() != nil {
			c.closeWith(forkclitool.NewError(forkclitool.ErrorDenied, "the connection is not bound to this process"))
			return
		}
		switch {
		case frame.Method == forkclitool.MethodHello && hello:
			c.respondError(frame.ID, forkclitool.NewError(forkclitool.ErrorUsage, "hello was already sent"))
		case frame.Method == forkclitool.MethodHello:
			if c.hello(frame) {
				hello = true
				limit = c.s.cfg.Limits.MaxRequestBytes
				_ = c.nc.SetReadDeadline(time.Time{})
			}
		case !hello:
			c.respondError(frame.ID, forkclitool.NewError(forkclitool.ErrorUsage, "the first request must be hello"))
		case frame.Method == forkclitool.MethodCancel:
			c.acquire(c.cancels, frame)
		case frame.Method == forkclitool.MethodCall:
			c.acquire(c.calls, frame)
		default:
			c.acquire(c.reads, frame)
		}
	}
}

func (c *conn) acquire(sl slots, frame forkclitool.Frame) {
	select {
	case sl.requests <- struct{}{}:
		c.run(sl, frame)
	default:
		c.respondError(frame.ID, forkclitool.NewError(forkclitool.ErrorBusy, "too many requests in flight"))
	}
}

// run handles frame in a new goroutine. The request slot is free before
// the response is written, so a client may send its next request at once.
// The reply slot is held until the response is written.
func (c *conn) run(sl slots, frame forkclitool.Frame) {
	select {
	case sl.replies <- struct{}{}:
	case <-c.ctx.Done():
		<-sl.requests
		return
	}
	c.hmu.Lock()
	if c.s.ctx.Err() != nil {
		c.hmu.Unlock()
		<-sl.requests
		c.respondError(frame.ID, forkclitool.NewError(forkclitool.ErrorGrantExpired, "the binding has ended"))
		<-sl.replies
		return
	}
	c.handlers.Add(1)
	c.hmu.Unlock()
	go func() {
		defer c.handlers.Done()
		defer func() { <-sl.replies }()
		result, cerr := c.handle(frame)
		<-sl.requests
		if cerr != nil && cerr.Code == forkclitool.ErrorUnavailable && c.s.ctx.Err() != nil {
			cerr = forkclitool.NewError(forkclitool.ErrorGrantExpired, "the binding has ended")
		}
		if cerr != nil {
			c.respondError(frame.ID, cerr)
			return
		}
		c.respond(frame, result)
	}()
}

func (c *conn) hello(frame forkclitool.Frame) bool {
	var req forkclitool.Hello
	if err := decodeParams(frame.Params, &req); err != nil {
		c.respondError(frame.ID, forkclitool.NewError(forkclitool.ErrorUsage, "invalid hello"))
		return false
	}
	result, cerr := forkclitool.Negotiate(req, c.s.cfg.Capabilities, c.s.cfg.Limits)
	if cerr != nil {
		c.respondError(frame.ID, cerr)
		return false
	}
	c.s.cfg.Logger.Debug(c.ctx, "tool bridge hello admitted",
		slog.F("version", result.Version),
		slog.F("capabilities", result.Capabilities))
	c.respond(frame, result)
	return true
}

// handle decodes and forwards one request.
func (c *conn) handle(frame forkclitool.Frame) (any, *forkclitool.Error) {
	ctx := c.ctx
	up := c.s.cfg.Upstream
	switch frame.Method {
	case forkclitool.MethodWhoami:
		var req forkclitool.WhoamiRequest
		if cerr := decodeRequest(frame.Params, &req); cerr != nil {
			return nil, cerr
		}
		return readResult(up.Whoami(ctx, req))
	case forkclitool.MethodList:
		var req forkclitool.ListRequest
		if cerr := decodeRequest(frame.Params, &req); cerr != nil {
			return nil, cerr
		}
		return readResult(up.List(ctx, req))
	case forkclitool.MethodDescribe:
		var req forkclitool.DescribeRequest
		if cerr := decodeRequest(frame.Params, &req); cerr != nil {
			return nil, cerr
		}
		return readResult(up.Describe(ctx, req))
	case forkclitool.MethodCancel:
		return c.handleCancel(frame.Params)
	case forkclitool.MethodCall:
		return c.handleCall(frame.Params)
	default:
		return nil, forkclitool.NewError(forkclitool.ErrorUsage, "unknown method")
	}
}

// readResult maps an Upstream failure of a request without effects. Any
// error that is not part of the contract may be retried.
func readResult[T any](result T, err error) (any, *forkclitool.Error) {
	if err == nil {
		return result, nil
	}
	var cerr *forkclitool.Error
	if errors.As(err, &cerr) {
		return nil, cerr
	}
	return nil, forkclitool.NewError(forkclitool.ErrorUnavailable, "the workspace could not reach the chat")
}

// decodeRequest strictly decodes the params of a request after hello.
func decodeRequest(params json.RawMessage, dst any) *forkclitool.Error {
	if err := decodeParams(params, dst); err != nil {
		return forkclitool.NewError(forkclitool.ErrorUsage, "invalid request")
	}
	var envelope struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(params, &envelope) != nil || envelope.Version != forkclitool.Version {
		return forkclitool.NewError(forkclitool.ErrorVersionMismatch, "the request version is not "+forkclitool.Version)
	}
	return nil
}

func decodeParams(params json.RawMessage, dst any) error {
	decoder := json.NewDecoder(bytes.NewReader(params))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	if decoder.More() {
		return xerrors.New("trailing data")
	}
	return nil
}

func (c *conn) respond(frame forkclitool.Frame, result any) {
	raw, err := json.Marshal(result)
	if err != nil || int64(len(raw)) > c.s.cfg.Limits.MaxResultBytes {
		code := forkclitool.ErrorInternal
		if frame.Method == forkclitool.MethodCall {
			code = forkclitool.ErrorUncertain
		}
		c.respondError(frame.ID, forkclitool.NewError(code, "the result exceeds the result limit"))
		return
	}
	c.write(forkclitool.Frame{Version: forkclitool.Version, ID: frame.ID, Result: raw})
}

func (c *conn) respondError(id uint64, cerr *forkclitool.Error) {
	c.write(forkclitool.Frame{Version: forkclitool.Version, ID: id, Error: cerr})
}

// closeWith sends an error with ID 0 and closes the connection.
func (c *conn) closeWith(cerr *forkclitool.Error) {
	c.respondError(0, cerr)
	_ = c.nc.Close()
}

func (c *conn) write(frame forkclitool.Frame) {
	line, err := forkclitool.MarshalFrame(frame)
	if err != nil {
		return
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.nc.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := c.nc.Write(line); err != nil {
		_ = c.nc.Close()
	}
}

// readLine reads one newline-terminated frame of at most limit bytes.
func readLine(r *bufio.Reader, limit int64) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if int64(len(line)+len(bytes.TrimSuffix(chunk, []byte("\n")))) > limit {
			return nil, errFrameTooLarge
		}
		line = append(line, chunk...)
		if err == nil {
			return line, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
	}
}
