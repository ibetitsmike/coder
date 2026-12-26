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

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/quartz"
)

const (
	// forkJobPoll is how often a job whose shell exited checks whether
	// its process group still runs, for forkJobPollSlowAfter after the
	// shell exited or a signal reached the process. Then the wait doubles
	// up to forkJobPollMax.
	forkJobPoll          = 500 * time.Millisecond
	forkJobPollSlowAfter = time.Minute
	forkJobPollMax       = 5 * time.Second
	// forkJobDrain bounds the wait for the output a job's pipe holds.
	forkJobDrain = 100 * time.Millisecond
	// forkJobReadSize is the size of one read from a job's pipe.
	forkJobReadSize = 32 << 10
)

// forkManager holds what the manager needs for jobs.
type forkManager struct {
	// lookPath finds bash. Nil means exec.LookPath.
	lookPath func(file string) (string, error)
	// logLimits are the caps of job logs. Nil means
	// forkDefaultJobLogLimits.
	logLimits *forkJobLogLimits
	// freeBytes returns the free space of the disk of a path. Nil means
	// forkFreeBytes.
	freeBytes func(path string) (uint64, error)
	// logQuota counts the bytes of the job logs. Its lock comes after the
	// manager's and a log's, and it never holds a process's.
	logQuota forkJobLogQuota
	// sweepOnce makes the first job log of the manager remove old logs.
	sweepOnce sync.Once

	// reapTimer and reapAt are guarded by the manager's mutex. reapTimer
	// forgets exited processes with logs at reapAt, so their logs go
	// without a list.
	reapTimer *quartz.Timer
	reapAt    time.Time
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
	// out is the buffer the reader copies the pipe into, or io.Discard
	// once the manager forgot the process. outMu guards it.
	outMu sync.Mutex
	out   io.Writer
	r     *os.File
	w     *os.File
	// eof is closed when the reader stops.
	eof chan struct{}
	// drained gets a value each time a drain deadline passes.
	drained chan struct{}
	// poke gets a value when a signal reaches the process, so a wait for
	// its group checks again at once.
	poke      chan struct{}
	closeOnce sync.Once
	// shellExited is closed when the shell exited and processes of its
	// group still run.
	shellExited chan struct{}

	// log is the log of a job that a chat started, or nil.
	log *forkJobLog

	// signal and detached are guarded by the process mutex.
	signal   string
	detached bool
}

// forkCommand returns the command of req. A start that names no shell runs
// under sh as upstream runs it. A start that names bash runs under bash, or
// under sh when the agent finds no bash, and fork then carries its job. A
// job of chat chatID logs its output in a file named after its ID id.
func (m *manager) forkCommand(ctx context.Context, req workspacesdk.StartProcessRequest, chatID uuid.UUID, id string, fork *forkLaunch) *exec.Cmd {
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
		poke:    make(chan struct{}, 1),
		log:     m.forkNewJobLog(chatID, id),

		shellExited: make(chan struct{}),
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
		Log:                j.log.status(),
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
	// The job counts as exited, so its log may be evicted, once its process
	// group ended, also when a process that left the group with setsid
	// still writes its output. A job whose group still runs keeps its log,
	// so a server started with & does not lose it.
	defer j.log.exited()
	proc.mu.Lock()
	j.signal = forkExitSignal(err)
	proc.mu.Unlock()
	if !j.tracked {
		j.log.finish()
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
	close(j.shellExited)

	m.forkWaitGroup(j, pgid)
	if !j.drain() {
		// A process outside the group holds the pipe. The reader keeps
		// reading until that process closes it, because a closed read
		// end would kill a writer that was detached on purpose with
		// SIGPIPE.
		proc.mu.Lock()
		j.detached = true
		proc.mu.Unlock()
	}
	return err
}

// forkWaitGroup returns when process group pgid has ended. When the job's
// context ends first, it kills the group.
func (m *manager) forkWaitGroup(j *forkJob, pgid int) {
	wait := forkJobPoll
	since := m.clock.Now()
	timer := m.clock.NewTimer(wait, "agentproc", "job")
	defer timer.Stop()
	done := j.ctx.Done()
	for forkGroupAlive(pgid) {
		select {
		case <-done:
			done = nil
			if err := forkKillGroup(pgid); err != nil {
				m.logger.Warn(j.ctx, "kill job process group", slog.F("pgid", pgid), slog.Error(err))
			}
			since = m.clock.Now()
		case <-j.poke:
			since = m.clock.Now()
		case <-timer.C:
		}
		wait = forkNextPoll(wait, m.clock.Since(since))
		timer.Reset(wait, "agentproc", "job")
	}
}

// forkNextPoll returns the wait before the next check of a job's process
// group, after a wait of last and since after the shell exited or a
// signal last reached the process.
func forkNextPoll(last, since time.Duration) time.Duration {
	if since < forkJobPollSlowAfter {
		return forkJobPoll
	}
	return min(2*last, forkJobPollMax)
}

// forkSignaled makes the wait for the group of a job check again at once,
// after a signal reached the process.
func (p *process) forkSignaled() {
	if p.fork == nil {
		return
	}
	select {
	case p.fork.poke <- struct{}{}:
	default:
	}
}

// forkForget makes the reader of a job discard what it reads, when the
// manager forgets the process, so the reader no longer holds its output,
// and removes the job's log.
func (p *process) forkForget() {
	if p.fork == nil {
		return
	}
	p.fork.outMu.Lock()
	p.fork.out = io.Discard
	p.fork.outMu.Unlock()
	p.fork.log.remove()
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

// read copies the pipe into the buffer until no process holds the pipe.
func (j *forkJob) read() {
	defer j.closeReader()
	defer close(j.eof)
	defer j.log.finish()
	buf := make([]byte, forkJobReadSize)
	for {
		n, err := j.r.Read(buf)
		if n > 0 {
			j.write(buf[:n])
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

// write copies p into the buffer. After a failed write it discards, so the
// pipe stays open for the processes that hold it.
func (j *forkJob) write(p []byte) {
	j.outMu.Lock()
	defer j.outMu.Unlock()
	if _, err := j.out.Write(p); err != nil {
		j.out = io.Discard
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
