//go:build !linux && !darwin && !windows

package agentproc

import "golang.org/x/xerrors"

// forkFreeBytes does not know the free space on this system, so a log
// checks none.
func forkFreeBytes(string) (uint64, error) {
	return 0, xerrors.New("free space is unknown on this system")
}
