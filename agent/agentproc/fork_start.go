package agentproc

// This file is fork code: it lets the bridged process route of the Bash
// CLI (#717) add environment to a process and start it in its own session,
// and the Bash executor of #723 run a job. Upstream does not have it.

import (
	"io"
	"os/exec"
)

// forkLaunch holds what a fork route adds to a process start. Its zero value
// changes nothing.
type forkLaunch struct {
	// env is appended after every other variable, so it wins over a
	// variable of the request with the same name.
	env []string
	// setsid starts the process as the leader of a new session, and so of
	// a new process group with the same ID, which signalProcess still
	// reaches. Only the process and its descendants can be in the session.
	setsid bool
	// job is set by forkCommand when the start names a shell.
	job *forkJob
	// dirErr is why the process cannot start in its directory, set by
	// forkWorkDir. It replaces the error of a failed start, which blames
	// the shell.
	dirErr *forkWorkDirError
	// notice is a line that starts the output and the log of job.
	notice string
}

func (f forkLaunch) apply(cmd *exec.Cmd) {
	cmd.Env = append(cmd.Env, f.env...)
	if f.setsid {
		cmd.SysProcAttr = forkSetsidSysProcAttr()
	}
	if f.job != nil {
		f.job.attach(cmd)
		f.job.attachLog(cmd)
		if f.notice != "" {
			out := cmd.Stdout
			if f.job.tracked {
				out = f.job.out
			}
			_, _ = io.WriteString(out, f.notice+"\n")
		}
	}
}

// start starts cmd. A job's output pipe is passed to the process, so the
// agent closes its copy of the write end here.
func (f forkLaunch) start(cmd *exec.Cmd) error {
	err := cmd.Start()
	if f.job != nil {
		f.job.started(err)
		if err != nil {
			f.job.log.remove()
		}
	}
	if err != nil && f.dirErr != nil {
		return f.dirErr
	}
	return err
}
