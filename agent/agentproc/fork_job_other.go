//go:build !linux && !windows

package agentproc

// forkGroupHasLiveMember reports true: without /proc the agent cannot tell a
// zombie from a live process, and the signal check alone decides.
func forkGroupHasLiveMember(int) bool {
	return true
}
