package reconnectingpty

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	"github.com/coder/coder/v2/agent/agentexec"
	"github.com/coder/coder/v2/agent/agentssh"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/pty"
	"github.com/coder/coder/v2/testutil"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m, testutil.GoleakOptions...)
}

func TestWithTerminalEnv(t *testing.T) {
	t.Parallel()

	defaultLocale := "C.UTF-8"
	if runtime.GOOS == "darwin" {
		defaultLocale = "UTF-8"
	}

	tests := []struct {
		name           string
		env            []string
		wantLCCTYPE    string
		wantLCCTYPESet bool
	}{
		{
			name:           "adds locale when missing",
			env:            []string{"PATH=/bin"},
			wantLCCTYPE:    defaultLocale,
			wantLCCTYPESet: true,
		},
		{
			name:           "adds locale when lang is not utf8",
			env:            []string{"LANG=C"},
			wantLCCTYPE:    defaultLocale,
			wantLCCTYPESet: true,
		},
		{
			name: "keeps utf8 lang",
			env:  []string{"LANG=C.UTF-8"},
		},
		{
			name: "keeps unhyphenated utf8 lang",
			env:  []string{"LANG=C.UTF8"},
		},
		{
			name:           "keeps utf8 ctype",
			env:            []string{"LC_CTYPE=C.UTF-8"},
			wantLCCTYPE:    "C.UTF-8",
			wantLCCTYPESet: true,
		},
		{
			name:           "overrides non utf8 ctype",
			env:            []string{"LANG=C.UTF-8", "LC_CTYPE=C"},
			wantLCCTYPE:    defaultLocale,
			wantLCCTYPESet: true,
		},
		{
			name: "keeps utf8 lc all",
			env:  []string{"LC_ALL=C.UTF-8"},
		},
		{
			name: "preserves non empty lc all",
			env:  []string{"LC_ALL=C"},
		},
		{
			name:           "ignores empty lc all",
			env:            []string{"LC_ALL="},
			wantLCCTYPE:    defaultLocale,
			wantLCCTYPESet: true,
		},
		{
			name: "continues after empty lc all",
			env:  []string{"LC_ALL=", "LANG=C.UTF-8"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := withTerminalEnv(tt.env)
			term, ok := envValue(got, "TERM")
			require.True(t, ok)
			require.Equal(t, xterm256Color, term)

			wantLCCTYPE := tt.wantLCCTYPE
			wantLCCTYPESet := tt.wantLCCTYPESet
			if runtime.GOOS == "windows" {
				wantLCCTYPE, wantLCCTYPESet = envValue(tt.env, "LC_CTYPE")
			}

			locale, ok := envValue(got, "LC_CTYPE")
			require.Equal(t, wantLCCTYPESet, ok)
			if wantLCCTYPESet {
				require.Equal(t, wantLCCTYPE, locale)
			}
		})
	}
}

// stubPTY records writes and resizes instead of touching a real terminal.
type stubPTY struct {
	mutex   sync.Mutex
	writes  []string
	resizes [][2]uint16
}

var _ pty.PTYCmd = (*stubPTY)(nil)

func (*stubPTY) Close() error             { return nil }
func (*stubPTY) OutputReader() io.Reader  { return strings.NewReader("") }
func (s *stubPTY) InputWriter() io.Writer { return (*stubPTYInput)(&s.writes) }

func (s *stubPTY) Resize(height uint16, width uint16) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.resizes = append(s.resizes, [2]uint16{height, width})
	return nil
}

type stubPTYInput []string

func (s *stubPTYInput) Write(p []byte) (int, error) {
	*s = append(*s, string(p))
	return len(p), nil
}

// runRequests drives readConnLoop over one JSON request per message and
// returns when the connection closes.
func runRequests(t *testing.T, ptty *stubPTY, reqs ...workspacesdk.ReconnectingPTYRequest) {
	t.Helper()

	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		readConnLoop(context.Background(), server, ptty, prometheus.NewCounterVec(
			prometheus.CounterOpts{}, []string{"error_type"},
		), testutil.Logger(t))
	}()

	// net.Pipe is unbuffered, so the writer runs beside the read loop.
	go func() {
		for _, req := range reqs {
			data, err := json.Marshal(req)
			if err != nil {
				return
			}
			if _, err := client.Write(append(data, '\n')); err != nil {
				return
			}
		}
		_ = client.Close()
	}()

	select {
	case <-done:
	case <-time.After(testutil.WaitShort):
		t.Fatal("readConnLoop did not exit")
	}
}

func TestReconnectingPTYResizeOnlyDoesNotWrite(t *testing.T) {
	t.Parallel()

	ptty := &stubPTY{}
	runRequests(t, ptty, workspacesdk.ReconnectingPTYRequest{Height: 40, Width: 120})
	require.Empty(t, ptty.writes)
	require.Equal(t, [][2]uint16{{40, 120}}, ptty.resizes)
}

func TestReconnectingPTYDataAndResize(t *testing.T) {
	t.Parallel()

	t.Run("Both", func(t *testing.T) {
		t.Parallel()

		ptty := &stubPTY{}
		runRequests(t, ptty, workspacesdk.ReconnectingPTYRequest{Data: "echo test\r", Height: 40, Width: 120})
		require.Equal(t, []string{"echo test\r"}, ptty.writes)
		require.Equal(t, [][2]uint16{{40, 120}}, ptty.resizes)
	})

	t.Run("DataOnlyWritesExactlyThePayload", func(t *testing.T) {
		t.Parallel()

		ptty := &stubPTY{}
		runRequests(t, ptty, workspacesdk.ReconnectingPTYRequest{Data: "payload"})
		require.Equal(t, []string{"payload"}, ptty.writes)
		require.Empty(t, ptty.resizes)
	})
}

func TestScreenReconnectingPTY_DeletedWorkDirAndShutdown(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skipf("`screen` is not supported on %s", runtime.GOOS)
	}
	if _, err := exec.LookPath("screen"); err != nil {
		t.Skip("`screen` not found")
	}

	ctx := testutil.Context(t, testutil.WaitMedium)
	logger := testutil.Logger(t)
	workDir := t.TempDir()

	sshServer, err := agentssh.NewServer(
		ctx,
		logger,
		prometheus.NewRegistry(),
		afero.NewOsFs(),
		agentexec.DefaultExecer,
		&agentssh.Config{
			WorkingDirectory: func() string { return workDir },
		},
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sshServer.Close() })

	srv := NewServer(
		logger,
		sshServer,
		nil,
		prometheus.NewCounter(prometheus.CounterOpts{Name: "test_rpty_conns"}),
		prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_rpty_errs"}, []string{"type"}),
		0,
	)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	serveCtx, serveCancel := context.WithCancel(ctx)
	hardCtx, hardCancel := context.WithCancel(ctx)
	defer hardCancel()

	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = srv.Serve(serveCtx, hardCtx, ln)
	}()
	t.Cleanup(func() {
		serveCancel()
		hardCancel()
		_ = ln.Close()
		select {
		case <-serveDone:
		case <-ctx.Done():
		}
	})

	dialPTY := func(id uuid.UUID, command string) net.Conn {
		t.Helper()
		conn, err := net.Dial("tcp", ln.Addr().String())
		require.NoError(t, err)
		initBytes, err := json.Marshal(workspacesdk.AgentReconnectingPTYInit{
			ID:          id,
			Height:      24,
			Width:       80,
			Command:     command,
			BackendType: "screen",
		})
		require.NoError(t, err)
		var lenBuf [2]byte
		binary.LittleEndian.PutUint16(lenBuf[:], uint16(len(initBytes))) //nolint:gosec // test payload < 64KiB
		_, err = conn.Write(append(lenBuf[:], initBytes...))
		require.NoError(t, err)
		return conn
	}

	id := uuid.New()
	conn1 := dialPTY(id, "echo READY; exec sleep 300")
	tr1 := testutil.NewTerminalReader(t, conn1)
	require.NoError(t, tr1.ReadUntil(ctx, func(line string) bool {
		return strings.Contains(line, "READY")
	}))

	// Delete the session's initial working directory while the screen session is
	// still alive.
	require.NoError(t, os.RemoveAll(workDir))
	require.NoError(t, conn1.Close())

	entry, ok := srv.sessions.Load(id)
	require.True(t, ok)
	rpty, ok := entry.(*screenReconnectingPTY)
	require.True(t, ok)
	require.Equal(t, workDir, rpty.command.Dir)
	require.True(t, rpty.sessionExists(ctx), "live screen session should remain detectable after workDir removal")

	conn2 := dialPTY(id, "echo READY; exec sleep 300")
	defer conn2.Close()
	tr2 := testutil.NewTerminalReader(t, conn2)
	require.NoError(t, tr2.ReadUntil(ctx, func(line string) bool {
		return strings.Contains(line, "READY")
	}))

	// Detach conn2 so shutdown has no attached connection waiting on the PTY.
	require.NoError(t, conn2.Close())
	require.Eventually(t, func() bool {
		return srv.ConnCount() == 0
	}, testutil.WaitShort, testutil.IntervalFast)

	serveCancel()
	_ = ln.Close()
	select {
	case <-serveDone:
	case <-ctx.Done():
		t.Fatal("Serve did not return after shutdown")
	}

	rpty.state.cond.L.Lock()
	finalState := rpty.state.state
	rpty.state.cond.L.Unlock()
	require.Equal(t, State(StateDone), finalState)
	require.Eventually(t, func() bool {
		return !rpty.sessionExists(ctx)
	}, testutil.WaitShort, testutil.IntervalFast, "screen session should terminate after quit")
}
