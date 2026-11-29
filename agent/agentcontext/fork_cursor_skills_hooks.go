package agentcontext

// This file is fork code: test and embedder hooks for fork_cursor_skills.go.

// ForkCursorConfigDir returns the user-level Cursor directory that the skill
// and rule scan roots are derived from: the CURSOR_CONFIG_DIR directory, or
// the home-level .cursor directory when the variable is unset.
func ForkCursorConfigDir() string {
	return cursorConfigDir()
}

// SetForkCursorConfigDirOverride replaces the user-level Cursor directory
// lookup for the process until the returned restore runs, which brings back
// the previous hook. Tests that share the package's HOME must call it before
// touching a private cursor tree, and must restore it before they return,
// because other tests resolve concurrently.
func SetForkCursorConfigDirOverride(dir string) (restore func()) {
	previous := cursorConfigDirOverride
	cursorConfigDirOverride = func() string { return dir }
	return func() { cursorConfigDirOverride = previous }
}
