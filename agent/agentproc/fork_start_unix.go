//go:build !windows

package agentproc

import "syscall"

func forkSetsidSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
