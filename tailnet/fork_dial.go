package tailnet

import (
	"context"
	"net/netip"
	"time"

	"golang.org/x/xerrors"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"

	"cdr.dev/slog/v3"
	"github.com/coder/quartz"
)

const (
	forkDialFirstLimit = 2 * time.Second
	forkDialLastLimit  = 8 * time.Second
)

// forkDialTCP dials again from a new source port when an attempt gets no
// answer.
//
// The side that closes a TCP connection first keeps it in TIME_WAIT for 60
// seconds. The agent closes first after each API request, while the client
// frees the source port at once. If a later dial picks that port again, the
// gVisor stack of the agent drops each SYN without an answer: it hands a new
// SYN in TIME_WAIT only to a listening endpoint, and netstack accepts
// connections with a forwarder instead. Without a new port the dial stalls
// for up to a minute.
//
// Each limit is twice the one before, for slow links. The last attempt has no
// limit of its own, so a dial of an unreachable peer ends as it does without
// retries.
func forkDialTCP(
	ctx context.Context,
	logger slog.Logger,
	clock quartz.Clock,
	ipp netip.AddrPort,
	dial func(context.Context, netip.AddrPort) (*gonet.TCPConn, error),
) (*gonet.TCPConn, error) {
	attempt := 1
	for limit := forkDialFirstLimit; limit <= forkDialLastLimit; limit *= 2 {
		attemptCtx, cancel := context.WithCancel(ctx)
		timer := clock.AfterFunc(limit, cancel, "forkDialTCP")
		conn, err := dial(attemptCtx, ipp)
		timer.Stop()
		cancel()
		if err == nil || ctx.Err() != nil || !xerrors.Is(err, context.Canceled) {
			return conn, err
		}
		logger.Debug(ctx, "tcp dial got no answer, dialing again from a new source port",
			slog.F("addr_port", ipp), slog.F("attempt", attempt), slog.F("limit", limit))
		attempt++
	}
	return dial(ctx, ipp)
}
