package agentproc

// This file is fork code: it lets the bridged process route of the
// fork-cli-tools experiment add environment to a process and start it in
// its own session. Upstream does not have it.

import "os/exec"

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
}

func (f forkLaunch) apply(cmd *exec.Cmd) {
	cmd.Env = append(cmd.Env, f.env...)
	if f.setsid {
		cmd.SysProcAttr = forkSetsidSysProcAttr()
	}
}
