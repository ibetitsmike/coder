//go:build linux || darwin

package agentproc

import "golang.org/x/sys/unix"

// forkFreeBytes returns the space of the disk of path that the user may
// take.
func forkFreeBytes(path string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil //nolint:gosec // The block size is positive.
}
