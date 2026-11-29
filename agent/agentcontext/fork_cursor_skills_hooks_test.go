package agentcontext_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/agent/agentcontext"
)

// TestForkCursorConfigDirOverrideHook exercises the exported hook wrapper
// (fork_cursor_skills_hooks.go) directly. It stays sequential because it
// swaps a process-wide hook.
func TestForkCursorConfigDirOverrideHook(t *testing.T) {
	restore := agentcontext.SetForkCursorConfigDirOverride("/tmp/cursor-override")
	require.Equal(t, "/tmp/cursor-override", agentcontext.ForkCursorConfigDir())
	restore()
	require.Equal(t, "~/.cursor", agentcontext.ForkCursorConfigDir())
}
