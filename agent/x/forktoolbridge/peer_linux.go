//go:build linux

package forktoolbridge

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
	"golang.org/x/xerrors"
)

// SessionVerifier admits peers that run as the agent's user in the session
// of one root process. The root must lead its session, so only it and its
// descendants can be in it. A peer is identified by its PID and start time,
// so a reused PID does not pass.
type SessionVerifier struct {
	root procID
	uid  uint32
	stat func(pid int) (procStat, error)
}

type procID struct {
	pid   int
	start uint64
}

type procStat struct {
	session int
	start   uint64
}

// Supported reports whether this platform can serve a bridged process.
func Supported() bool { return true }

// NewSessionVerifier binds a verifier to rootPID, which must lead its
// session.
func NewSessionVerifier(rootPID int) (*SessionVerifier, error) {
	return bindSessionVerifier(rootPID, uint32(os.Geteuid()), readStat) //nolint:gosec // G115: euid is never negative.
}

func bindSessionVerifier(rootPID int, uid uint32, stat func(int) (procStat, error)) (*SessionVerifier, error) {
	st, err := stat(rootPID)
	if err != nil {
		return nil, err
	}
	if st.session != rootPID {
		return nil, xerrors.New("the root process does not lead its session")
	}
	return &SessionVerifier{root: procID{pid: rootPID, start: st.start}, uid: uid, stat: stat}, nil
}

func (v *SessionVerifier) Verify(conn *net.UnixConn) (Peer, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return nil, xerrors.Errorf("socket: %w", err)
	}
	var cred *unix.Ucred
	var credErr error
	err = raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	})
	if err == nil {
		err = credErr
	}
	if err != nil {
		return nil, xerrors.Errorf("peer credentials: %w", err)
	}
	return v.admit(cred.Uid, int(cred.Pid))
}

// admit decides on a peer from its socket credentials.
func (v *SessionVerifier) admit(uid uint32, pid int) (Peer, error) {
	if uid != v.uid || pid <= 0 {
		return nil, xerrors.New("the peer is not the agent user")
	}
	st, err := v.stat(pid)
	if err != nil {
		return nil, err
	}
	peer := &sessionPeer{v: v, id: procID{pid: pid, start: st.start}}
	if err := peer.Check(); err != nil {
		return nil, err
	}
	return peer, nil
}

type sessionPeer struct {
	v  *SessionVerifier
	id procID
}

// Check confirms that the root still runs and leads its session, and that
// the peer is the same process and still in it.
func (p *sessionPeer) Check() error {
	root, err := p.v.stat(p.v.root.pid)
	if err != nil {
		return err
	}
	if root.start != p.v.root.start || root.session != p.v.root.pid {
		return xerrors.New("the root process has changed")
	}
	st, err := p.v.stat(p.id.pid)
	if err != nil {
		return err
	}
	if st.start != p.id.start || st.session != p.v.root.pid {
		return xerrors.New("the peer is not in the root's session")
	}
	return nil
}

// readStat reads the session and start time of a process from
// /proc/<pid>/stat.
func readStat(pid int) (procStat, error) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ESRCH) {
		return procStat{}, ErrProcessExited
	}
	if err != nil {
		return procStat{}, xerrors.Errorf("read process stat: %w", err)
	}
	// The command name may contain spaces and parentheses, so the fields
	// start after the last closing parenthesis, at field 3 (state).
	end := strings.LastIndexByte(string(raw), ')')
	if end < 0 {
		return procStat{}, xerrors.New("malformed process stat")
	}
	fields := strings.Fields(string(raw[end+1:]))
	// Fields 6 (session) and 22 (starttime) of proc(5).
	if len(fields) < 20 {
		return procStat{}, xerrors.New("malformed process stat")
	}
	session, err := strconv.Atoi(fields[3])
	if err != nil {
		return procStat{}, xerrors.New("malformed process stat")
	}
	start, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return procStat{}, xerrors.New("malformed process stat")
	}
	if fields[0] == "Z" || fields[0] == "X" {
		return procStat{}, ErrProcessExited
	}
	return procStat{session: session, start: start}, nil
}
