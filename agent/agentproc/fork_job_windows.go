package agentproc

import (
	"os/exec"

	"golang.org/x/xerrors"
)

// forkFindBash finds no bash on Windows, so a job runs under sh as an
// upstream process does. The bash.exe on a Windows PATH is often the one of
// WSL, which runs the command in another system.
func forkFindBash(func(string) (string, error)) (string, error) {
	return "", xerrors.New("jobs do not run under bash on Windows")
}

// attach leaves the job tracked like an upstream process, because Windows
// has no process groups.
func (*forkJob) attach(*exec.Cmd) {}

func (*forkJob) started(error) {}

func forkExitSignal(error) string { return "" }

func forkKillGroup(int) error { return nil }

func forkGroupAlive(int) bool { return false }
