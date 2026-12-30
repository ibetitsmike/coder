//go:build linux

package forktoolbridge_test

import (
	"bufio"
	"errors"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/agent/x/forktoolbridge"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

type proc struct {
	cmd  *exec.Cmd
	out  chan string
	gate *os.File
}

type procOpts struct {
	// gate makes the test binary wait for proc.gate to close before its
	// second request.
	gate bool
}

// startProc starts a process in a new session. Its environment points the
// test binary at socket.
func startProc(t *testing.T, socket string, opts procOpts, name string, args ...string) *proc {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), peerHelperEnv+"="+socket)
	cmd.Stdout = w
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	p := &proc{cmd: cmd, out: make(chan string, 4)}
	if opts.gate {
		gr, gw, err := os.Pipe()
		require.NoError(t, err)
		defer gr.Close()
		cmd.ExtraFiles = []*os.File{gr}
		cmd.Env = append(cmd.Env, peerGateEnv+"=1")
		p.gate = gw
	}
	require.NoError(t, cmd.Start())
	_ = w.Close()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		if p.gate != nil {
			_ = p.gate.Close()
		}
		_ = r.Close()
	})
	go func() {
		defer close(p.out)
		s := bufio.NewScanner(r)
		for s.Scan() {
			p.out <- s.Text()
		}
	}()
	return p
}

func (p *proc) next(t *testing.T) string {
	t.Helper()
	return testutil.RequireReceive(testutil.Context(t, testutil.WaitMedium), t, p.out)
}

func requireFrame(t *testing.T, line string, code forkclitool.ErrorCode) {
	t.Helper()
	frame, err := forkclitool.UnmarshalFrame([]byte(line))
	require.NoError(t, err, line)
	if code == "" {
		require.Nil(t, frame.Error)
		return
	}
	require.NotNil(t, frame.Error)
	require.Equal(t, code, frame.Error.Code)
}

func listen(t *testing.T) (*forktoolbridge.Listener, string) {
	t.Helper()
	parent, err := os.MkdirTemp("", "ftb")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(parent) })
	ln, err := forktoolbridge.Listen(parent)
	require.NoError(t, err)
	return ln, strings.TrimPrefix(ln.Locator(), "unix:")
}

// serve binds the Server to the session of root.
func serve(t *testing.T, ln *forktoolbridge.Listener, root *proc) {
	t.Helper()
	verifier, err := forktoolbridge.NewSessionVerifier(root.cmd.Process.Pid)
	require.NoError(t, err)
	clock := quartz.NewMock(t)
	srv, err := forktoolbridge.Serve(ln, forktoolbridge.Config{
		Upstream: newFakeUpstream(), Verifier: verifier, Limits: testLimits,
		ExpiresAt: clock.Now().Add(time.Hour), Clock: clock,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })
}

func TestSessionVerifier(t *testing.T) {
	t.Parallel()

	t.Run("Root", func(t *testing.T) {
		t.Parallel()
		ln, socket := listen(t)
		root := startProc(t, socket, procOpts{}, os.Args[0])
		serve(t, ln, root)
		requireFrame(t, root.next(t), "")
		requireFrame(t, root.next(t), "")
	})

	t.Run("Descendant", func(t *testing.T) {
		t.Parallel()
		ln, socket := listen(t)
		root := startProc(t, socket, procOpts{}, "sh", "-c", `"$0"; true`, os.Args[0])
		serve(t, ln, root)
		requireFrame(t, root.next(t), "")
		requireFrame(t, root.next(t), "")
	})

	t.Run("Outsiders", func(t *testing.T) {
		t.Parallel()
		ln, socket := listen(t)
		root := startProc(t, socket, procOpts{}, "sleep", "60")
		serve(t, ln, root)

		// Another session of the same user.
		sibling := startProc(t, socket, procOpts{}, os.Args[0])
		require.Equal(t, "closed", sibling.next(t))

		// The process that serves the socket.
		conn, err := net.Dial("unix", socket)
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(testutil.WaitMedium)))
		_, err = conn.Read(make([]byte, 1))
		require.Error(t, err)
		require.False(t, isTimeout(err), "the connection stayed open")
	})

	t.Run("RootExits", func(t *testing.T) {
		t.Parallel()
		ln, socket := listen(t)
		root := startProc(t, socket, procOpts{gate: true}, "sh", "-c", `"$0"; true`, os.Args[0])
		serve(t, ln, root)
		requireFrame(t, root.next(t), "")

		// The client outlives the root, so the session has no leader.
		require.NoError(t, root.cmd.Process.Kill())
		_, err := root.cmd.Process.Wait()
		require.NoError(t, err)
		require.NoError(t, root.gate.Close())
		requireFrame(t, root.next(t), forkclitool.ErrorDenied)
	})

	t.Run("NotALeader", func(t *testing.T) {
		t.Parallel()
		_, err := forktoolbridge.NewSessionVerifier(os.Getpid())
		require.Error(t, err)
		require.NotErrorIs(t, err, forktoolbridge.ErrProcessExited)
	})

	t.Run("RootExited", func(t *testing.T) {
		t.Parallel()
		cmd := exec.Command("true")
		require.NoError(t, cmd.Start())
		pid := cmd.Process.Pid
		// Until Wait, the root is a zombie.
		require.Eventually(t, func() bool {
			_, err := forktoolbridge.NewSessionVerifier(pid)
			return errors.Is(err, forktoolbridge.ErrProcessExited)
		}, testutil.WaitShort, testutil.IntervalFast)
		require.NoError(t, cmd.Wait())
		_, err := forktoolbridge.NewSessionVerifier(pid)
		require.ErrorIs(t, err, forktoolbridge.ErrProcessExited)
	})
}
