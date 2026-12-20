// Package forktoolcli is the client side of the `coder tool` CLI (#719). It
// speaks the forkclitool wire contract to the bridge of a Coder Agents bash
// call. The parser and formatter take no host input on their own, so chatd
// can reuse them for restricted literal invocations (#724).
package forktoolcli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// frameOverhead is the room a response frame needs around its result.
const frameOverhead = forkclitool.MaxHelloBytes

// writeGrace is how long a write may run on after its context ends. A
// frame that finishes in time keeps the connection, so an interrupted
// call can still be canceled on it.
const writeGrace = time.Second

// errHelloFirst reports a request before the hello exchange ended.
var errHelloFirst = xerrors.New("the hello exchange must finish before any other request")

// Conn is a forkclitool.Client on one bridge connection. Requests may run
// concurrently. A transport failure closes the connection and fails every
// pending request.
type Conn struct {
	rwc io.ReadWriteCloser
	// writer holds one token. A request takes it to write its frame, and
	// gives up waiting when its context ends.
	writer chan struct{}
	// maxFrame bounds a frame the bridge sends, with its newline.
	maxFrame atomic.Int64

	mu      sync.Mutex
	nextID  uint64
	pending map[uint64]chan forkclitool.Frame
	hello   *forkclitool.HelloResult
	helloID uint64
	err     error
	done    chan struct{}
}

var _ forkclitool.Client = (*Conn)(nil)

// NewConn starts reading frames from rwc. The caller must call Hello
// first, then Close.
func NewConn(rwc io.ReadWriteCloser) *Conn {
	c := &Conn{
		rwc:     rwc,
		writer:  make(chan struct{}, 1),
		pending: map[uint64]chan forkclitool.Frame{},
		done:    make(chan struct{}),
	}
	c.writer <- struct{}{}
	c.maxFrame.Store(forkclitool.MaxHelloBytes)
	go c.readLoop()
	return c
}

// Close closes the connection and fails pending requests.
func (c *Conn) Close() error {
	c.fail(xerrors.New("bridge connection closed"))
	<-c.done
	return nil
}

// Err returns the error that ended the connection, or nil while it is
// open. A request that fails with a *forkclitool.Error while Err is nil
// got that error from the bridge, or was refused before it was sent.
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Negotiated returns the hello result, or false before it arrived.
func (c *Conn) Negotiated() (forkclitool.HelloResult, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hello == nil {
		return forkclitool.HelloResult{}, false
	}
	return *c.hello, true
}

// Hello runs the hello exchange. The read loop checks the result and
// applies its limits before it reads the next frame.
func (c *Conn) Hello(ctx context.Context, req forkclitool.Hello) (forkclitool.HelloResult, error) {
	var result forkclitool.HelloResult
	if err := c.roundTrip(ctx, forkclitool.MethodHello, req, &result); err != nil {
		return forkclitool.HelloResult{}, err
	}
	return result, nil
}

// negotiate checks a hello result.
func negotiate(raw json.RawMessage) (forkclitool.HelloResult, error) {
	var result forkclitool.HelloResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return forkclitool.HelloResult{}, xerrors.Errorf("decode hello result: %w", err)
	}
	if result.Version != forkclitool.Version {
		return forkclitool.HelloResult{}, xerrors.Errorf("the bridge chose version %q, not %s", result.Version, forkclitool.Version)
	}
	limits := result.Limits
	if limits.MaxRequestBytes <= 0 || limits.MaxResultBytes <= 0 || limits.MaxConcurrentCalls <= 0 || limits.CallTimeoutMS <= 0 {
		return forkclitool.HelloResult{}, xerrors.Errorf("the bridge sent invalid limits %+v", limits)
	}
	return result, nil
}

func (c *Conn) Whoami(ctx context.Context, req forkclitool.WhoamiRequest) (forkclitool.Whoami, error) {
	var result forkclitool.Whoami
	err := c.roundTrip(ctx, forkclitool.MethodWhoami, req, &result)
	return result, err
}

func (c *Conn) List(ctx context.Context, req forkclitool.ListRequest) (forkclitool.ListResult, error) {
	var result forkclitool.ListResult
	err := c.roundTrip(ctx, forkclitool.MethodList, req, &result)
	return result, err
}

func (c *Conn) Describe(ctx context.Context, req forkclitool.DescribeRequest) (forkclitool.DescribeResult, error) {
	var result forkclitool.DescribeResult
	err := c.roundTrip(ctx, forkclitool.MethodDescribe, req, &result)
	return result, err
}

func (c *Conn) Call(ctx context.Context, req forkclitool.CallRequest) (forkclitool.CallResult, error) {
	var result forkclitool.CallResult
	err := c.roundTrip(ctx, forkclitool.MethodCall, req, &result)
	return result, err
}

func (c *Conn) Cancel(ctx context.Context, req forkclitool.CancelRequest) (forkclitool.CancelResult, error) {
	var result forkclitool.CancelResult
	err := c.roundTrip(ctx, forkclitool.MethodCancel, req, &result)
	return result, err
}

// roundTrip sends one request and decodes its result. A request that does
// not fit the negotiated limit fails with too_large before it is sent.
func (c *Conn) roundTrip(ctx context.Context, method forkclitool.Method, params, result any) error {
	rawParams, err := json.Marshal(params)
	if err != nil {
		return xerrors.Errorf("marshal %s params: %w", method, err)
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return err
	}
	maxRequest := int64(forkclitool.MaxHelloBytes)
	switch {
	case method == forkclitool.MethodHello:
		if c.helloID != 0 {
			c.mu.Unlock()
			return xerrors.New("hello was already sent on this connection")
		}
	case c.hello == nil:
		c.mu.Unlock()
		return errHelloFirst
	default:
		maxRequest = c.hello.Limits.MaxRequestBytes
	}
	c.nextID++
	id := c.nextID
	line, err := forkclitool.MarshalFrame(forkclitool.Frame{
		Version: forkclitool.Version,
		ID:      id,
		Method:  method,
		Params:  rawParams,
	})
	if err != nil {
		c.mu.Unlock()
		return xerrors.Errorf("encode %s request: %w", method, err)
	}
	if int64(len(line)) > maxRequest {
		c.mu.Unlock()
		return forkclitool.NewError(forkclitool.ErrorTooLarge,
			fmt.Sprintf("the %s request is %d bytes, more than the limit of %d", method, len(line), maxRequest))
	}
	if method == forkclitool.MethodHello {
		c.helloID = id
	}
	response := make(chan forkclitool.Frame, 1)
	c.pending[id] = response
	c.mu.Unlock()

	select {
	case <-c.writer:
	case <-c.done:
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.pending, id)
		return c.err
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return ctx.Err()
	}
	// A bridge that stops reading must not hold the caller long past its
	// context. A partly written frame breaks the stream, so the
	// connection closes.
	written := make(chan struct{})
	stopWatch := context.AfterFunc(ctx, func() {
		timer := time.NewTimer(writeGrace)
		defer timer.Stop()
		select {
		case <-written:
		case <-timer.C:
			c.fail(xerrors.Errorf("write the %s request: %w", method, ctx.Err()))
		}
	})
	_, err = c.rwc.Write(line)
	close(written)
	stopWatch()
	c.writer <- struct{}{}
	if err != nil {
		c.fail(xerrors.Errorf("write to the bridge: %w", err))
	}

	decode := func(frame forkclitool.Frame) error {
		if frame.Error != nil {
			return frame.Error
		}
		if err := json.Unmarshal(frame.Result, result); err != nil {
			return xerrors.Errorf("decode %s result: %w", method, err)
		}
		return nil
	}
	select {
	case frame := <-response:
		return decode(frame)
	case <-c.done:
		// A response delivered just before the connection ended still
		// counts.
		select {
		case frame := <-response:
			return decode(frame)
		default:
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.err
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return ctx.Err()
	}
}

// fail records the first error, closes the connection and wakes every
// pending request.
func (c *Conn) fail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return
	}
	c.err = err
	_ = c.rwc.Close()
}

func (c *Conn) readLoop() {
	defer close(c.done)
	reader := bufio.NewReader(c.rwc)
	for {
		line, err := readLine(reader, c.maxFrame.Load())
		if err != nil {
			c.fail(err)
			return
		}
		if err := c.deliver(line); err != nil {
			c.fail(err)
			return
		}
	}
}

func (c *Conn) deliver(line []byte) error {
	frame, err := forkclitool.UnmarshalFrame(line)
	if err != nil {
		return xerrors.Errorf("the bridge sent an invalid frame: %w", err)
	}
	if frame.Request() {
		return xerrors.Errorf("the bridge sent a %s request", frame.Method)
	}
	if frame.ID == 0 {
		// The relay rejected a frame it could not read and closes the
		// connection, so every pending request ends with its error.
		return frame.Error
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if frame.ID > c.nextID {
		return xerrors.Errorf("the bridge answered request %d, which was never sent", frame.ID)
	}
	response, ok := c.pending[frame.ID]
	if c.hello == nil {
		if frame.ID != c.helloID {
			return xerrors.Errorf("the bridge answered request %d before hello", frame.ID)
		}
		if !ok {
			// Limits come only from the answer to a hello that still
			// waits for it.
			return xerrors.New("the bridge answered hello after it was abandoned")
		}
	}
	if c.hello == nil && frame.Error == nil {
		// The next frame may already be as large as the negotiated
		// limit, so the limit applies before the loop reads it.
		hello, err := negotiate(frame.Result)
		if err != nil {
			return err
		}
		c.maxFrame.Store(hello.Limits.MaxResultBytes + frameOverhead)
		c.hello = &hello
	}
	if !ok {
		// The request was abandoned when its context ended.
		return nil
	}
	delete(c.pending, frame.ID)
	response <- frame
	return nil
}

// readLine reads one frame and its newline. A frame longer than limit, or
// a stream that ends inside a frame, is a transport failure.
func readLine(reader *bufio.Reader, limit int64) ([]byte, error) {
	var line []byte
	for {
		chunk, err := reader.ReadSlice('\n')
		if int64(len(line)+len(chunk)) > limit {
			return nil, xerrors.Errorf("the bridge sent a frame larger than %d bytes", limit)
		}
		line = append(line, chunk...)
		switch {
		case err == nil:
			return bytes.TrimSuffix(line, []byte("\n")), nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF) && len(line) > 0:
			return nil, xerrors.New("the bridge closed the connection inside a frame")
		case errors.Is(err, io.EOF):
			return nil, xerrors.New("the bridge closed the connection")
		default:
			return nil, xerrors.Errorf("read from the bridge: %w", err)
		}
	}
}
