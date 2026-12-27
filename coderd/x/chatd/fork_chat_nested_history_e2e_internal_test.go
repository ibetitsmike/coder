//go:build linux

package chatd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
)

// Real calls exercise the journal's actual tool IDs together with the history readers.
// This covers the stored rows that the fixture-based tests cannot produce.
func TestForkCLIE2EHistoryReaders(t *testing.T) {
	t.Parallel()
	f := newForkCLIE2E(t, forkCLIE2EOptions{
		production:  true,
		experiments: codersdk.Experiments{codersdk.ExperimentForkChatTodos, codersdk.ExperimentForkTokenBudget},
		steps: [][]chattest.AnthropicChunk{
			forkCLIBashStep(t, "coder tool read_chat_transcript"),
			forkCLIBashStep(t, "echo marker-one; "+forkCLIE2EClient(t, "chat_history", "--action", "list_items", "--window", "w:1")),
			forkCLIBashStep(t, "echo marker-two"),
			forkCLIBashStep(t, "coder tool read_chat_transcript"),
		},
	})
	f.wait(t, database.ChatStatusWaiting)
	rs := f.results(t)
	require.Len(t, rs, 4)
	last := string(rs[3].Result)
	require.Equal(t, 2, strings.Count(last, "Left out: this output can hold an earlier transcript."))
	require.Contains(t, last, "marker-two")
	require.Contains(t, last, "echo marker-one")
}
