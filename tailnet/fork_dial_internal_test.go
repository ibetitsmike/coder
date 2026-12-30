package tailnet

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"

	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

func TestForkDialTCP(t *testing.T) {
	t.Parallel()

	type result struct {
		conn *gonet.TCPConn
		err  error
	}
	errRefused := xerrors.New("connection was refused")

	// start runs forkDialTCP. The fake dial announces each attempt and then
	// waits for its answer or for the end of its context, as gonet does.
	start := func(ctx context.Context, t *testing.T, clock quartz.Clock) (attempts chan struct{}, answers chan result, done chan result) {
		attempts, answers, done = make(chan struct{}), make(chan result), make(chan result, 1)
		logger := testutil.Logger(t)
		go func() {
			conn, err := forkDialTCP(ctx, logger, clock, netip.MustParseAddrPort("[::1]:4"),
				func(ctx context.Context, _ netip.AddrPort) (*gonet.TCPConn, error) {
					attempts <- struct{}{}
					select {
					case r := <-answers:
						return r.conn, r.err
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				})
			done <- result{conn: conn, err: err}
		}()
		return attempts, answers, done
	}

	t.Run("NoAnswer", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		dialCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		clock := quartz.NewMock(t)
		attempts, answers, done := start(dialCtx, t, clock)
		for _, limit := range []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second} {
			testutil.TryReceive(ctx, t, attempts)
			next, ok := clock.Peek()
			require.True(t, ok)
			require.Equal(t, limit, next)
			clock.Advance(limit).MustWait(ctx)
		}
		testutil.TryReceive(ctx, t, attempts)
		_, ok := clock.Peek()
		require.False(t, ok, "the last attempt must have no limit of its own")

		want := &gonet.TCPConn{}
		testutil.RequireSend(ctx, t, answers, result{conn: want})
		got := testutil.TryReceive(ctx, t, done)
		require.NoError(t, got.err)
		require.Same(t, want, got.conn)
	})

	t.Run("Refused", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		attempts, answers, done := start(ctx, t, quartz.NewMock(t))
		testutil.TryReceive(ctx, t, attempts)
		testutil.RequireSend(ctx, t, answers, result{err: errRefused})
		require.ErrorIs(t, testutil.TryReceive(ctx, t, done).err, errRefused)
	})

	t.Run("CallerCancels", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		dialCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		attempts, _, done := start(dialCtx, t, quartz.NewMock(t))
		testutil.TryReceive(ctx, t, attempts)
		cancel()
		require.ErrorIs(t, testutil.TryReceive(ctx, t, done).err, context.Canceled)
	})
}
