//go:build !linux

package forktoolbridge

import (
	"net"

	"golang.org/x/xerrors"
)

// SessionVerifier is only supported on Linux.
type SessionVerifier struct{}

// NewSessionVerifier fails, because no other platform can bind a peer to a
// process session.
func NewSessionVerifier(int) (*SessionVerifier, error) {
	return nil, xerrors.New("the tool bridge is not supported on this platform")
}

func (*SessionVerifier) Verify(*net.UnixConn) (Peer, error) {
	return nil, xerrors.New("the tool bridge is not supported on this platform")
}
