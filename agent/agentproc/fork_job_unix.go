//go:build !windows

package agentproc

import (
	"errors"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
	"golang.org/x/xerrors"
)

// forkFindBash returns the path of bash.
func forkFindBash(lookPath func(string) (string, error)) (string, error) {
	return lookPath("bash")
}

// attach sends the output of cmd through a pipe the agent reads, and makes
// a cancel of the job kill its process group. Without a pipe the job is
// tracked like an upstream process.
func (j *forkJob) attach(cmd *exec.Cmd) {
	r, w, err := os.Pipe()
	if err != nil {
		return
	}
	j.r, j.w = r, w
	j.out = cmd.Stdout
	cmd.Stdout = w
	cmd.Stderr = w
	j.tracked = true
	cmd.Cancel = func() error {
		return signalProcess(cmd.Process, syscall.SIGKILL)
	}
}

// started closes the agent's copy of the write end of the pipe, and starts
// the reader when cmd started.
func (j *forkJob) started(err error) {
	if !j.tracked {
		return
	}
	_ = j.w.Close()
	if err != nil {
		close(j.eof)
		j.closeReader()
		return
	}
	go j.read()
}

// forkExitSignal names the signal that ended the process of err, or
// returns "".
func forkExitSignal(err error) string {
	var exitErr *exec.ExitError
	if !xerrors.As(err, &exitErr) {
		return ""
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() {
		return ""
	}
	return unix.SignalName(status.Signal())
}

// forkKillGroup sends SIGKILL to process group pgid. A group that is gone
// is no error.
func forkKillGroup(pgid int) error {
	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

// forkGroupAlive reports whether process group pgid has a process that has
// not exited.
func forkGroupAlive(pgid int) bool {
	err := syscall.Kill(-pgid, 0)
	if err != nil && !xerrors.Is(err, syscall.EPERM) {
		return false
	}
	return forkGroupHasLiveMember(pgid)
}
