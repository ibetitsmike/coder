package agentproc

import "syscall"

// forkSetsidSysProcAttr keeps the default, because Windows has no sessions.
// The bridged route refuses to start on Windows.
func forkSetsidSysProcAttr() *syscall.SysProcAttr {
	return procSysProcAttr()
}
