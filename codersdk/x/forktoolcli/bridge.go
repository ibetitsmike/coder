package forktoolcli

import (
	"context"
	"io"
	"net"
	"path/filepath"
	"strings"

	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// EnvBridge names the environment variable with the bridge address of a
// Coder Agents bash call. The address only locates the bridge. It carries
// no secret, and the bridge verifies the calling process itself (#722).
const EnvBridge = "CODER_TOOL_BRIDGE"

// ErrNoBridge reports that the process has no bridge, so it does not run
// inside a Coder Agents bash call. There is deliberately no fallback to a
// Coder login.
var ErrNoBridge = xerrors.New(
	"coder tool runs only inside a Coder Agents bash call, and " + EnvBridge + " is not set; " +
		"it never uses a Coder login or session token")

// Dialer opens one bridge connection.
type Dialer func(ctx context.Context) (io.ReadWriteCloser, error)

// BridgeDialer returns the dialer for a bridge address. The only form is
// `unix:<absolute socket path>`.
func BridgeDialer(address string) (Dialer, error) {
	if address == "" {
		return nil, ErrNoBridge
	}
	scheme, path, ok := strings.Cut(address, ":")
	if !ok || scheme != "unix" {
		return nil, xerrors.Errorf("%s=%q is not supported: the bridge address must be unix:<absolute socket path>", EnvBridge, address)
	}
	if !filepath.IsAbs(path) {
		return nil, xerrors.Errorf("%s=%q: the socket path must be absolute", EnvBridge, address)
	}
	return func(ctx context.Context) (io.ReadWriteCloser, error) {
		var dialer net.Dialer
		conn, err := dialer.DialContext(ctx, "unix", path)
		if err != nil {
			return nil, xerrors.Errorf("connect to the coder tool bridge at %s: %w; "+
				"the bash call that started this command may have ended", path, err)
		}
		return conn, nil
	}, nil
}

// Capabilities lists what this CLI supports.
var Capabilities = []forkclitool.Capability{
	forkclitool.CapabilityStdin,
	forkclitool.CapabilityAttach,
	forkclitool.CapabilityCancel,
}

// Connect dials the bridge and runs the hello exchange.
func Connect(ctx context.Context, dial Dialer, client forkclitool.ClientInfo) (*Conn, error) {
	rwc, err := dial(ctx)
	if err != nil {
		return nil, err
	}
	conn := NewConn(rwc)
	_, err = conn.Hello(ctx, forkclitool.Hello{
		Versions:     []string{forkclitool.Version},
		Capabilities: Capabilities,
		Client:       client,
	})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}
