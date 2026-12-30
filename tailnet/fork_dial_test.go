package tailnet_test

import (
	"context"
	"io"
	"net"
	"net/netip"
	"reflect"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gvisor.dev/gvisor/pkg/tcpip/stack"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/tailnet"
	"github.com/coder/coder/v2/tailnet/tailnettest"
	"github.com/coder/coder/v2/testutil"
)

// TestForkDialReusedPort dials from a source port whose last connection the
// server closed first, so the server still has it in TIME_WAIT. The agent API
// closes each connection first.
func TestForkDialReusedPort(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	client, server, addr := forkDialPair(ctx, t)
	ln, err := server.Listen("tcp", ":4")
	require.NoError(t, err)
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	dst := netip.AddrPortFrom(addr, 4)
	first, err := client.DialContextTCP(ctx, dst)
	require.NoError(t, err)
	local, ok := first.LocalAddr().(*net.TCPAddr)
	require.True(t, ok)
	port := local.AddrPort().Port()
	_, err = io.Copy(io.Discard, first)
	require.NoError(t, err)
	require.NoError(t, first.Close())

	// Leave the client no other port, then all ports once the dial has
	// taken it.
	clientStack := forkDialStack(client)
	opened := clientStack.Stats().TCP.ActiveConnectionOpenings.Value()
	require.Eventually(t, func() bool { return clientStack.Stats().TCP.CurrentConnected.Value() == 0 },
		testutil.WaitShort, testutil.IntervalFast)
	require.Nil(t, clientStack.SetPortRange(port, port))
	go func() {
		assert.Eventually(t, func() bool { return clientStack.Stats().TCP.ActiveConnectionOpenings.Value() > opened },
			testutil.WaitShort, testutil.IntervalFast)
		assert.Nil(t, clientStack.SetPortRange(16000, 65535))
	}()

	// The dial may keep the port if the server accepts it again.
	start := time.Now()
	second, err := client.DialContextTCP(ctx, dst)
	require.NoError(t, err)
	defer second.Close()
	require.Less(t, time.Since(start), 10*time.Second)
}

// forkDialStack returns the gVisor stack of c, to see and set its TCP state.
func forkDialStack(c *tailnet.Conn) *stack.Stack {
	ns := reflect.ValueOf(c).Elem().FieldByName("netStack")
	f := ns.Elem().FieldByName("ipstack")
	return *(**stack.Stack)(unsafe.Pointer(f.UnsafeAddr()))
}

// forkDialPair returns two connected peers and the address of the server.
func forkDialPair(ctx context.Context, t *testing.T) (client, server *tailnet.Conn, addr netip.Addr) {
	logger := slog.Make()
	derpMap, _ := tailnettest.RunDERPAndSTUN(t)
	mk := func() (*tailnet.Conn, netip.Addr) {
		ip := tailnet.TailscaleServicePrefix.RandomAddr()
		c, err := tailnet.NewConn(&tailnet.Options{Addresses: []netip.Prefix{netip.PrefixFrom(ip, 128)}, Logger: logger, DERPMap: derpMap})
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		return c, ip
	}
	server, addr = mk()
	client, _ = mk()
	stitch(t, client, server)
	stitch(t, server, client)
	require.True(t, client.AwaitReachable(ctx, addr))
	return client, server, addr
}
