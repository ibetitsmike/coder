package forkclitool_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

func TestMissingDirNotice(t *testing.T) {
	t.Parallel()

	// A path cannot add a line or a control character to the notice.
	notice := forkclitool.MissingDirNotice("/work/a\nb\x1b[31m", "/scratch")
	require.Equal(t, `[coder] The working directory "/work/a\nb\x1b[31m" does not exist, so this command ran in "/scratch".`, notice)

	require.Equal(t, notice, forkclitool.FindMissingDirNotice(notice+"\nout\n"))
	require.Equal(t, notice, forkclitool.FindMissingDirNotice(notice))
	require.Empty(t, forkclitool.FindMissingDirNotice("out\n"+notice))
	require.Empty(t, forkclitool.FindMissingDirNotice("[coder] The working directory \"x\"\n"))
	require.Empty(t, forkclitool.FindMissingDirNotice(""))
}
