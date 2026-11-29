package agentcontext

import (
	"testing"

	"github.com/stretchr/testify/require"
)

//nolint:paralleltest,tparallel // Uses t.Setenv.
func TestCursorConfigDirFallbacks(t *testing.T) {
	t.Setenv(cursorConfigDirEnv, "")
	t.Setenv("XDG_CONFIG_HOME", "")
	require.Equal(t, "~/.cursor", cursorConfigDir())

	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	require.Equal(t, xdg+"/cursor", cursorConfigDir())

	cursor := t.TempDir()
	t.Setenv(cursorConfigDirEnv, cursor)
	require.Equal(t, cursor, cursorConfigDir())
	require.Contains(t, cursorSkillsBuiltinRoots(func() bool { return true }), cursor+"/skills")
}
