// Package forktoolclitest serves a fake coder tool bridge for tests. It
// speaks the same frames as the relay of #722, with handlers in place of
// chatd.
package forktoolclitest

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// DefaultLimits are the limits a Bridge negotiates when it sets none.
var DefaultLimits = forkclitool.Limits{
	MaxRequestBytes:    1 << 20,
	MaxResultBytes:     4 << 20,
	MaxConcurrentCalls: 8,
	CallTimeoutMS:      600000,
}

// Bridge answers requests with its handlers. A nil handler answers
// unavailable.
type Bridge struct {
	Capabilities []forkclitool.Capability
	Limits       forkclitool.Limits

	Whoami   func(context.Context, forkclitool.WhoamiRequest) (forkclitool.Whoami, error)
	List     func(context.Context, forkclitool.ListRequest) (forkclitool.ListResult, error)
	Describe func(context.Context, forkclitool.DescribeRequest) (forkclitool.DescribeResult, error)
	Call     func(context.Context, forkclitool.CallRequest) (forkclitool.CallResult, error)
	Cancel   func(context.Context, forkclitool.CancelRequest) (forkclitool.CancelResult, error)
}

// Listen serves b on a new unix socket until the test ends and returns the
// bridge address.
func Listen(t testing.TB, b *Bridge) string {
	t.Helper()
	// A socket path has a short length limit, so it does not use
	// t.TempDir.
	dir, err := os.MkdirTemp("", "ctb")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "b.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		_ = listener.Close()
		wg.Wait()
		_ = os.RemoveAll(dir)
	})
	wg.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { _ = b.Serve(ctx, conn) })
		}
	})
	return "unix:" + path
}

// Serve answers frames on rwc until it closes or ctx ends.
func (b *Bridge) Serve(ctx context.Context, rwc io.ReadWriteCloser) error {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		<-ctx.Done()
		_ = rwc.Close()
	}()
	limits := b.Limits
	if limits == (forkclitool.Limits{}) {
		limits = DefaultLimits
	}

	var (
		writeMu  sync.Mutex
		wg       sync.WaitGroup
		mu       sync.Mutex
		inFlight int
	)
	defer func() {
		cancel()
		wg.Wait()
	}()
	write := func(frame forkclitool.Frame) {
		line, err := forkclitool.MarshalFrame(frame)
		if err != nil {
			panic(err)
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_, _ = rwc.Write(line)
	}
	respond := func(id uint64, result any, err error) {
		frame := forkclitool.Frame{Version: forkclitool.Version, ID: id}
		if err != nil {
			frame.Error = asError(err)
		} else if frame.Result, err = json.Marshal(result); err != nil {
			panic(err)
		}
		write(frame)
	}

	reader := bufio.NewReader(rwc)
	maxFrame := int64(forkclitool.MaxHelloBytes)
	hello := false
	for {
		line, err := readLine(reader, maxFrame)
		if err != nil {
			if errors.Is(err, errTooLarge) {
				respond(0, nil, forkclitool.NewError(forkclitool.ErrorTooLarge, err.Error()))
			}
			return err
		}
		frame, err := forkclitool.UnmarshalFrame(line)
		if err != nil || !frame.Request() {
			respond(0, nil, forkclitool.NewError(forkclitool.ErrorUsage, "unreadable frame"))
			return xerrors.Errorf("unreadable frame %q", line)
		}
		if !hello && frame.Method != forkclitool.MethodHello {
			respond(frame.ID, nil, forkclitool.NewError(forkclitool.ErrorUsage, "send hello first"))
			continue
		}
		if frame.Method == forkclitool.MethodHello {
			var req forkclitool.Hello
			if err := json.Unmarshal(frame.Params, &req); err != nil {
				respond(frame.ID, nil, forkclitool.NewError(forkclitool.ErrorUsage, err.Error()))
				continue
			}
			result, herr := forkclitool.Negotiate(req, b.Capabilities, limits)
			if herr != nil {
				respond(frame.ID, nil, herr)
				continue
			}
			hello = true
			maxFrame = limits.MaxRequestBytes
			respond(frame.ID, result, nil)
			continue
		}
		if frame.Method == forkclitool.MethodCall {
			mu.Lock()
			if inFlight >= limits.MaxConcurrentCalls {
				mu.Unlock()
				respond(frame.ID, nil, forkclitool.NewError(forkclitool.ErrorBusy, "too many calls run at once"))
				continue
			}
			inFlight++
			mu.Unlock()
		}
		wg.Go(func() {
			result, err := b.dispatch(ctx, frame)
			if frame.Method == forkclitool.MethodCall {
				mu.Lock()
				inFlight--
				mu.Unlock()
			}
			respond(frame.ID, result, err)
		})
	}
}

func (b *Bridge) dispatch(ctx context.Context, frame forkclitool.Frame) (any, error) {
	switch frame.Method {
	case forkclitool.MethodWhoami:
		return handle(ctx, frame.Params, b.Whoami)
	case forkclitool.MethodList:
		return handle(ctx, frame.Params, b.List)
	case forkclitool.MethodDescribe:
		return handle(ctx, frame.Params, b.Describe)
	case forkclitool.MethodCall:
		return handle(ctx, frame.Params, b.Call)
	case forkclitool.MethodCancel:
		return handle(ctx, frame.Params, b.Cancel)
	default:
		return nil, forkclitool.NewError(forkclitool.ErrorUsage, "unexpected "+string(frame.Method))
	}
}

func handle[Req, Res any](ctx context.Context, params json.RawMessage, fn func(context.Context, Req) (Res, error)) (any, error) {
	if fn == nil {
		return nil, forkclitool.NewError(forkclitool.ErrorUnavailable, "the fake bridge has no handler")
	}
	var req Req
	if err := json.Unmarshal(params, &req); err != nil {
		return nil, forkclitool.NewError(forkclitool.ErrorUsage, err.Error())
	}
	return fn(ctx, req)
}

func asError(err error) *forkclitool.Error {
	if e, ok := errors.AsType[*forkclitool.Error](err); ok {
		return e
	}
	return forkclitool.NewError(forkclitool.ErrorInternal, err.Error())
}

var errTooLarge = xerrors.New("frame too large")

func readLine(reader *bufio.Reader, limit int64) ([]byte, error) {
	var line []byte
	for {
		chunk, err := reader.ReadSlice('\n')
		if int64(len(line)+len(chunk)) > limit {
			return nil, errTooLarge
		}
		line = append(line, chunk...)
		switch {
		case err == nil:
			return line, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		default:
			return nil, err
		}
	}
}
