package agentproc

// This file is fork code: it runs a process whose start names a shell as a
// job of the Bash executor (#723). Upstream does not have it. A start that
// names no shell runs as upstream runs it.

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"time"

	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

const (
	// forkJobPoll is how often a job whose shell exited checks whether
	// its process group still runs.
	forkJobPoll = 500 * time.Millisecond
	// forkJobDrain bounds the wait for the output a job's pipe holds.
	forkJobDrain = 100 * time.Millisecond
	// forkJobReadSize is the size of one read from a job's pipe.
	forkJobReadSize = 32 << 10
)

// forkManager holds what the manager needs for jobs.
type forkManager struct {
	// lookPath finds bash. Nil means exec.LookPath.
	lookPath func(file string) (string, error)
}

// forkJob is the job state of a process whose start named a shell.
//
// With process group tracking the shell writes into a pipe the agent reads,
// not into the buffer, so the wait for the shell returns when the shell
// exits even if processes it started still hold the pipe open.
type forkJob struct {
	// shell is the shell that runs the command.
	shell string
	// ctx is the process context, canceled to kill the job.
	ctx context.Context
	// tracked reports process group tracking. When false the job is
	// tracked like an upstream process.
	tracked bool
	// out is the buffer the reader copies the pipe into.
	out io.Writer
	r   *os.File
	w   *os.File
	// eof is closed when the reader stops.
	eof chan struct{}
	// drained gets a value each time a drain deadline passes.
	drained   chan struct{}
	closeOnce sync.Once

	// signal and detached are guarded by the process mutex.
	signal   string
	detached bool
}

// forkCommand returns the command of req. A start that names no shell runs
// under sh as upstream runs it. A start that names bash runs under bash, or
// under sh when the agent finds no bash, and fork then carries its job.
func (m *manager) forkCommand(ctx context.Context, req workspacesdk.StartProcessRequest, fork *forkLaunch) *exec.Cmd {
	if req.Shell == "" {
		return m.execer.CommandContext(ctx, "sh", "-c", req.Command)
	}
	lookPath := m.fork.lookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	shell, path := forkclitool.ShellSh, "sh"
	if p, err := forkFindBash(lookPath); err == nil {
		shell, path = forkclitool.ShellBash, p
	}
	fork.job = &forkJob{
		shell:   shell,
		ctx:     ctx,
		eof:     make(chan struct{}),
		drained: make(chan struct{}, 1),
	}
	return m.execer.CommandContext(ctx, path, "-c", req.Command)
}

// forkCheckStart refuses a start whose shell the agent does not know. It
// writes the answer and reports false.
func forkCheckStart(ctx context.Context, rw http.ResponseWriter, req workspacesdk.StartProcessRequest) bool {
	if err := forkclitool.CheckShell(req.Shell); err != nil {
		httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
			Message: "Unsupported shell.",
			Detail:  err.Error(),
		})
		return false
	}
	return true
}

// forkShell returns the shell of a job, or "" for a process started
// without a shell.
func (p *process) forkShell() string {
	if p.fork == nil {
		return ""
	}
	return p.fork.shell
}

// forkStatus returns the job fields of p. The caller holds p.mu.
func (p *process) forkStatus() workspacesdk.ForkProcessJob {
	j := p.fork
	if j == nil {
		return workspacesdk.ForkProcessJob{}
	}
	tracking := workspacesdk.ForkTrackingRoot
	if j.tracked {
		tracking = workspacesdk.ForkTrackingProcessGroup
	}
	return workspacesdk.ForkProcessJob{
		Shell:              j.shell,
		PID:                p.cmd.Process.Pid,
		Signal:             j.signal,
		DescendantsRunning: p.running && p.exitCode != nil,
		Detached:           j.detached,
		Tracking:           tracking,
	}
}

// forkWait waits for proc and returns the error of its shell. A tracked job
// whose shell exited while processes of its group still run gets its exit
// code and wakes the output waiters at once, and forkWait returns only when
// the group ends. Until then the job stays running.
func (m *manager) forkWait(proc *process) error {
	err := proc.cmd.Wait()
	j := proc.fork
	if j == nil {
		return err
	}
	proc.mu.Lock()
	j.signal = forkExitSignal(err)
	proc.mu.Unlock()
	if !j.tracked {
		return err
	}
	pgid := proc.cmd.Process.Pid
	if j.drain() && !forkGroupAlive(pgid) {
		return err
	}

	code := forkExitCode(err)
	proc.mu.Lock()
	proc.exitCode = &code
	proc.mu.Unlock()
	proc.buf.Close()

	m.forkWaitGroup(j, pgid)
	if !j.drain() {
		// A process outside the group holds the pipe. Read what it
		// writes until the process is forgotten.
		proc.mu.Lock()
		j.detached = true
		proc.mu.Unlock()
		m.clock.AfterFunc(exitedProcessReapAge, j.closeReader, "agentproc", "job")
	}
	return err
}

// forkWaitGroup returns when process group pgid has ended. When the job's
// context ends first, it kills the group.
func (m *manager) forkWaitGroup(j *forkJob, pgid int) {
	ticker := m.clock.NewTicker(forkJobPoll, "agentproc", "job")
	defer ticker.Stop()
	done := j.ctx.Done()
	for forkGroupAlive(pgid) {
		select {
		case <-done:
			done = nil
			if err := forkKillGroup(pgid); err != nil {
				m.logger.Warn(j.ctx, "kill job process group", slog.F("pgid", pgid), slog.Error(err))
			}
		case <-ticker.C:
		}
	}
}

// forkExitCode returns the exit code the wait goroutine of manager.start
// records for err.
func forkExitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if xerrors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

// read copies the pipe into the buffer until the pipe closes.
func (j *forkJob) read() {
	defer j.closeReader()
	defer close(j.eof)
	buf := make([]byte, forkJobReadSize)
	for {
		n, err := j.r.Read(buf)
		if n > 0 {
			if _, werr := j.out.Write(buf[:n]); werr != nil {
				return
			}
		}
		switch {
		case err == nil:
		case errors.Is(err, os.ErrDeadlineExceeded):
			if j.r.SetReadDeadline(time.Time{}) != nil {
				return
			}
			select {
			case j.drained <- struct{}{}:
			default:
			}
		default:
			return
		}
	}
}

// drain waits until the reader has read what the pipe holds, and reports
// whether the pipe is at its end, so no process holds it open.
func (j *forkJob) drain() bool {
	select {
	case <-j.eof:
		return true
	default:
	}
	// The deadline is on the file, so it uses the real clock.
	if err := j.r.SetReadDeadline(time.Now().Add(forkJobDrain)); err != nil {
		select {
		case <-j.eof:
			return true
		default:
			return false
		}
	}
	select {
	case <-j.eof:
		return true
	case <-j.drained:
		return false
	}
}

// closeReader closes the read end of the pipe, which stops the reader.
func (j *forkJob) closeReader() {
	j.closeOnce.Do(func() { _ = j.r.Close() })
}
